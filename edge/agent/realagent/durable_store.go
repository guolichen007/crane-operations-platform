package realagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/internal/platform/atomicfile"
)

var (
	ErrDiskBudgetFull = errors.New("reliable store disk budget exhausted; stream paused without advancing cursor")
	ErrDigestConflict = errors.New("messageId digest conflict: immutable raw payload mismatch")
	ErrCursorMismatch = errors.New("source cursor changed concurrently")
	ErrStoreCorrupted = errors.New("reliable store state corrupted or digest verification failed")
)

type persistedCursor struct {
	Epoch     string    `json:"epoch"`
	Cursor    string    `json:"cursor"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type persistedRecord struct {
	ID         int64     `json:"id"`
	StreamKey  string    `json:"streamKey"`
	MessageID  string    `json:"messageId"`
	Topic      string    `json:"topic"`
	Payload    []byte    `json:"payload"` // exact raw wire bytes, immutable after commit
	Digest     string    `json:"digest"`
	CreatedAt  time.Time `json:"createdAt"`
	Attempts   int       `json:"attempts"`
	RetryAt    time.Time `json:"retryAt"`
	State      string    `json:"state"` // PENDING | STORED | REJECTED
	ResultCode string    `json:"resultCode"`
}

type persistedState struct {
	Version int                        `json:"version"`
	NextID  int64                      `json:"nextId"`
	Cursors map[string]persistedCursor `json:"cursors"`
	Records []persistedRecord          `json:"records"`
}

type persistedEnvelope struct {
	State       persistedState `json:"state"`
	StateSHA256 string         `json:"stateSha256"`
}

// FileReliableStore is a single-writer, fsynced atomic durable store implementing ReliableStore
// with zero CGO/external dependencies. Every commit atomically persists (facts/outbox + source_cursor),
// enforces disk budget, verifies exact raw payload SHA-256 digests, and preserves per-stream FIFO order.
type FileReliableStore struct {
	mu          sync.Mutex
	path        string
	lockPath    string
	budgetBytes int64
	state       persistedState
}

func OpenFileReliableStore(dir string, budgetBytes int64) (*FileReliableStore, error) {
	if budgetBytes < 4096 {
		return nil, errors.New("disk budget too small")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(dir, "store.lock")
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("reliable store directory locked by another instance (%s): %w", lockPath, err)
	}
	_, _ = fmt.Fprintf(lf, "pid=%d\n", os.Getpid())
	_ = lf.Close()
	cleanupLock := true
	defer func() {
		if cleanupLock {
			_ = os.Remove(lockPath)
		}
	}()
	path := filepath.Join(dir, "reliable_store.json")
	st := persistedState{
		Version: 1,
		NextID:  1,
		Cursors: map[string]persistedCursor{},
		Records: []persistedRecord{},
	}
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err == nil {
		var env persistedEnvelope
		if err := json.Unmarshal(b, &env); err != nil || env.State.Version != 1 || len(env.StateSHA256) != 64 {
			return nil, fmt.Errorf("%w: cannot decode reliable store envelope", ErrStoreCorrupted)
		}
		stateBytes, err := json.Marshal(env.State)
		if err != nil || contractv2.PayloadDigest(stateBytes) != env.StateSHA256 {
			return nil, fmt.Errorf("%w: whole-state checksum mismatch", ErrStoreCorrupted)
		}
		st = env.State
		if st.Cursors == nil {
			st.Cursors = map[string]persistedCursor{}
		}
		// Verify SHA-256 integrity of every persisted raw payload on startup.
		for _, rec := range st.Records {
			if contractv2.PayloadDigest(rec.Payload) != rec.Digest {
				return nil, fmt.Errorf("%w: digest mismatch on message %s", ErrStoreCorrupted, rec.MessageID)
			}
		}
	}
	cleanupLock = false
	return &FileReliableStore{
		path:        path,
		lockPath:    lockPath,
		budgetBytes: budgetBytes,
		state:       st,
	}, nil
}

func (s *FileReliableStore) flushLocked(candidate persistedState) error {
	stateBytes, err := json.Marshal(candidate)
	if err != nil {
		return err
	}
	b, err := json.Marshal(persistedEnvelope{
		State:       candidate,
		StateSHA256: contractv2.PayloadDigest(stateBytes),
	})
	if err != nil {
		return err
	}
	if int64(len(b)) > s.budgetBytes {
		return ErrDiskBudgetFull
	}
	if err := atomicfile.Write(s.path, b); err != nil {
		return err
	}
	s.state = candidate
	return nil
}

func (s *FileReliableStore) cloneStateLocked() persistedState {
	cp := persistedState{
		Version: s.state.Version,
		NextID:  s.state.NextID,
		Cursors: make(map[string]persistedCursor, len(s.state.Cursors)),
		Records: make([]persistedRecord, len(s.state.Records)),
	}
	for k, v := range s.state.Cursors {
		cp.Cursors[k] = v
	}
	for i, r := range s.state.Records {
		rc := r
		rc.Payload = append([]byte(nil), r.Payload...)
		cp.Records[i] = rc
	}
	return cp
}

// CommitFactsAndCursor atomically commits outbox records and advances source_cursor in one fsynced write.
// If disk budget is exceeded or a digest conflict occurs, NOTHING is written and cursor does NOT advance.
func (s *FileReliableStore) CommitFactsAndCursor(_ context.Context, streamKey, sourceEpoch, expectedCursor, nextCursor string, items []OutboxItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	cand := s.cloneStateLocked()
	if expectedCursor != "" || nextCursor != "" {
		cur := cand.Cursors[streamKey]
		if cur.Cursor != expectedCursor {
			return fmt.Errorf("%w: stream %s expected %q got %q", ErrCursorMismatch, streamKey, expectedCursor, cur.Cursor)
		}
	}

	byMsgID := make(map[string]persistedRecord, len(cand.Records))
	for _, r := range cand.Records {
		byMsgID[r.MessageID] = r
	}

	for _, it := range items {
		actualDigest := contractv2.PayloadDigest(it.Payload)
		if it.Digest != "" && it.Digest != actualDigest {
			return fmt.Errorf("%w: supplied digest does not match raw bytes for %s", ErrDigestConflict, it.MessageID)
		}
		if prev, exists := byMsgID[it.MessageID]; exists {
			if prev.Digest != actualDigest || !bytes.Equal(prev.Payload, it.Payload) {
				return fmt.Errorf("%w: messageId %s already exists with different payload", ErrDigestConflict, it.MessageID)
			}
			continue // idempotent duplicate
		}
		rec := persistedRecord{
			ID:        cand.NextID,
			StreamKey: it.StreamKey,
			MessageID: it.MessageID,
			Topic:     it.Topic,
			Payload:   append([]byte(nil), it.Payload...), // immutable deep copy
			Digest:    actualDigest,
			CreatedAt: it.CreatedAt.UTC(),
			State:     "PENDING",
		}
		cand.NextID++
		cand.Records = append(cand.Records, rec)
		byMsgID[rec.MessageID] = rec
	}

	if nextCursor != "" {
		cand.Cursors[streamKey] = persistedCursor{
			Epoch:     sourceEpoch,
			Cursor:    nextCursor,
			UpdatedAt: time.Now().UTC(),
		}
	}

	return s.flushLocked(cand)
}

func (s *FileReliableStore) GetCursor(_ context.Context, streamKey string) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.state.Cursors[streamKey]
	return c.Epoch, c.Cursor, nil
}

// NextPending returns at most one head PENDING item per streamKey (strict FIFO per stream,
// fair across distinct streams) whose retryAt <= now. Returns immutable deep copies of raw bytes.
func (s *FileReliableStore) NextPending(_ context.Context, now time.Time, limit int) ([]OutboxItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 {
		limit = 4
	}
	headByStream := map[string]persistedRecord{}
	for _, r := range s.state.Records {
		if r.State != "PENDING" {
			continue
		}
		if _, seen := headByStream[r.StreamKey]; !seen {
			headByStream[r.StreamKey] = r
		}
	}
	streams := make([]string, 0, len(headByStream))
	for k := range headByStream {
		streams = append(streams, k)
	}
	sort.Strings(streams)

	out := make([]OutboxItem, 0, min(limit, len(streams)))
	for _, sk := range streams {
		if len(out) >= limit {
			break
		}
		r := headByStream[sk]
		if !r.RetryAt.IsZero() && r.RetryAt.After(now) {
			continue
		}
		if contractv2.PayloadDigest(r.Payload) != r.Digest {
			return nil, fmt.Errorf("%w: corrupted payload for %s", ErrStoreCorrupted, r.MessageID)
		}
		out = append(out, OutboxItem{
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
		})
	}
	return out, nil
}

func (s *FileReliableStore) MarkRetry(_ context.Context, messageID string, nextRetry time.Time, code string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cand := s.cloneStateLocked()
	changed := false
	for i := range cand.Records {
		if cand.Records[i].MessageID == messageID && cand.Records[i].State == "PENDING" {
			cand.Records[i].Attempts++
			cand.Records[i].RetryAt = nextRetry.UTC()
			cand.Records[i].ResultCode = code
			changed = true
			break
		}
	}
	if !changed {
		return nil
	}
	return s.flushLocked(cand)
}

// ApplyAck processes a Cloud DATA_ACK. Wrong digest is rejected; RETRY is non-terminal;
// STORED and REJECTED are immutable terminal states.
func (s *FileReliableStore) ApplyAck(_ context.Context, ack contractv2.DataAckPayload) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cand := s.cloneStateLocked()
	for i := range cand.Records {
		r := &cand.Records[i]
		if r.MessageID != ack.SourceMessageId {
			continue
		}
		if r.Digest != ack.SourcePayloadDigest {
			return false, ErrDigestConflict
		}
		if r.State == "STORED" || r.State == "REJECTED" {
			// Terminal state is immutable.
			return false, nil
		}
		if ack.Result == "RETRY" {
			r.RetryAt = time.Now().UTC().Add(2 * time.Second)
			r.ResultCode = ack.Code
			return false, s.flushLocked(cand)
		}
		if ack.Result == "STORED" || ack.Result == "REJECTED" {
			r.State = ack.Result
			r.ResultCode = ack.Code
			return true, s.flushLocked(cand)
		}
		return false, errors.New("unknown DATA_ACK result")
	}
	return false, nil
}

func (s *FileReliableStore) Depth(_ context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for _, r := range s.state.Records {
		if r.State == "PENDING" {
			n++
		}
	}
	return n, nil
}

func (s *FileReliableStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lockPath != "" {
		err := os.Remove(s.lockPath)
		s.lockPath = ""
		if err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
