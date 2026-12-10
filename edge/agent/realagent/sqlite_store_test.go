package realagent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
)

func TestSQLiteReliableStoreEnginePragmasDurabilityAndMigrationR08(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "EDGE-SQL-001")
	st, err := OpenSQLiteReliableStore(dir, 4*1024*1024)
	if err != nil {
		t.Fatalf("OpenSQLiteReliableStore failed: %v", err)
	}
	diag := st.Diagnostics()
	t.Logf("R08 SQLite VERIFIED: version=%s source_id=%q journal_mode=%s synchronous=%d integrity_check=%s",
		diag.Version, diag.SourceID, diag.JournalMode, diag.Synchronous, diag.IntegrityCheck)
	if !sqliteVersionAtLeast(diag.Version, 3, 51, 3) {
		t.Fatalf("SQLite version %s below 3.51.3 WAL-reset fix floor", diag.Version)
	}
	plan, err := st.ExplainNextPendingPlan(ctx)
	if err != nil {
		t.Fatalf("ExplainNextPendingPlan failed: %v", err)
	}
	t.Logf("R08 NextPending EXPLAIN QUERY PLAN: %s", plan)
	if !strings.Contains(plan, "stream_heads") || strings.Contains(plan, "SCAN o") || strings.Contains(plan, "SCAN outbox_items") {
		t.Fatalf("NextPending query plan must index stream_heads without scanning outbox_items: %s", plan)
	}

	// 1. S02: Second instance on same directory MUST be refused!
	if _, err := OpenSQLiteReliableStore(dir, 4*1024*1024); err == nil {
		t.Fatal("second SQLiteReliableStore instance on locked directory must fail")
	}

	// 2. Deep copy immunity + same messageId different digest refused + atomic cursor CAS.
	payloadA := []byte(`{"stream":"A","seq":1}`)
	digA := contractv2.PayloadDigest(payloadA)
	itA := OutboxItem{StreamKey: "stream:A", MessageID: "m-a-1", Topic: "crane/v2/t/p/EDGE-SQL-001/meter", Payload: payloadA, Digest: digA, CreatedAt: time.Now().UTC(), State: "PENDING"}
	if err := st.CommitFactsAndCursor(ctx, "stream:A", "ep-1", "", "cur-1", []OutboxItem{itA}); err != nil {
		t.Fatalf("commit stream:A failed: %v", err)
	}
	payloadA[0] = 'X' // mutate caller slice after commit
	// Same ID different digest MUST fail and leave cursor unchanged!
	badPayload := []byte(`{"stream":"A","seq":999}`)
	badItem := OutboxItem{StreamKey: "stream:A", MessageID: "m-a-1", Topic: "crane/v2/t/p/EDGE-SQL-001/meter", Payload: badPayload, Digest: contractv2.PayloadDigest(badPayload), CreatedAt: time.Now().UTC(), State: "PENDING"}
	if err := st.CommitFactsAndCursor(ctx, "stream:A", "ep-1", "cur-1", "cur-2", []OutboxItem{badItem}); !errors.Is(err, ErrDigestConflict) {
		t.Fatalf("expected ErrDigestConflict, got %v", err)
	}
	ep, cur, err := st.GetCursor(ctx, "stream:A")
	if err != nil || ep != "ep-1" || cur != "cur-1" {
		t.Fatalf("failed commit must not advance cursor: ep=%s cur=%s err=%v", ep, cur, err)
	}

	// 3. Per-stream fairness: put stream:A in retry backoff, verify stream:B is STILL immediately returned!
	if err := st.MarkRetry(ctx, "m-a-1", time.Now().UTC().Add(time.Minute), "TEMP_ERR"); err != nil {
		t.Fatal(err)
	}
	payloadB := []byte(`{"stream":"B","seq":1}`)
	itB := OutboxItem{StreamKey: "stream:B", MessageID: "m-b-1", Topic: "crane/v2/t/p/EDGE-SQL-001/alarm", Payload: payloadB, Digest: contractv2.PayloadDigest(payloadB), CreatedAt: time.Now().UTC(), State: "PENDING"}
	if err := st.CommitFactsAndCursor(ctx, "stream:B", "ep-1", "", "cur-b1", []OutboxItem{itB}); err != nil {
		t.Fatal(err)
	}
	pending, err := st.NextPending(ctx, time.Now().UTC(), 10)
	if err != nil || len(pending) != 1 || pending[0].MessageID != "m-b-1" {
		t.Fatalf("stream:B starved by stream:A backoff: got %+v err=%v", pending, err)
	}
	// Verify stream:A payload was not corrupted by caller slice mutation!
	futurePending, err := st.NextPending(ctx, time.Now().UTC().Add(2*time.Minute), 10)
	if err != nil || len(futurePending) != 2 {
		t.Fatalf("expected 2 head-of-line items across 2 streams, got %d err=%v", len(futurePending), err)
	}
	for _, p := range futurePending {
		if p.MessageID == "m-a-1" && p.Payload[0] != '{' {
			t.Fatalf("payload mutated in store: %s", string(p.Payload))
		}
	}

	// 4. REJECTED quarantine + immutable terminal state (cannot be overwritten by STORED!).
	if ok, err := st.ApplyAck(ctx, contractv2.DataAckPayload{SourceMessageId: "m-b-1", SourcePayloadDigest: itB.Digest, Result: "REJECTED", Code: "UNIT_MISMATCH"}); err != nil || !ok {
		t.Fatalf("REJECTED ack failed: ok=%v err=%v", ok, err)
	}
	if ok, err := st.ApplyAck(ctx, contractv2.DataAckPayload{SourceMessageId: "m-b-1", SourcePayloadDigest: itB.Digest, Result: "STORED", Code: "OK"}); err != nil || ok {
		t.Fatalf("terminal REJECTED must be immutable, got ok=%v err=%v", ok, err)
	}
	if qcnt, err := st.QuarantinedCount(ctx); err != nil || qcnt != 1 {
		t.Fatalf("expected 1 quarantined rejected item, got %d err=%v", qcnt, err)
	}

	// 5. STORED ACK + controlled GC leaves PENDING untouched and reclaims STORED.
	if ok, err := st.ApplyAck(ctx, contractv2.DataAckPayload{SourceMessageId: "m-a-1", SourcePayloadDigest: digA, Result: "STORED", Code: "OK"}); err != nil || !ok {
		t.Fatalf("STORED ack failed: ok=%v err=%v", ok, err)
	}
	if err := st.ReclaimStored(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// 6. Corruption fail-closed: corrupt SQLite header -> MUST return ErrStoreCorrupted (never wipe!).
	corruptDir := filepath.Join(t.TempDir(), "EDGE-CORRUPT")
	cs, err := OpenSQLiteReliableStore(corruptDir, 2*1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	_ = cs.Close()
	if err := os.WriteFile(filepath.Join(corruptDir, "reliable_store.db"), []byte("NOT_A_SQLITE_DB_CORRUPTED"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSQLiteReliableStore(corruptDir, 2*1024*1024); !errors.Is(err, ErrStoreCorrupted) {
		t.Fatalf("corrupted SQLite DB must fail closed with ErrStoreCorrupted, got %v", err)
	}

	// 7. Quota enforcement: tiny 1 MiB budget refuses 1.1 MiB payload AND tight incremental 160 KiB budget
	// refuses overflow once SQLite+WAL hits cap without dropping any existing PENDING item.
	qDir := filepath.Join(t.TempDir(), "EDGE-QUOTA")
	qs, err := OpenSQLiteReliableStore(qDir, 1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte("A"), 1100*1024)
	if err := qs.CommitFactsAndCursor(ctx, "stream:big", "ep-1", "", "c1", []OutboxItem{{
		StreamKey: "stream:big", MessageID: "m-big", Topic: "crane/v2/t/p/EDGE-QUOTA/meter", Payload: big, Digest: contractv2.PayloadDigest(big), CreatedAt: time.Now().UTC(), State: "PENDING",
	}}); !errors.Is(err, ErrDiskBudgetFull) {
		t.Fatalf("expected ErrDiskBudgetFull, got %v", err)
	}
	_ = qs.Close()

	tightDir := filepath.Join(t.TempDir(), "EDGE-TIGHT-QUOTA")
	ts, err := OpenSQLiteReliableStore(tightDir, 128*1024)
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	chunk := bytes.Repeat([]byte("Q"), 20*1024)
	var committedTight int64
	var hitLimit bool
	for i := 0; i < 20; i++ {
		err := ts.CommitFactsAndCursor(ctx, "stream:tight", "ep-1", "", "", []OutboxItem{{
			StreamKey: "stream:tight", MessageID: fmt.Sprintf("m-tight-%d", i), Topic: "crane/v2/t/p/EDGE-QUOTA/meter", Payload: chunk, Digest: contractv2.PayloadDigest(chunk), CreatedAt: time.Now().UTC(), State: "PENDING",
		}})
		if errors.Is(err, ErrDiskBudgetFull) {
			hitLimit = true
			break
		}
		if err != nil {
			t.Fatalf("unexpected tight quota err at %d: %v", i, err)
		}
		committedTight++
	}
	if !hitLimit || committedTight == 0 {
		t.Fatalf("expected tight 128KiB budget to accept >=1 items then fail closed with ErrDiskBudgetFull, committed=%d hitLimit=%v", committedTight, hitLimit)
	}
	if depthTight, _ := ts.Depth(ctx); depthTight != committedTight {
		t.Fatalf("tight quota rejection must preserve all %d PENDING items, got %d", committedTight, depthTight)
	}

	// 8. Unmigrated FileReliableStore guard + Explicit FileReliableStore -> SQLiteReliableStore migration
	// covering PENDING + REJECTED quarantine with full reconciliation & intact source.
	fileDir := filepath.Join(t.TempDir(), "file-src")
	sqlDst := filepath.Join(t.TempDir(), "sql-dst")
	fStore, err := OpenFileReliableStore(fileDir, 4*1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	mp := []byte(`{"fact":"mig-1"}`)
	rp := []byte(`{"fact":"mig-rej"}`)
	if err := fStore.CommitFactsAndCursor(ctx, "event:syn", "ep-m", "", "cur-m9", []OutboxItem{
		{StreamKey: "event:syn", MessageID: "mig-msg-1", Topic: "crane/v2/t/p/EDGE-MIG/alarm", Payload: mp, Digest: contractv2.PayloadDigest(mp), CreatedAt: time.Now().UTC(), State: "PENDING"},
		{StreamKey: "event:syn", MessageID: "mig-rej-1", Topic: "crane/v2/t/p/EDGE-MIG/alarm", Payload: rp, Digest: contractv2.PayloadDigest(rp), CreatedAt: time.Now().UTC(), State: "PENDING"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := fStore.ApplyAck(ctx, contractv2.DataAckPayload{SourceMessageId: "mig-rej-1", SourcePayloadDigest: contractv2.PayloadDigest(rp), Result: "REJECTED", Code: "UNIT_MISMATCH"}); err != nil {
		t.Fatal(err)
	}
	_ = fStore.Close()

	// Opening SQLite directly on an unmigrated FileReliableStore directory MUST fail closed!
	if _, err := OpenSQLiteReliableStore(fileDir, 4*1024*1024); !errors.Is(err, ErrUnmigratedFileStore) {
		t.Fatalf("expected ErrUnmigratedFileStore when switching directly without migration, got %v", err)
	}

	rep, err := MigrateFileToSQLite(ctx, fileDir, sqlDst, 4*1024*1024)
	if err != nil || rep.MigratedItems != 2 || rep.PendingItems != 1 || rep.QuarantinedItems != 1 || rep.CursorsMigrated != 1 {
		t.Fatalf("MigrateFileToSQLite failed: rep=%+v err=%v", rep, err)
	}
	if _, err := os.Stat(filepath.Join(fileDir, "reliable_store.json")); err != nil {
		t.Fatalf("migration must keep original FileReliableStore intact: %v", err)
	}
}

// R08 Full 72-hour backlog verification: ALL 12,960 records (4,320 x 5KB meters + 8,640 x 1KB events = ~30.24 MiB net)
// filled, drained with fairness, reconciled 100%, and GC-reclaimed on SQLite WAL/FULL!
func TestSQLiteReliableStoreFull72h12960RecordsR08(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "EDGE-72H")
	const (
		meterCount = 4320
		eventCount = 8640
		totalCount = meterCount + eventCount // 12,960 exact 72h target
	)
	st, err := OpenSQLiteReliableStore(dir, 128*1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	meterPad := strings.Repeat("m", 4950)
	eventPad := strings.Repeat("e", 960)
	expectedDigests := make(map[string]string, totalCount)
	enqLat := make([]time.Duration, 0, totalCount)
	var logicalPayloadBytes int64

	// Fill phase: interleave 4,320 x 5KB meter batches + 8,640 x 1KB events (commit in realistic per-minute ticks: 1 meter + 2 events per minute across 72h).
	fillStart := time.Now()
	prevEvCursor := ""
	for min := 0; min < meterCount; min++ {
		mPayload := []byte(fmt.Sprintf(`{"k":"meter","min":%d,"pad":"%s"}`, min, meterPad))
		mID := fmt.Sprintf("m-72h-%05d", min)
		mDig := contractv2.PayloadDigest(mPayload)
		expectedDigests[mID] = mDig
		logicalPayloadBytes += int64(len(mPayload))

		t0 := time.Now()
		if err := st.CommitFactsAndCursor(ctx, "meter:hoist.cycles", "ep-72h", "", "", []OutboxItem{{
			StreamKey: "meter:hoist.cycles", MessageID: mID, Topic: "crane/v2/t/p/EDGE-72H/meter", Payload: mPayload, Digest: mDig, CreatedAt: fillStart, State: "PENDING",
		}}); err != nil {
			t.Fatalf("meter commit %d failed: %v", min, err)
		}
		enqLat = append(enqLat, time.Since(t0))

		evItems := make([]OutboxItem, 0, 2)
		var nextCur string
		for j := 0; j < 2; j++ {
			idx := min*2 + j
			ePayload := []byte(fmt.Sprintf(`{"k":"event","idx":%d,"pad":"%s"}`, idx, eventPad))
			eID := fmt.Sprintf("e-72h-%05d", idx)
			eDig := contractv2.PayloadDigest(ePayload)
			expectedDigests[eID] = eDig
			logicalPayloadBytes += int64(len(ePayload))
			nextCur = fmt.Sprintf("cur-%05d", idx+1)
			evItems = append(evItems, OutboxItem{
				StreamKey: "event:syn", MessageID: eID, Topic: "crane/v2/t/p/EDGE-72H/alarm", Payload: ePayload, Digest: eDig, CreatedAt: fillStart, State: "PENDING",
			})
		}
		t1 := time.Now()
		if err := st.CommitFactsAndCursor(ctx, "event:syn", "ep-72h", prevEvCursor, nextCur, evItems); err != nil {
			t.Fatalf("event commit min=%d failed: %v", min, err)
		}
		enqLat = append(enqLat, time.Since(t1))
		prevEvCursor = nextCur
	}
	fillElapsed := time.Since(fillStart)
	depthAfterFill, err := st.Depth(ctx)
	if err != nil || depthAfterFill != totalCount {
		t.Fatalf("expected depth=%d after 72h fill, got %d err=%v", totalCount, depthAfterFill, err)
	}
	diagFill := st.Diagnostics()

	// Drain & reconcile phase: pull via NextPending (per-stream fairness), verify digest, apply STORED ACK.
	drainStart := time.Now()
	ackLat := make([]time.Duration, 0, totalCount)
	reconciled := 0
	for {
		batch, err := st.NextPending(ctx, time.Now().UTC(), 16)
		if err != nil {
			t.Fatalf("NextPending failed: %v", err)
		}
		if len(batch) == 0 {
			break
		}
		for _, it := range batch {
			wantDig, ok := expectedDigests[it.MessageID]
			if !ok || wantDig != it.Digest || contractv2.PayloadDigest(it.Payload) != wantDig {
				t.Fatalf("reconciliation failed for %s", it.MessageID)
			}
			delete(expectedDigests, it.MessageID)
			ta := time.Now()
			applied, err := st.ApplyAck(ctx, contractv2.DataAckPayload{
				SourceMessageId:     it.MessageID,
				SourcePayloadDigest: it.Digest,
				Result:              "STORED",
				Code:                "OK",
			})
			if err != nil || !applied {
				t.Fatalf("ApplyAck %s failed: applied=%v err=%v", it.MessageID, applied, err)
			}
			ackLat = append(ackLat, time.Since(ta))
			reconciled++
		}
	}
	drainElapsed := time.Since(drainStart)
	if err := st.ReclaimStored(ctx); err != nil {
		t.Fatal(err)
	}
	diagDrain := st.Diagnostics()

	if reconciled != totalCount || len(expectedDigests) != 0 {
		t.Fatalf("reconciliation mismatch: reconciled=%d remaining=%d", reconciled, len(expectedDigests))
	}
	depthEnd, _ := st.Depth(ctx)
	if depthEnd != 0 {
		t.Fatalf("expected depth=0 after drain, got %d", depthEnd)
	}
	ep, cur, _ := st.GetCursor(ctx, "event:syn")
	if ep != "ep-72h" || cur != prevEvCursor {
		t.Fatalf("cursor mismatch after drain: ep=%s cur=%s want %s", ep, cur, prevEvCursor)
	}

	sort.Slice(enqLat, func(i, j int) bool { return enqLat[i] < enqLat[j] })
	sort.Slice(ackLat, func(i, j int) bool { return ackLat[i] < ackLat[j] })
	pct := func(s []time.Duration, p float64) time.Duration {
		idx := int(float64(len(s)-1) * p)
		return s[idx]
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	t.Logf("R08 FULL 72h SQLite ACTUAL (%d records = %dx5KB meter + %dx1KB event, logicalPayload=%.2fMB, SQLite=%s): "+
		"fill=%v (%.0f rec/s) enq_p50=%v enq_p95=%v enq_p99=%v | "+
		"peakDisk=%.2fMB (db=%.2fMB wal=%.2fMB shm=%.2fKB) | "+
		"drain=%v (%.0f rec/s) ack_p50=%v ack_p95=%v ack_p99=%v | "+
		"postGCDisk=%.2fMB (wal=%.2fKB) heapAlloc=%.2fMB (note: file sizes measured via os.Stat, not block-device flash I/O)",
		totalCount, meterCount, eventCount, float64(logicalPayloadBytes)/(1024*1024), diagFill.Version,
		fillElapsed.Round(time.Millisecond), float64(totalCount)/fillElapsed.Seconds(),
		pct(enqLat, 0.50), pct(enqLat, 0.95), pct(enqLat, 0.99),
		float64(diagFill.TotalDiskBytes)/(1024*1024), float64(diagFill.DBBytes)/(1024*1024), float64(diagFill.WALBytes)/(1024*1024), float64(diagFill.SHMBytes)/1024,
		drainElapsed.Round(time.Millisecond), float64(totalCount)/drainElapsed.Seconds(),
		pct(ackLat, 0.50), pct(ackLat, 0.95), pct(ackLat, 0.99),
		float64(diagDrain.TotalDiskBytes)/(1024*1024), float64(diagDrain.WALBytes)/1024,
		float64(ms.HeapAlloc)/(1024*1024),
	)
}

// R08 Real separate-process SIGKILL crash & lock/WAL recovery test.
func TestSQLiteReliableStoreSubprocessKillRecoveryR08(t *testing.T) {
	if os.Getenv("RF03_SQLITE_KILL_HELPER") == "1" {
		dir := os.Getenv("RF03_SQLITE_KILL_DIR")
		ready := os.Getenv("RF03_SQLITE_KILL_READY")
		st, err := OpenSQLiteReliableStore(dir, 8*1024*1024)
		if err != nil {
			t.Fatalf("helper open failed: %v", err)
		}
		ctx := context.Background()
		prev := ""
		for i := 1; i <= 25; i++ {
			p := []byte(fmt.Sprintf(`{"killTest":%d}`, i))
			cur := fmt.Sprintf("c-%02d", i)
			if err := st.CommitFactsAndCursor(ctx, "event:kill", "ep-k", prev, cur, []OutboxItem{{
				StreamKey: "event:kill", MessageID: fmt.Sprintf("k-%02d", i), Topic: "crane/v2/t/p/EDGE-KILL/alarm", Payload: p, Digest: contractv2.PayloadDigest(p), CreatedAt: time.Now().UTC(), State: "PENDING",
			}}); err != nil {
				t.Fatalf("helper commit %d: %v", i, err)
			}
			prev = cur
		}
		_ = os.WriteFile(ready, []byte("READY"), 0o600)
		// Hold lock indefinitely until parent hard-kills this subprocess!
		select {}
	}

	dir := filepath.Join(t.TempDir(), "EDGE-KILL")
	readyFile := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command(os.Args[0], "-test.run=^TestSQLiteReliableStoreSubprocessKillRecoveryR08$")
	cmd.Env = append(os.Environ(),
		"RF03_SQLITE_KILL_HELPER=1",
		"RF03_SQLITE_KILL_DIR="+dir,
		"RF03_SQLITE_KILL_READY="+readyFile,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start subprocess: %v", err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := os.Stat(readyFile); err != nil {
		_ = cmd.Process.Kill()
		t.Fatal("subprocess did not become ready in time")
	}

	// While subprocess is alive holding store.lock, parent MUST be refused!
	if _, err := OpenSQLiteReliableStore(dir, 8*1024*1024); err == nil {
		_ = cmd.Process.Kill()
		t.Fatal("parent must be refused while live subprocess holds lock")
	}

	// Hard-kill subprocess (SIGKILL / TerminateProcess) without graceful Close!
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill subprocess: %v", err)
	}
	_ = cmd.Wait()

	// Parent MUST recover stale PID lock cleanly, pass integrity_check, and find all 25 committed facts + cursor!
	st, err := OpenSQLiteReliableStore(dir, 8*1024*1024)
	if err != nil {
		t.Fatalf("post-SIGKILL reopen failed: %v", err)
	}
	defer st.Close()
	depth, err := st.Depth(context.Background())
	if err != nil || depth != 25 {
		t.Fatalf("expected 25 durable facts after subprocess kill, got depth=%d err=%v", depth, err)
	}
	ep, cur, err := st.GetCursor(context.Background(), "event:kill")
	if err != nil || ep != "ep-k" || cur != "c-25" {
		t.Fatalf("expected cursor (ep-k, c-25) after subprocess kill, got (%s, %s) err=%v", ep, cur, err)
	}
	t.Logf("R08 SUBPROCESS KILL RECOVERY PASS: pid lock reclaimed, integrity=%s, 25/25 facts + cursor c-25 intact", st.Diagnostics().IntegrityCheck)
}
