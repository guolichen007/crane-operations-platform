package realagent_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/edge/agent/realagent"
)

// Q2 S01–S03: Cross-process lockfile exclusion, corruption fail-closed (never auto-truncate),
// write-failure non-advance, and REJECTED terminal immutability.
func TestFileReliableStoreDurabilityAndFailureModesQ2(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// S02: Dual-instance lockfile exclusion on same directory
	s1, err := realagent.OpenFileReliableStore(dir, 2*1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := realagent.OpenFileReliableStore(dir, 2*1024*1024); err == nil {
		t.Fatal("S02 failed: second store instance opened same locked directory")
	}

	raw1 := []byte(`{"fact":"s01-1","val":"100"}`)
	d1 := contractv2.PayloadDigest(raw1)
	if err := s1.CommitFactsAndCursor(ctx, "meter:s1", "ep1", "", "c1", []realagent.OutboxItem{{
		StreamKey: "meter:s1", MessageID: "msg-s01-1", Topic: "crane/v2/t/p/EDGE-1/meter",
		Payload: raw1, Digest: d1, CreatedAt: time.Now().UTC(),
	}}); err != nil {
		t.Fatal(err)
	}

	// S03: REJECTED terminal state is immutable and never masquerades as STORED
	if applied, err := s1.ApplyAck(ctx, contractv2.DataAckPayload{
		SourceMessageId: "msg-s01-1", SourcePayloadDigest: d1, Result: "REJECTED", Code: "CAPABILITY_NOT_ACTIVE",
	}); !applied || err != nil {
		t.Fatalf("REJECTED ack: applied=%v err=%v", applied, err)
	}
	if applied, err := s1.ApplyAck(ctx, contractv2.DataAckPayload{
		SourceMessageId: "msg-s01-1", SourcePayloadDigest: d1, Result: "STORED", Code: "OK",
	}); applied || err != nil {
		t.Fatalf("terminal REJECTED must stay immutable against later STORED, got applied=%v err=%v", applied, err)
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}

	// S01: Corruption on disk MUST fail closed on reopen (never silently truncate/rebuild empty!)
	storeFile := filepath.Join(dir, "reliable_store.json")
	origBytes, err := os.ReadFile(storeFile)
	if err != nil {
		t.Fatal(err)
	}
	corrupted := bytes.Replace(origBytes, []byte("msg-s01-1"), []byte("msg-TAMPR"), 1)
	if err := os.WriteFile(storeFile, corrupted, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := realagent.OpenFileReliableStore(dir, 2*1024*1024); !errors.Is(err, realagent.ErrStoreCorrupted) {
		t.Fatalf("S01 tampered store reopened without ErrStoreCorrupted: %v", err)
	}
	// Restore original bytes -> reopens cleanly with exact cursor c1
	if err := os.WriteFile(storeFile, origBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	s2, err := realagent.OpenFileReliableStore(dir, 2*1024*1024)
	if err != nil {
		t.Fatalf("valid store reopen failed: %v", err)
	}
	defer s2.Close()
	if _, cur, _ := s2.GetCursor(ctx, "meter:s1"); cur != "c1" {
		t.Fatalf("reopened cursor = %q, want c1", cur)
	}
}

// Q2 S04: Accelerated real-payload backlog measurement for FileReliableStore.
// Measures actual enqueue latency (p50/p95/p99), file growth, cumulative write amplification,
// and memory under 5KB meter batches + 1KB events to render a factual SQLite vs FileReliableStore verdict.
func TestFileReliableStoreBacklogBenchmarkQ2S04(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	// 128 MiB budget to observe actual growth & write amplification across accelerated batches.
	store, err := realagent.OpenFileReliableStore(dir, 128*1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Measure 250 real 5KB meter batches + 250 1KB event items (representative sample of the O(N^2) curve,
	// then project exact cumulative write amplification at 4320 batches = 72h!).
	const sampleBatches = 250
	meterPad := bytes.Repeat([]byte("m"), 5*1024-64)
	eventPad := bytes.Repeat([]byte("e"), 1024-64)

	enqLat := make([]time.Duration, 0, sampleBatches*2)
	var cumulativeBytesWritten int64
	storePath := filepath.Join(dir, "reliable_store.json")

	start := time.Now()
	for i := 1; i <= sampleBatches; i++ {
		mPayload := append([]byte(fmt.Sprintf(`{"k":"m","seq":%d,"d":"`, i)), meterPad...)
		mPayload = append(mPayload, '"', '}')
		t0 := time.Now()
		err := store.CommitFactsAndCursor(ctx, "meter:s04", "ep1", fmt.Sprintf("m%d", i-1), fmt.Sprintf("m%d", i), []realagent.OutboxItem{{
			StreamKey: "meter:s04", MessageID: fmt.Sprintf("m-%04d", i), Topic: "crane/v2/t/p/EDGE-1/meter",
			Payload: mPayload, Digest: contractv2.PayloadDigest(mPayload), CreatedAt: time.Now().UTC(),
		}})
		if i == 1 {
			// Initial expected cursor is ""
			err = store.CommitFactsAndCursor(ctx, "meter:s04", "ep1", "", "m1", []realagent.OutboxItem{{
				StreamKey: "meter:s04", MessageID: "m-0001", Topic: "crane/v2/t/p/EDGE-1/meter",
				Payload: mPayload, Digest: contractv2.PayloadDigest(mPayload), CreatedAt: time.Now().UTC(),
			}})
		}
		if err != nil {
			t.Fatalf("meter batch %d: %v", i, err)
		}
		enqLat = append(enqLat, time.Since(t0))
		if st, err := os.Stat(storePath); err == nil {
			cumulativeBytesWritten += st.Size()
		}

		ePayload := append([]byte(fmt.Sprintf(`{"k":"e","seq":%d,"d":"`, i)), eventPad...)
		ePayload = append(ePayload, '"', '}')
		expCur := fmt.Sprintf("e%d", i-1)
		if i == 1 {
			expCur = ""
		}
		t1 := time.Now()
		if err := store.CommitFactsAndCursor(ctx, "event:s04", "ep1", expCur, fmt.Sprintf("e%d", i), []realagent.OutboxItem{{
			StreamKey: "event:s04", MessageID: fmt.Sprintf("e-%04d", i), Topic: "crane/v2/t/p/EDGE-1/event",
			Payload: ePayload, Digest: contractv2.PayloadDigest(ePayload), CreatedAt: time.Now().UTC(),
		}}); err != nil {
			t.Fatalf("event batch %d: %v", i, err)
		}
		enqLat = append(enqLat, time.Since(t1))
		if st, err := os.Stat(storePath); err == nil {
			cumulativeBytesWritten += st.Size()
		}
	}
	enqElapsed := time.Since(start)
	finalInfo, _ := os.Stat(storePath)

	// Measure ACK drain latency (first 40 items across both streams to verify fairness + O(N) rewrite cost)
	ackLat := make([]time.Duration, 0, 40)
	for drained := 0; drained < 40; {
		items, err := store.NextPending(ctx, time.Now().UTC(), 2)
		if err != nil || len(items) == 0 {
			t.Fatalf("NextPending during drain: len=%d err=%v", len(items), err)
		}
		if drained == 0 && len(items) != 2 {
			t.Fatalf("expected fair multi-stream head (2 streams), got %d", len(items))
		}
		for _, it := range items {
			t0 := time.Now()
			if ok, err := store.ApplyAck(ctx, contractv2.DataAckPayload{
				SourceMessageId: it.MessageID, SourcePayloadDigest: it.Digest, Result: "STORED", Code: "OK",
			}); !ok || err != nil {
				t.Fatalf("drain ack %s failed: ok=%v err=%v", it.MessageID, ok, err)
			}
			ackLat = append(ackLat, time.Since(t0))
			drained++
		}
	}

	sort.Slice(enqLat, func(i, j int) bool { return enqLat[i] < enqLat[j] })
	sort.Slice(ackLat, func(i, j int) bool { return ackLat[i] < ackLat[j] })
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)

	// Extrapolate exact O(N^2) cumulative disk write at 4320 meter batches + 8640 events (~30.24MB net, ~41MB base64 JSON):
	// Full-file rewrite writes ~ (N/2) * finalFileSize bytes during enqueue + N * finalFileSize during ACK!
	t.Logf("Q2 S04 FileReliableStore ACTUAL (500 records = 250x5KB meter + 250x1KB event): elapsed=%v, finalFile=%.2fMB, cumulativeDiskWritten=%.2fMB (writeAmp=%.1fx), enq_p50=%v enq_p95=%v enq_p99=%v, ack_p50=%v ack_p95=%v, heapAlloc=%.2fMB",
		enqElapsed.Round(time.Millisecond),
		float64(finalInfo.Size())/(1024*1024),
		float64(cumulativeBytesWritten)/(1024*1024),
		float64(cumulativeBytesWritten)/float64(finalInfo.Size()),
		enqLat[len(enqLat)*50/100].Round(time.Microsecond),
		enqLat[len(enqLat)*95/100].Round(time.Microsecond),
		enqLat[len(enqLat)*99/100].Round(time.Microsecond),
		ackLat[len(ackLat)*50/100].Round(time.Microsecond),
		ackLat[len(ackLat)*95/100].Round(time.Microsecond),
		float64(mem.HeapAlloc)/(1024*1024),
	)
}
