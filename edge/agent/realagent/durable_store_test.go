package realagent_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/edge/agent/realagent"
)

func TestFileReliableStoreT07(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := realagent.OpenFileReliableStore(dir, 16*1024)
	if err != nil {
		t.Fatal(err)
	}

	raw1 := []byte(`{"fact":"meter-1","val":"100"}`)
	raw2 := []byte(`{"fact":"meter-2","val":"200"}`)
	d1 := contractv2.PayloadDigest(raw1)
	d2 := contractv2.PayloadDigest(raw2)

	// 1. Atomic commit of facts + cursor
	item1 := realagent.OutboxItem{
		StreamKey: "meter:ns1", MessageID: "msg-1", Topic: "crane/v2/t/p/EDGE-1/meter",
		Payload: append([]byte(nil), raw1...), Digest: d1, CreatedAt: time.Now().UTC(),
	}
	if err := store.CommitFactsAndCursor(ctx, "meter:ns1", "ep1", "", "cur-1", []realagent.OutboxItem{item1}); err != nil {
		t.Fatal(err)
	}
	// Mutating caller slice must NOT alter persisted bytes
	item1.Payload[0] = 'X'

	// 2. Same messageId with different payload -> ErrDigestConflict
	conflict := realagent.OutboxItem{
		StreamKey: "meter:ns1", MessageID: "msg-1", Topic: "crane/v2/t/p/EDGE-1/meter",
		Payload: raw2, Digest: d2, CreatedAt: time.Now().UTC(),
	}
	if err := store.CommitFactsAndCursor(ctx, "meter:ns1", "ep1", "cur-1", "cur-2", []realagent.OutboxItem{conflict}); !errors.Is(err, realagent.ErrDigestConflict) {
		t.Fatalf("same-ID different digest: got %v, want ErrDigestConflict", err)
	}
	// Cursor must NOT have advanced on failed commit
	if _, cur, _ := store.GetCursor(ctx, "meter:ns1"); cur != "cur-1" {
		t.Fatalf("cursor advanced after conflict: got %q, want cur-1", cur)
	}

	// 3. Commit second item in same stream -> FIFO per stream returns ONLY msg-1 until msg-1 is ACKed!
	item2 := realagent.OutboxItem{
		StreamKey: "meter:ns1", MessageID: "msg-2", Topic: "crane/v2/t/p/EDGE-1/meter",
		Payload: raw2, Digest: d2, CreatedAt: time.Now().UTC(),
	}
	if err := store.CommitFactsAndCursor(ctx, "meter:ns1", "ep1", "cur-1", "cur-2", []realagent.OutboxItem{item2}); err != nil {
		t.Fatal(err)
	}
	pending, err := store.NextPending(ctx, time.Now().UTC(), 10)
	if err != nil || len(pending) != 1 || pending[0].MessageID != "msg-1" {
		t.Fatalf("FIFO head expected msg-1 only, got %+v err=%v", pending, err)
	}
	if !bytes.Equal(pending[0].Payload, raw1) {
		t.Fatal("persisted raw bytes mutated!")
	}

	// 4. Simulate crash/restart by closing lock & reopening store from disk
	_ = store.Close()
	reopened, err := realagent.OpenFileReliableStore(dir, 16*1024)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, cur, _ := reopened.GetCursor(ctx, "meter:ns1"); cur != "cur-2" {
		t.Fatalf("cursor lost across restart: got %q", cur)
	}
	if depth, _ := reopened.Depth(ctx); depth != 2 {
		t.Fatalf("depth after restart = %d, want 2", depth)
	}

	// 5. Wrong-digest ACK MUST be rejected; item stays pending
	if applied, err := reopened.ApplyAck(ctx, contractv2.DataAckPayload{
		SourceMessageId: "msg-1", SourcePayloadDigest: strings.Repeat("0", 64), Result: "STORED", Code: "OK",
	}); applied || !errors.Is(err, realagent.ErrDigestConflict) {
		t.Fatalf("wrong digest ACK: applied=%v err=%v, want false + ErrDigestConflict", applied, err)
	}

	// 6. RETRY ACK is non-terminal; item stays pending
	if applied, err := reopened.ApplyAck(ctx, contractv2.DataAckPayload{
		SourceMessageId: "msg-1", SourcePayloadDigest: d1, Result: "RETRY", Code: "TEMP_DB",
	}); applied || err != nil {
		t.Fatalf("RETRY ACK: applied=%v err=%v", applied, err)
	}
	if depth, _ := reopened.Depth(ctx); depth != 2 {
		t.Fatalf("depth after RETRY = %d, want 2", depth)
	}

	// 7. Valid STORED ACK settles msg-1 and unlocks msg-2
	if applied, err := reopened.ApplyAck(ctx, contractv2.DataAckPayload{
		SourceMessageId: "msg-1", SourcePayloadDigest: d1, Result: "STORED", Code: "OK",
	}); !applied || err != nil {
		t.Fatalf("valid STORED ACK failed: applied=%v err=%v", applied, err)
	}
	pending2, err := reopened.NextPending(ctx, time.Now().UTC(), 10)
	if err != nil || len(pending2) != 1 || pending2[0].MessageID != "msg-2" {
		t.Fatalf("after msg-1 ACK expected msg-2, got %+v err=%v", pending2, err)
	}

	// 8. Disk budget full refuses commit WITHOUT advancing cursor
	huge := bytes.Repeat([]byte("a"), 20*1024)
	hugeItem := realagent.OutboxItem{
		StreamKey: "meter:ns1", MessageID: "msg-3", Topic: "crane/v2/t/p/EDGE-1/meter",
		Payload: huge, Digest: contractv2.PayloadDigest(huge), CreatedAt: time.Now().UTC(),
	}
	if err := reopened.CommitFactsAndCursor(ctx, "meter:ns1", "ep1", "cur-2", "cur-3", []realagent.OutboxItem{hugeItem}); !errors.Is(err, realagent.ErrDiskBudgetFull) {
		t.Fatalf("disk full: got %v, want ErrDiskBudgetFull", err)
	}
	if _, cur, _ := reopened.GetCursor(ctx, "meter:ns1"); cur != "cur-2" {
		t.Fatalf("cursor advanced when disk full: got %q, want cur-2", cur)
	}
}
