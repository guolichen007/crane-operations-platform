package realagent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	_ "modernc.org/sqlite"
)

const (
	minSQLiteMajor = 3
	minSQLiteMinor = 51
	minSQLitePatch = 3

	defaultStoredRetentionCount = 512
	defaultGCIntervalAcks       = 128
)

// SQLiteDiagnostics reports verified runtime SQLite engine and PRAGMA state (R08).
type SQLiteDiagnostics struct {
	Version        string `json:"version"`
	SourceID       string `json:"sourceId"`
	JournalMode    string `json:"journalMode"`
	Synchronous    int    `json:"synchronous"`
	IntegrityCheck string `json:"integrityCheck"`
	TotalDiskBytes int64  `json:"totalDiskBytes"`
	DBBytes        int64  `json:"dbBytes"`
	WALBytes       int64  `json:"walBytes"`
	SHMBytes       int64  `json:"shmBytes"`
}

// SQLiteReliableStore implements ReliableStore backed by pure-Go modernc.org/sqlite (CGO_ENABLED=0).
// Enforces:
//   - verified SQLite engine >= 3.51.3 (official WAL-reset fix);
//   - single writer (MaxOpenConns=1), WAL + synchronous=FULL, integrity_check on open (fail-closed);
//   - cross-process lock file with stale-PID recovery (never steals lock from a live process);
//   - total disk budget covering DB + WAL + SHM + quarantine;
//   - atomic fact + cursor CAS, deep payload copy, per-stream single-in-flight fairness,
//     controlled ACKed GC (PENDING never deleted), and immutable REJECTED quarantine.
type SQLiteReliableStore struct {
	mu            sync.Mutex
	dir           string
	dbPath        string
	lockPath      string
	maxBytes      int64
	db            *sql.DB
	diag          SQLiteDiagnostics
	acksSinceGC   int
	maxStoredKeep int
	closed        bool
}

func init() {
	openSQLiteReliableStore = func(dir string, maxBytes int64) (ReliableStore, error) {
		return OpenSQLiteReliableStore(dir, maxBytes)
	}
}

func parseSQLiteSemver(v string) (int, int, int, error) {
	parts := strings.Split(strings.TrimSpace(v), ".")
	if len(parts) < 3 {
		return 0, 0, 0, fmt.Errorf("unexpected sqlite_version format %q", v)
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	pat, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0, fmt.Errorf("invalid sqlite_version %q", v)
	}
	return maj, min, pat, nil
}

func sqliteVersionAtLeast(v string, minMaj, minMin, minPat int) bool {
	maj, min, pat, err := parseSQLiteSemver(v)
	if err != nil {
		return false
	}
	if maj != minMaj {
		return maj > minMaj
	}
	if min != minMin {
		return min > minMin
	}
	return pat >= minPat
}

// acquireStorePIDLock acquires an exclusive lock file storing the owner PID.
// If an existing lock belongs to a dead process (e.g. after SIGKILL), cleans it safely;
// if the lock belongs to a live process (including the current process), refuses open!
func acquireStorePIDLock(lockPath string) error {
	pidContent := fmt.Sprintf("%d\n", os.Getpid())
	tryCreate := func() error {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, werr := f.WriteString(pidContent)
		cerr := f.Close()
		if werr != nil {
			return werr
		}
		return cerr
	}
	err := tryCreate()
	if err == nil {
		return nil
	}
	if !os.IsExist(err) {
		return err
	}
	// Check whether lock owner PID is still alive.
	raw, rerr := os.ReadFile(lockPath)
	if rerr != nil {
		return fmt.Errorf("store directory already locked: %w", err)
	}
	ownerPID, perr := strconv.Atoi(strings.TrimSpace(string(raw)))
	if perr != nil || ownerPID <= 0 || ownerPID == os.Getpid() || processAlive(ownerPID) {
		return fmt.Errorf("store directory already locked by active process (pid=%d): %w", ownerPID, err)
	}
	// Owner PID is demonstrably dead (e.g. SIGKILL crash recovery): remove stale lock and re-acquire atomically.
	_ = os.Remove(lockPath)
	if err2 := tryCreate(); err2 != nil {
		return fmt.Errorf("store directory lock contention during recovery: %w", err2)
	}
	return nil
}

func OpenSQLiteReliableStore(dir string, maxBytes int64) (*SQLiteReliableStore, error) {
	if maxBytes < 1024*1024 {
		maxBytes = 1024 * 1024
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(dir, "store.lock")
	if err := acquireStorePIDLock(lockPath); err != nil {
		return nil, err
	}
	cleanupLock := true
	defer func() {
		if cleanupLock {
			_ = os.Remove(lockPath)
		}
	}()

	dbPath := filepath.Join(dir, "reliable_store.db")
	// Check for obvious raw corruption before opening if DB exists and has non-SQLite header.
	if info, err := os.Stat(dbPath); err == nil && info.Size() > 0 {
		hdr := make([]byte, 16)
		f, ferr := os.Open(dbPath)
		if ferr != nil {
			return nil, fmt.Errorf("%w: %v", ErrStoreCorrupted, ferr)
		}
		n, _ := f.Read(hdr)
		_ = f.Close()
		if n < 16 || string(hdr) != "SQLite format 3\x00" {
			return nil, fmt.Errorf("%w: invalid SQLite header", ErrStoreCorrupted)
		}
	}

	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=foreign_keys(ON)&_pragma=temp_store(FILE)", filepath.ToSlash(dbPath))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	closeOnErr := true
	defer func() {
		if closeOnErr {
			_ = db.Close()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var diag SQLiteDiagnostics
	if err := db.QueryRowContext(ctx, `SELECT sqlite_version(), sqlite_source_id()`).Scan(&diag.Version, &diag.SourceID); err != nil {
		return nil, fmt.Errorf("sqlite version check failed: %w", err)
	}
	if !sqliteVersionAtLeast(diag.Version, minSQLiteMajor, minSQLiteMinor, minSQLitePatch) {
		return nil, fmt.Errorf("sqlite engine %s is below minimum safe version %d.%d.%d (WAL-reset fix required)", diag.Version, minSQLiteMajor, minSQLiteMinor, minSQLitePatch)
	}

	for _, pragma := range []string{
		`PRAGMA auto_vacuum = INCREMENTAL`,
		`PRAGMA locking_mode = EXCLUSIVE`,
		`PRAGMA journal_mode = WAL`,
		`PRAGMA synchronous = FULL`,
		`PRAGMA wal_autocheckpoint = 256`,
		`PRAGMA foreign_keys = ON`,
	} {
		if _, err := db.ExecContext(ctx, pragma); err != nil {
			return nil, fmt.Errorf("%w: pragma %s failed: %v", ErrStoreCorrupted, pragma, err)
		}
	}

	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&diag.JournalMode); err != nil {
		return nil, fmt.Errorf("%w: read journal_mode: %v", ErrStoreCorrupted, err)
	}
	if !strings.EqualFold(diag.JournalMode, "wal") {
		return nil, fmt.Errorf("expected SQLite WAL mode, got %q", diag.JournalMode)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&diag.Synchronous); err != nil {
		return nil, fmt.Errorf("%w: read synchronous: %v", ErrStoreCorrupted, err)
	}
	if diag.Synchronous != 2 {
		return nil, fmt.Errorf("expected SQLite synchronous=FULL (2), got %d", diag.Synchronous)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&diag.IntegrityCheck); err != nil {
		return nil, fmt.Errorf("%w: integrity_check failed: %v", ErrStoreCorrupted, err)
	}
	if !strings.EqualFold(diag.IntegrityCheck, "ok") {
		return nil, fmt.Errorf("%w: integrity_check=%q", ErrStoreCorrupted, diag.IntegrityCheck)
	}

	schemaSQL := `
CREATE TABLE IF NOT EXISTS stream_cursors (
	stream_key TEXT PRIMARY KEY,
	source_epoch TEXT NOT NULL,
	cursor_val TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS outbox_items (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	stream_key TEXT NOT NULL,
	message_id TEXT NOT NULL UNIQUE,
	topic TEXT NOT NULL,
	payload BLOB NOT NULL,
	digest TEXT NOT NULL,
	created_at TEXT NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 0,
	retry_at TEXT NOT NULL,
	state TEXT NOT NULL CHECK(state IN ('PENDING','STORED','REJECTED')),
	result_code TEXT NOT NULL DEFAULT '',
	acked_at TEXT
);
CREATE INDEX IF NOT EXISTS idx_outbox_pending ON outbox_items(state, retry_at, stream_key, id);
CREATE INDEX IF NOT EXISTS idx_outbox_stream_state ON outbox_items(stream_key, state, id);
CREATE TABLE IF NOT EXISTS rejected_quarantine (
	message_id TEXT PRIMARY KEY,
	stream_key TEXT NOT NULL,
	topic TEXT NOT NULL,
	payload BLOB NOT NULL,
	digest TEXT NOT NULL,
	result_code TEXT NOT NULL,
	rejected_at TEXT NOT NULL
);
`
	if _, err := db.ExecContext(ctx, schemaSQL); err != nil {
		return nil, fmt.Errorf("%w: init schema: %v", ErrStoreCorrupted, err)
	}

	s := &SQLiteReliableStore{
		dir:           dir,
		dbPath:        dbPath,
		lockPath:      lockPath,
		maxBytes:      maxBytes,
		db:            db,
		diag:          diag,
		maxStoredKeep: defaultStoredRetentionCount,
	}
	s.refreshDiskStatsLocked()
	closeOnErr = false
	cleanupLock = false
	return s, nil
}

func (s *SQLiteReliableStore) Diagnostics() SQLiteDiagnostics {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refreshDiskStatsLocked()
	return s.diag
}

func (s *SQLiteReliableStore) refreshDiskStatsLocked() {
	sizeOf := func(p string) int64 {
		if info, err := os.Stat(p); err == nil {
			return info.Size()
		}
		return 0
	}
	s.diag.DBBytes = sizeOf(s.dbPath)
	s.diag.WALBytes = sizeOf(s.dbPath + "-wal")
	s.diag.SHMBytes = sizeOf(s.dbPath + "-shm")
	s.diag.TotalDiskBytes = s.diag.DBBytes + s.diag.WALBytes + s.diag.SHMBytes
}

func (s *SQLiteReliableStore) CommitFactsAndCursor(ctx context.Context, streamKey, sourceEpoch, expectedCursor, nextCursor string, items []OutboxItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("sqlite reliable store closed")
	}

	// Enforce total disk budget covering DB + WAL + SHM + incoming payload bytes before mutating.
	var addBytes int64
	for _, it := range items {
		addBytes += int64(len(it.Payload)) + 256
	}
	s.refreshDiskStatsLocked()
	if s.diag.TotalDiskBytes+addBytes > s.maxBytes {
		// Try reclaiming bounded ACKed receipts + WAL checkpoint before refusing.
		_ = s.gcStoredLocked(ctx, true)
		s.refreshDiskStatsLocked()
		if s.diag.TotalDiskBytes+addBytes > s.maxBytes {
			return fmt.Errorf("%w: total=%d add=%d budget=%d", ErrDiskBudgetFull, s.diag.TotalDiskBytes, addBytes, s.maxBytes)
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Strict (stream_key, source_epoch, cursor) CAS check.
	if expectedCursor != "" || nextCursor != "" {
		var curEpoch, curVal string
		err := tx.QueryRowContext(ctx, `SELECT source_epoch, cursor_val FROM stream_cursors WHERE stream_key=?`, streamKey).Scan(&curEpoch, &curVal)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			// If same epoch, expectedCursor must match curVal exactly.
			if curEpoch == sourceEpoch && curVal != expectedCursor {
				return fmt.Errorf("%w: stream %s expected %q got %q", ErrCursorMismatch, streamKey, expectedCursor, curVal)
			}
			// If epoch changed, caller must explicitly pass curVal (current stored cursor) to acknowledge the transition.
			if curEpoch != sourceEpoch && curVal != expectedCursor {
				return fmt.Errorf("%w: epoch/cursor for %s oldEpoch=%q newEpoch=%q expected=%q actual=%q", ErrCursorMismatch, streamKey, curEpoch, sourceEpoch, expectedCursor, curVal)
			}
		} else if expectedCursor != "" {
			return fmt.Errorf("%w: stream %s expected %q got empty", ErrCursorMismatch, streamKey, expectedCursor)
		}
	}

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	for _, it := range items {
		if it.MessageID == "" || it.Topic == "" || len(it.Payload) == 0 {
			return errors.New("invalid outbox item")
		}
		// Deep-copy payload bytes & compute/verify digest.
		payloadCopy := append([]byte(nil), it.Payload...)
		actualDig := contractv2.PayloadDigest(payloadCopy)
		if it.Digest != "" && it.Digest != actualDig {
			return fmt.Errorf("%w: supplied digest does not match raw bytes for %s", ErrDigestConflict, it.MessageID)
		}
		dig := actualDig
		var existingDig string
		err := tx.QueryRowContext(ctx, `SELECT digest FROM outbox_items WHERE message_id=?`, it.MessageID).Scan(&existingDig)
		if err == nil {
			if existingDig != dig {
				return fmt.Errorf("%w: messageId %s", ErrDigestConflict, it.MessageID)
			}
			continue // idempotent same messageId + same digest
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		created := it.CreatedAt.UTC()
		if created.IsZero() {
			created = time.Now().UTC()
		}
		retryAt := it.RetryAt.UTC()
		if retryAt.IsZero() {
			retryAt = time.Unix(0, 0).UTC()
		}
		state := it.State
		if state == "" {
			state = "PENDING"
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO outbox_items(stream_key, message_id, topic, payload, digest, created_at, attempts, retry_at, state, result_code)
VALUES(?,?,?,?,?,?,?,?,?,?)`,
			it.StreamKey, it.MessageID, it.Topic, payloadCopy, dig, created.Format(time.RFC3339Nano), it.Attempts, retryAt.Format(time.RFC3339Nano), state, it.ResultCode); err != nil {
			return err
		}
	}

	if nextCursor != "" || sourceEpoch != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO stream_cursors(stream_key, source_epoch, cursor_val, updated_at)
VALUES(?,?,?,?)
ON CONFLICT(stream_key) DO UPDATE SET source_epoch=excluded.source_epoch, cursor_val=excluded.cursor_val, updated_at=excluded.updated_at`,
			streamKey, sourceEpoch, nextCursor, nowStr); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	s.refreshDiskStatsLocked()
	return nil
}

func (s *SQLiteReliableStore) GetCursor(ctx context.Context, streamKey string) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", "", errors.New("sqlite reliable store closed")
	}
	var ep, cur string
	err := s.db.QueryRowContext(ctx, `SELECT source_epoch, cursor_val FROM stream_cursors WHERE stream_key=?`, streamKey).Scan(&ep, &cur)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return ep, cur, err
}

// NextPending enforces per-stream single-in-flight fairness (R08): returns at most ONE head-of-line
// PENDING record per distinct stream_key whose retry_at <= now, ordered by oldest id across streams.
func (s *SQLiteReliableStore) NextPending(ctx context.Context, now time.Time, limit int) ([]OutboxItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("sqlite reliable store closed")
	}
	if limit <= 0 {
		limit = 16
	}
	nowStr := now.UTC().Format(time.RFC3339Nano)
	// Select the earliest PENDING id per stream_key, then filter by retry_at <= now so a backing-off
	// head-of-line item in stream A never starves healthy stream B!
	rows, err := s.db.QueryContext(ctx, `
WITH head AS (
	SELECT stream_key, MIN(id) AS min_id
	FROM outbox_items
	WHERE state = 'PENDING'
	GROUP BY stream_key
)
SELECT o.id, o.stream_key, o.message_id, o.topic, o.payload, o.digest, o.created_at, o.attempts, o.retry_at, o.state, o.result_code
FROM outbox_items o
JOIN head h ON o.id = h.min_id
WHERE o.retry_at <= ?
ORDER BY o.id ASC
LIMIT ?`, nowStr, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]OutboxItem, 0, limit)
	for rows.Next() {
		var it OutboxItem
		var payload []byte
		var createdStr, retryStr string
		if err := rows.Scan(&it.ID, &it.StreamKey, &it.MessageID, &it.Topic, &payload, &it.Digest, &createdStr, &it.Attempts, &retryStr, &it.State, &it.ResultCode); err != nil {
			return nil, err
		}
		it.Payload = append([]byte(nil), payload...) // deep copy
		it.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
		it.RetryAt, _ = time.Parse(time.RFC3339Nano, retryStr)
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *SQLiteReliableStore) MarkRetry(ctx context.Context, messageID string, nextRetry time.Time, code string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("sqlite reliable store closed")
	}
	_, err := s.db.ExecContext(ctx, `UPDATE outbox_items SET attempts = attempts + 1, retry_at = ?, result_code = ? WHERE message_id = ? AND state = 'PENDING'`,
		nextRetry.UTC().Format(time.RFC3339Nano), code, messageID)
	return err
}

func (s *SQLiteReliableStore) ApplyAck(ctx context.Context, ack contractv2.DataAckPayload) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, errors.New("sqlite reliable store closed")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var state, digest, streamKey, topic string
	var payload []byte
	err = tx.QueryRowContext(ctx, `SELECT state, digest, stream_key, topic, payload FROM outbox_items WHERE message_id=?`, ack.SourceMessageId).
		Scan(&state, &digest, &streamKey, &topic, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if ack.SourcePayloadDigest != digest {
		return false, ErrDigestConflict // digest mismatch: never acknowledge wrong message!
	}
	if state != "PENDING" {
		return false, nil // terminal state is immutable
	}

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	terminal := false
	switch ack.Result {
	case "STORED":
		terminal = true
		if _, err := tx.ExecContext(ctx, `UPDATE outbox_items SET state='STORED', result_code=?, acked_at=? WHERE message_id=?`, ack.Code, nowStr, ack.SourceMessageId); err != nil {
			return false, err
		}
	case "REJECTED":
		terminal = true
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO rejected_quarantine(message_id, stream_key, topic, payload, digest, result_code, rejected_at) VALUES(?,?,?,?,?,?,?)`,
			ack.SourceMessageId, streamKey, topic, payload, digest, ack.Code, nowStr); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outbox_items SET state='REJECTED', result_code=?, acked_at=? WHERE message_id=?`, ack.Code, nowStr, ack.SourceMessageId); err != nil {
			return false, err
		}
	case "RETRY":
		nextRetry := time.Now().UTC().Add(2 * time.Second).Format(time.RFC3339Nano)
		if _, err := tx.ExecContext(ctx, `UPDATE outbox_items SET attempts=attempts+1, retry_at=?, result_code=? WHERE message_id=?`, nextRetry, ack.Code, ack.SourceMessageId); err != nil {
			return false, err
		}
	default:
		return false, errors.New("unknown DATA_ACK result")
	}

	if err := tx.Commit(); err != nil {
		return false, err
	}
	if terminal {
		s.acksSinceGC++
		if s.acksSinceGC >= defaultGCIntervalAcks {
			s.acksSinceGC = 0
			_ = s.gcStoredLocked(ctx, false)
		}
	}
	return terminal, nil
}

// gcStoredLocked prunes old STORED (already ACKed) receipts beyond retention count and runs
// a WAL checkpoint so disk usage remains bounded. NEVER deletes PENDING or REJECTED quarantine rows!
func (s *SQLiteReliableStore) gcStoredLocked(ctx context.Context, aggressive bool) error {
	keep := s.maxStoredKeep
	if aggressive {
		keep = 0
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM outbox_items WHERE state='STORED' AND id NOT IN (
		SELECT id FROM outbox_items WHERE state='STORED' ORDER BY id DESC LIMIT ?
	)`, keep); err != nil {
		return err
	}
	if aggressive {
		_, _ = s.db.ExecContext(ctx, `PRAGMA incremental_vacuum`)
	} else {
		_, _ = s.db.ExecContext(ctx, `PRAGMA incremental_vacuum(256)`)
	}
	_, _ = s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	return nil
}

// ReclaimStored explicitly triggers bounded STORED-receipt GC + WAL truncation checkpoint.
func (s *SQLiteReliableStore) ReclaimStored(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("sqlite reliable store closed")
	}
	err := s.gcStoredLocked(ctx, true)
	s.refreshDiskStatsLocked()
	return err
}

func (s *SQLiteReliableStore) Depth(ctx context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, errors.New("sqlite reliable store closed")
	}
	var cnt int64
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM outbox_items WHERE state='PENDING'`).Scan(&cnt)
	return cnt, err
}

func (s *SQLiteReliableStore) QuarantinedCount(ctx context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, errors.New("sqlite reliable store closed")
	}
	var cnt int64
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM rejected_quarantine`).Scan(&cnt)
	return cnt, err
}

func (s *SQLiteReliableStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	_, _ = s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	err := s.db.Close()
	_ = os.Remove(s.lockPath)
	return err
}

// MigrateFileToSQLite performs a controlled, auditable migration from an existing FileReliableStore
// directory into a new SQLiteReliableStore directory (R08):
//   - opens the FileReliableStore snapshot (leaves reliable_store.json untouched/read-only);
//   - copies all cursors and outbox items into SQLiteReliableStore;
//   - reconciles exact item counts, messageIDs, digests, states, and cursors;
//   - fails closed without modifying the original FileReliableStore on any mismatch.
func MigrateFileToSQLite(ctx context.Context, fileDir, sqliteDir string, maxBytes int64) (int, error) {
	fs, err := OpenFileReliableStore(fileDir, maxBytes)
	if err != nil {
		return 0, fmt.Errorf("open source FileReliableStore: %w", err)
	}
	defer fs.Close()

	sq, err := OpenSQLiteReliableStore(sqliteDir, maxBytes)
	if err != nil {
		return 0, fmt.Errorf("open target SQLiteReliableStore: %w", err)
	}
	defer sq.Close()

	fs.mu.Lock()
	cursors := make(map[string]persistedCursor, len(fs.state.Cursors))
	for k, v := range fs.state.Cursors {
		cursors[k] = v
	}
	items := make([]OutboxItem, len(fs.state.Records))
	for i, r := range fs.state.Records {
		items[i] = OutboxItem{
			ID:         r.ID,
			StreamKey:  r.StreamKey,
			MessageID:  r.MessageID,
			Topic:      r.Topic,
			Payload:    append([]byte(nil), r.Payload...),
			Digest:     r.Digest,
			CreatedAt:  r.CreatedAt,
			Attempts:   r.Attempts,
			RetryAt:    r.RetryAt,
			State:      r.State,
			ResultCode: r.ResultCode,
		}
	}
	fs.mu.Unlock()

	for sk, cur := range cursors {
		if err := sq.CommitFactsAndCursor(ctx, sk, cur.Epoch, "", cur.Cursor, nil); err != nil {
			return 0, fmt.Errorf("migrate cursor %s: %w", sk, err)
		}
	}
	for _, it := range items {
		if err := sq.CommitFactsAndCursor(ctx, it.StreamKey, "", "", "", []OutboxItem{it}); err != nil {
			return 0, fmt.Errorf("migrate item %s: %w", it.MessageID, err)
		}
		if it.State == "REJECTED" {
			// Record quarantine copy cleanly for already-rejected items.
			_, _ = sq.db.ExecContext(ctx, `INSERT OR IGNORE INTO rejected_quarantine(message_id, stream_key, topic, payload, digest, result_code, rejected_at) VALUES(?,?,?,?,?,?,?)`,
				it.MessageID, it.StreamKey, it.Topic, it.Payload, it.Digest, it.ResultCode, time.Now().UTC().Format(time.RFC3339Nano))
		}
	}

	// Strict reconciliation: verify every cursor & every item (messageID + digest + state).
	for sk, cur := range cursors {
		gotEp, gotCur, err := sq.GetCursor(ctx, sk)
		if err != nil || gotEp != cur.Epoch || gotCur != cur.Cursor {
			return 0, fmt.Errorf("cursor reconciliation mismatch for %s: want (%s,%s) got (%s,%s)", sk, cur.Epoch, cur.Cursor, gotEp, gotCur)
		}
	}
	var count int
	if err := sq.db.QueryRowContext(ctx, `SELECT count(*) FROM outbox_items`).Scan(&count); err != nil {
		return 0, err
	}
	if count != len(items) {
		return 0, fmt.Errorf("item count reconciliation mismatch: want %d got %d", len(items), count)
	}
	for _, it := range items {
		var gotDig, gotState string
		if err := sq.db.QueryRowContext(ctx, `SELECT digest, state FROM outbox_items WHERE message_id=?`, it.MessageID).Scan(&gotDig, &gotState); err != nil {
			return 0, fmt.Errorf("reconcile item %s: %w", it.MessageID, err)
		}
		if gotDig != it.Digest || gotState != it.State {
			return 0, fmt.Errorf("reconcile mismatch for %s: want (%s,%s) got (%s,%s)", it.MessageID, it.Digest, it.State, gotDig, gotState)
		}
	}
	return len(items), nil
}
