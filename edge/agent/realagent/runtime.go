package realagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eclipse/paho.golang/autopaho"
	"github.com/eclipse/paho.golang/paho"
	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/edge/agent/internal/boot"
	"github.com/guolichen007/crane-operations-platform/internal/platform"
	"github.com/guolichen007/crane-operations-platform/internal/platform/filelock"
)

// OutboxItem represents an immutable reliable V2 wire message persisted before publish.
type OutboxItem struct {
	ID         int64
	StreamKey  string
	MessageID  string
	Topic      string
	Payload    []byte
	Digest     string
	CreatedAt  time.Time
	Attempts   int
	RetryAt    time.Time
	State      string // PENDING | STORED | REJECTED
	ResultCode string
}

// ReliableStore abstracts durable atomic fact+cursor persistence (implemented by SQLite store in F4).
type ReliableStore interface {
	CommitFactsAndCursor(ctx context.Context, streamKey, sourceEpoch, expectedCursor, nextCursor string, items []OutboxItem) error
	GetCursor(ctx context.Context, streamKey string) (epoch string, cursor string, err error)
	NextPending(ctx context.Context, now time.Time, limit int) ([]OutboxItem, error)
	MarkRetry(ctx context.Context, messageID string, nextRetry time.Time, code string) error
	ApplyAck(ctx context.Context, ack contractv2.DataAckPayload) (applied bool, err error)
	Depth(ctx context.Context) (int64, error)
	Close() error
}

// Transport abstracts MQTT 5 V2 network transport so offline/fault/real-broker paths share exact logic.
type Transport interface {
	Start(ctx context.Context, will func() (topic string, payload []byte, err error), onAck func(contractv2.DataAckPayload), onConnUp func(connGen int64, subReady bool), onConnDown func(connGen int64)) error
	PublishRaw(ctx context.Context, topic string, qos byte, retain bool, payload []byte) error
	Close(ctx context.Context) error
}

// MQTTv2Transport implements Transport over Paho v5 autopaho with mTLS and connection-generation fencing.
type MQTTv2Transport struct {
	BrokerURL string
	CertDir   string
	ClientID  string
	SubTopics []string
	WillDelay uint32

	mu       sync.Mutex
	cm       *autopaho.ConnectionManager
	connGen  atomic.Int64
	subReady atomic.Bool
}

func (t *MQTTv2Transport) Start(ctx context.Context, will func() (string, []byte, error), onAck func(contractv2.DataAckPayload), onConnUp func(int64, bool), onConnDown func(int64)) error {
	u, err := url.Parse(t.BrokerURL)
	if err != nil || u.Scheme != "tls" {
		return errors.New("MQTTv2 requires tls:// brokerUrl")
	}
	tlsCfg, err := platform.TLS(t.CertDir, t.ClientID)
	if err != nil {
		return err
	}
	cfg := autopaho.ClientConfig{
		ServerUrls:                    []*url.URL{u},
		TlsCfg:                        tlsCfg,
		KeepAlive:                     10,
		CleanStartOnInitialConnection: false,
		SessionExpiryInterval:         3600,
		ConnectTimeout:                platform.Timeout(),
		ReconnectBackoff: func(n int) time.Duration {
			if n > 5 {
				n = 5
			}
			return time.Duration(1<<n) * time.Second
		},
		ClientConfig: paho.ClientConfig{
			ClientID:                   t.ClientID,
			EnableManualAcknowledgment: true,
			OnPublishReceived: []func(paho.PublishReceived) (bool, error){
				func(p paho.PublishReceived) (bool, error) {
					env, err := contractv2.Decode(p.Packet.Topic, p.Packet.Payload)
					if err != nil {
						_ = p.Client.Ack(p.Packet)
						return true, nil
					}
					if env.Kind == "DATA_ACK" && onAck != nil {
						if ack, err := contractv2.Payload[contractv2.DataAckPayload](env); err == nil {
							onAck(ack)
						}
					}
					return true, p.Client.Ack(p.Packet)
				},
			},
		},
	}
	if will != nil {
		delay := t.WillDelay
		if delay == 0 {
			delay = 5
		}
		cfg.WillProperties = &paho.WillProperties{WillDelayInterval: &delay}
		cfg.ConnectPacketBuilder = func(pkt *paho.Connect, _ *url.URL) (*paho.Connect, error) {
			topic, payload, err := will()
			if err != nil {
				return nil, err
			}
			pkt.WillMessage = &paho.WillMessage{Topic: topic, QoS: 1, Retain: true, Payload: payload}
			pkt.WillProperties = &paho.WillProperties{WillDelayInterval: &delay}
			return pkt, nil
		}
	}
	cfg.OnConnectionDown = func() bool {
		gen := t.connGen.Load()
		t.subReady.Store(false)
		if onConnDown != nil {
			onConnDown(gen)
		}
		return true
	}
	cfg.OnConnectionUp = func(cm *autopaho.ConnectionManager, _ *paho.Connack) {
		gen := t.connGen.Add(1)
		t.subReady.Store(false)
		go func(myGen int64) {
			subOK := true
			if len(t.SubTopics) > 0 {
				subCtx, cancel := context.WithTimeout(ctx, platform.Timeout())
				defer cancel()
				opts := make([]paho.SubscribeOptions, 0, len(t.SubTopics))
				for _, topic := range t.SubTopics {
					opts = append(opts, paho.SubscribeOptions{Topic: topic, QoS: 1})
				}
				ack, err := cm.Subscribe(subCtx, &paho.Subscribe{Subscriptions: opts})
				if err != nil {
					subOK = false
				} else {
					for _, reason := range ack.Reasons {
						if reason >= 128 {
							subOK = false
							break
						}
					}
				}
			}
			// Fence: an async subscribe completion for an older connection NEVER marks a newer connection ready!
			if t.connGen.Load() != myGen {
				return
			}
			t.subReady.Store(subOK)
			if onConnUp != nil {
				onConnUp(myGen, subOK)
			}
		}(gen)
	}
	cm, err := autopaho.NewConnection(ctx, cfg)
	if err != nil {
		return err
	}
	t.mu.Lock()
	t.cm = cm
	t.mu.Unlock()
	return nil
}

func (t *MQTTv2Transport) PublishRaw(ctx context.Context, topic string, qos byte, retain bool, payload []byte) error {
	if err := contractv2.CheckPacketSize(topic, payload); err != nil {
		return err
	}
	t.mu.Lock()
	cm := t.cm
	t.mu.Unlock()
	if cm == nil {
		return errors.New("mqtt transport not started")
	}
	pubCtx, cancel := context.WithTimeout(ctx, platform.Timeout())
	defer cancel()
	_, err := cm.Publish(pubCtx, &paho.Publish{
		Topic:   topic,
		QoS:     qos,
		Retain:  retain,
		Payload: payload,
	})
	return err
}

func (t *MQTTv2Transport) Close(ctx context.Context) error {
	t.mu.Lock()
	cm := t.cm
	t.mu.Unlock()
	if cm == nil {
		return nil
	}
	return cm.Disconnect(ctx)
}

// ConnectionTracker enforces connection-generation fencing for subscription readiness & BIRTH state.
type ConnectionTracker struct {
	mu           sync.RWMutex
	gen          int64
	connected    bool
	subReady     bool
	birthSentGen int64
}

func (ct *ConnectionTracker) OnUp(gen int64, subReady bool) bool {
	ct.mu.Lock()
	defer ct.mu.Unlock()
	if gen < ct.gen {
		return false
	}
	ct.gen = gen
	ct.connected = true
	ct.subReady = subReady
	return true
}

func (ct *ConnectionTracker) OnDown(gen int64) {
	ct.mu.Lock()
	defer ct.mu.Unlock()
	if gen >= ct.gen {
		ct.connected = false
		ct.subReady = false
	}
}

func (ct *ConnectionTracker) MarkBirthSent(gen int64) {
	ct.mu.Lock()
	defer ct.mu.Unlock()
	if gen == ct.gen {
		ct.birthSentGen = gen
	}
}

func (ct *ConnectionTracker) Status() (gen int64, connected, subReady, birthSent bool) {
	ct.mu.RLock()
	defer ct.mu.RUnlock()
	return ct.gen, ct.connected, ct.subReady, ct.connected && ct.birthSentGen == ct.gen
}

// connFenceBlock reserves a disjoint sequence block per MQTT connection generation (R06, aligned
// with R-E07 V1 connection fencing). Within generation k, BIRTH/HEARTBEAT/DEATH allocate from
// [(k-1)*B + 1, k*B - 1], while the broker Will (LWT) reserves the terminal sequence k*B.
// Thus a current Will ALWAYS terminates its own connection even after thousands of heartbeats,
// while a delayed Will from generation k (k*B) can NEVER close generation k+1 (starts at k*B + 1).
const connFenceBlock = int64(1 << 28)

// Agent runs the 4 decoupled REAL Edge responsibilities in one Go process.
type Agent struct {
	cfg       Config
	adapter   SourceAdapter
	transport Transport
	reliable  ReliableStore
	latest    *LatestStore
	conn      *ConnectionTracker
	logger    *slog.Logger
	nowFn     func() time.Time

	bootID               boot.Identity
	seq                  atomic.Int64
	connSeqMu            sync.Mutex
	connEpoch            int64
	connBaseSeq          int64
	connOffset           int64
	snapshotCnt          atomic.Int64
	birthFails           atomic.Int64
	cursorGapCnt         atomic.Int64
	alarmStateReconciles atomic.Int64
	oversizedDropCnt     atomic.Int64
	outboxFull           atomic.Bool
}

func NewAgent(cfg Config, adapter SourceAdapter, transport Transport, reliable ReliableStore, logger *slog.Logger) (*Agent, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	// R02 fail-closed: enableReliable=true MUST NEVER run silently with a nil ReliableStore!
	if cfg.EnableReliable && reliable == nil {
		return nil, fmt.Errorf("%w: enableReliable=true requires a non-nil qualified ReliableStore", ErrInvalidConfig)
	}
	if adapter == nil {
		adapter = NewHTTPV12Adapter(cfg, nil, nil)
	}
	if transport == nil {
		ackTopic, err := contractv2.Topic(*cfg.TenantID, *cfg.ProjectID, *cfg.RuntimeDeviceID, "event/ack")
		if err != nil {
			return nil, err
		}
		transport = &MQTTv2Transport{
			BrokerURL: *cfg.BrokerURL,
			CertDir:   *cfg.CertDir,
			ClientID:  *cfg.RuntimeDeviceID,
			SubTopics: []string{ackTopic},
			WillDelay: 5,
		}
	}
	if logger == nil {
		logger = platform.Logger("real-agent").With("deviceId", *cfg.RuntimeDeviceID)
	}
	return &Agent{
		cfg:       cfg,
		adapter:   adapter,
		transport: transport,
		reliable:  reliable,
		latest:    &LatestStore{},
		conn:      &ConnectionTracker{},
		logger:    logger,
		nowFn:     func() time.Time { return time.Now().UTC() },
	}, nil
}

func (a *Agent) Latest() *LatestStore                       { return a.latest }
func (a *Agent) SnapshotCount() int64                       { return a.snapshotCnt.Load() }
func (a *Agent) BirthFailures() int64                       { return a.birthFails.Load() }
func (a *Agent) CursorGaps() int64                          { return a.cursorGapCnt.Load() }
func (a *Agent) AlarmStateReconciles() int64                { return a.alarmStateReconciles.Load() }
func (a *Agent) OversizedDrops() int64                      { return a.oversizedDropCnt.Load() }
func (a *Agent) BootIdentity() boot.Identity                { return a.bootID }
func (a *Agent) ConnectionState() (int64, bool, bool, bool) { return a.conn.Status() }

func (a *Agent) beginConnectionFence() (willSeq int64, err error) {
	a.connSeqMu.Lock()
	defer a.connSeqMu.Unlock()
	a.connEpoch++
	willSeq = a.connEpoch * connFenceBlock
	if willSeq <= 0 || willSeq > contractv2.MaxSafeInt {
		return 0, errors.New("v2 connection fence sequence exhausted safe integer range")
	}
	a.connBaseSeq = (a.connEpoch - 1) * connFenceBlock
	a.connOffset = 0
	return willSeq, nil
}

func (a *Agent) nextConnSeq() (int64, error) {
	a.connSeqMu.Lock()
	defer a.connSeqMu.Unlock()
	if a.connEpoch == 0 {
		a.connEpoch = 1
		a.connBaseSeq = 0
	}
	a.connOffset++
	if a.connOffset >= connFenceBlock-1 {
		return 0, errors.New("v2 connection block sequence exhausted")
	}
	seq := a.connBaseSeq + a.connOffset
	if seq <= 0 || seq > contractv2.MaxSafeInt {
		return 0, errors.New("v2 sequence exhausted safe integer range")
	}
	return seq, nil
}

func (a *Agent) buildEnvelope(kind string, seq int64, payload any) (contractv2.Envelope, []byte, error) {
	if seq <= 0 || seq > contractv2.MaxSafeInt {
		return contractv2.Envelope{}, nil, errors.New("v2 sequence exhausted safe integer range")
	}
	env, err := contractv2.WithPayload(contractv2.Envelope{
		SchemaVersion:     2,
		MessageId:         platform.ID(),
		TenantId:          *a.cfg.TenantID,
		ProjectId:         *a.cfg.ProjectID,
		DeviceId:          *a.cfg.RuntimeDeviceID,
		RuntimeInstanceId: *a.cfg.RuntimeInstanceID,
		BindingRevision:   a.cfg.BindingRevision,
		ConfigRevision:    a.cfg.ConfigRevision,
		BootId:            a.bootID.ID,
		BootSeq:           a.bootID.Seq,
		Sequence:          seq,
		SentAt:            a.nowFn().UTC(),
		Kind:              kind,
		CorrelationId:     "",
	}, payload)
	if err != nil {
		return contractv2.Envelope{}, nil, err
	}
	if err := contractv2.Validate(env); err != nil {
		return contractv2.Envelope{}, nil, err
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return contractv2.Envelope{}, nil, err
	}
	return env, raw, nil
}

func (a *Agent) nextEnvelope(kind string, payload any) (contractv2.Envelope, []byte, error) {
	return a.buildEnvelope(kind, a.seq.Add(1), payload)
}

func (a *Agent) nextConnEnvelope(kind string, payload any) (contractv2.Envelope, []byte, error) {
	seq, err := a.nextConnSeq()
	if err != nil {
		return contractv2.Envelope{}, nil, err
	}
	return a.buildEnvelope(kind, seq, payload)
}

// Run starts exclusive directory lock, boot counter, local acquisition, reliable collection,
// and MQTT publication concurrently. Local acquisition ALWAYS starts even if MQTT is unreachable.
func (a *Agent) Run(ctx context.Context) error {
	deviceDir := filepath.Join(*a.cfg.DataDir, *a.cfg.RuntimeDeviceID)
	if err := os.MkdirAll(deviceDir, 0o700); err != nil {
		return fmt.Errorf("create device data dir: %w", err)
	}
	unlock, err := acquireExclusiveLock(filepath.Join(deviceDir, "agent.lock"))
	if err != nil {
		return err
	}
	defer unlock()

	id, err := boot.Start(filepath.Join(deviceDir, "boot.json"))
	if err != nil {
		return fmt.Errorf("boot counter: %w", err)
	}
	a.bootID = id

	var wg sync.WaitGroup
	// 1. Independent snapshot acquisition loop (never blocked by MQTT or BIRTH!)
	wg.Add(1)
	go func() {
		defer wg.Done()
		a.runSnapshotCollector(ctx)
	}()

	// 2. Independent reliable collector loop (meters + events -> atomic ReliableStore)
	if a.cfg.EnableReliable && a.reliable != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.runReliableCollector(ctx)
		}()
	}

	// 3. Independent MQTT V2 publisher loop
	wg.Add(1)
	go func() {
		defer wg.Done()
		a.runPublisher(ctx)
	}()

	<-ctx.Done()
	// Graceful DEATH publish (best-effort with bounded timeout); preserve all local files.
	deathCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	if topic, err := contractv2.Topic(*a.cfg.TenantID, *a.cfg.ProjectID, *a.cfg.RuntimeDeviceID, "presence"); err == nil {
		if _, raw, err := a.nextConnEnvelope("DEATH", contractv2.DeathPayload{Reason: "GRACEFUL"}); err == nil {
			_ = a.transport.PublishRaw(deathCtx, topic, 1, true, raw)
		}
	}
	_ = a.transport.Close(deathCtx)
	cancel()
	wg.Wait()
	return nil
}

func (a *Agent) runSnapshotCollector(ctx context.Context) {
	pollOnce := func() {
		batch, err := a.adapter.ReadSnapshot(ctx)
		if err != nil {
			a.latest.RecordError(err)
			return
		}
		a.latest.Store(batch)
		a.snapshotCnt.Add(1)
	}
	pollOnce()
	ticker := time.NewTicker(a.cfg.PollInterval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pollOnce()
		}
	}
}

func (a *Agent) runReliableCollector(ctx context.Context) {
	meterTicker := time.NewTicker(a.cfg.MeterInterval())
	eventTicker := time.NewTicker(a.cfg.EventInterval())
	defer meterTicker.Stop()
	defer eventTicker.Stop()

	collectMeters := func() {
		if a.outboxFull.Load() {
			return
		}
		res, err := a.adapter.ReadMeters(ctx)
		if err != nil || len(res.Samples) == 0 {
			return
		}
		topic, err := contractv2.Topic(*a.cfg.TenantID, *a.cfg.ProjectID, *a.cfg.RuntimeDeviceID, "meter")
		if err != nil {
			return
		}
		// R-F04 P1-08: Always group by meterCode with uniform per-meter streamKey ("meter:<ns>:<meterCode>")
		// and detect sourceEpoch transitions per meter stream so ordering never splits across streams.
		const maxBatchBytes = 24 * 1024
		flushMeterBatch := func(meterCode string, batch []contractv2.MeterSampleV2) {
			if len(batch) == 0 {
				return
			}
			streamKey := "meter:" + res.SourceNamespace + ":" + meterCode
			if savedEpoch, _, err := a.reliable.GetCursor(ctx, streamKey); err == nil && savedEpoch != "" && res.SourceEpoch != "" && savedEpoch != res.SourceEpoch {
				a.cursorGapCnt.Add(1)
				a.logger.Warn("meter sourceEpoch changed; gap recorded", "event", "meter_source_epoch_changed", "meterCode", meterCode, "oldEpoch", savedEpoch, "newEpoch", res.SourceEpoch)
			}
			env, raw, err := a.nextEnvelope("METER", contractv2.MeterBatchPayload{
				SourceNamespace: res.SourceNamespace,
				SourceEpoch:     res.SourceEpoch,
				Samples:         batch,
			})
			if err != nil || len(raw) > maxBatchBytes || contractv2.CheckPacketSize(topic, raw) != nil {
				a.oversizedDropCnt.Add(1)
				a.logger.Warn("meter batch exceeds V2 packet budget; gap recorded", "event", "meter_batch_oversized", "meterCode", meterCode, "samples", len(batch), "bytes", len(raw))
				return
			}
			item := OutboxItem{
				StreamKey: streamKey,
				MessageID: env.MessageId,
				Topic:     topic,
				Payload:   raw,
				Digest:    contractv2.PayloadDigest(raw),
				CreatedAt: a.nowFn().UTC(),
				State:     "PENDING",
			}
			if err := a.reliable.CommitFactsAndCursor(ctx, streamKey, res.SourceEpoch, "", "", []OutboxItem{item}); err != nil {
				a.outboxFull.Store(true)
				a.logger.Warn("reliable meter commit paused", "event", "reliable_commit_error", "err", err.Error())
			}
		}

		// Preserve input order while emitting at most 1 sample per (meter_id, boot_id, sequence) envelope
		// so each meter stream stays strictly FIFO and never triggers intra-batch sequence collisions.
		for _, s := range res.Samples {
			flushMeterBatch(s.MeterCode, []contractv2.MeterSampleV2{s})
		}
	}

	collectEvents := func() {
		if a.outboxFull.Load() {
			return
		}
		streamKey := "event:" + *a.cfg.SourceNamespace
		savedEpoch, cursor, err := a.reliable.GetCursor(ctx, streamKey)
		if err != nil {
			return
		}
		res, err := a.adapter.ReadEvents(ctx, cursor)
		if errors.Is(err, ErrCursorExpired) {
			a.cursorGapCnt.Add(1)
			a.logger.Warn("event source cursor expired (410); initiating ALARM_STATE reconciliation recovery", "event", "cursor_gap", "cursor", cursor)
			// R-F04 P0-03: Recover via complete active-alarm snapshot + atomic (ALARM_STATE + new cursor) commit.
			// Never silently clear cursor if source does not provide a complete active state snapshot!
			reader, ok := a.adapter.(AlarmStateSnapshotReader)
			if !ok {
				a.logger.Warn("adapter does not support active alarm state reconciliation; holding cursor fail-closed", "event", "cursor_gap_manual_required", "cursor", cursor)
				return
			}
			snapRes, sErr := reader.ReadAlarmState(ctx)
			if sErr != nil || !snapRes.Complete || snapRes.ThroughCursor == "" {
				a.logger.Warn("alarm state snapshot unavailable or incomplete; holding cursor fail-closed", "event", "cursor_gap_reconcile_incomplete", "complete", snapRes.Complete, "throughCursor", snapRes.ThroughCursor)
				return
			}
			stateTopic, tErr := contractv2.Topic(*a.cfg.TenantID, *a.cfg.ProjectID, *a.cfg.RuntimeDeviceID, "alarm/state")
			if tErr != nil {
				return
			}
			throughCopy := snapRes.ThroughCursor
			env, raw, eErr := a.nextEnvelope("ALARM_STATE", contractv2.AlarmStatePayload{
				SourceNamespace:  snapRes.SourceNamespace,
				SourceEpoch:      snapRes.SourceEpoch,
				Scope:            snapRes.Scope,
				SnapshotId:       snapRes.SnapshotID,
				Complete:         snapRes.Complete,
				AsOf:             snapRes.AsOf.UTC(),
				ThroughCursor:    &throughCopy,
				ActiveConditions: snapRes.ActiveConditions,
			})
			if eErr != nil || contractv2.CheckPacketSize(stateTopic, raw) != nil {
				a.oversizedDropCnt.Add(1)
				a.logger.Warn("ALARM_STATE snapshot exceeds V2 packet budget; holding cursor fail-closed", "event", "alarm_state_oversized")
				return
			}
			reconcileItem := OutboxItem{
				StreamKey: streamKey,
				MessageID: env.MessageId,
				Topic:     stateTopic,
				Payload:   raw,
				Digest:    contractv2.PayloadDigest(raw),
				CreatedAt: a.nowFn().UTC(),
				State:     "PENDING",
			}
			if cErr := a.reliable.CommitFactsAndCursor(ctx, streamKey, snapRes.SourceEpoch, cursor, snapRes.ThroughCursor, []OutboxItem{reconcileItem}); cErr != nil {
				a.outboxFull.Store(true)
				a.logger.Warn("ALARM_STATE recovery commit paused", "event", "cursor_gap_reconcile_commit_error", "err", cErr.Error())
				return
			}
			a.alarmStateReconciles.Add(1)
			a.logger.Info("event cursor recovered via complete ALARM_STATE snapshot", "event", "cursor_gap_recovered", "oldCursor", cursor, "newCursor", snapRes.ThroughCursor, "activeCount", len(snapRes.ActiveConditions))
			return
		}
		if err != nil {
			return
		}
		// R09: Detect sourceEpoch change explicitly rather than discarding savedEpoch!
		if savedEpoch != "" && res.SourceEpoch != "" && res.SourceEpoch != savedEpoch {
			a.cursorGapCnt.Add(1)
			a.logger.Warn("event sourceEpoch changed; re-reading from start of new epoch with explicit gap", "event", "source_epoch_changed", "oldEpoch", savedEpoch, "newEpoch", res.SourceEpoch)
			res, err = a.adapter.ReadEvents(ctx, "")
			if err != nil {
				return
			}
		}
		if len(res.Events) == 0 {
			return
		}
		items := make([]OutboxItem, 0, len(res.Events))
		for _, ev := range res.Events {
			suffix := "event"
			kind := "EVENT"
			if ev.EventType == "OCCURRED" || ev.EventType == "CLEARED" {
				suffix = "alarm"
				kind = "ALARM"
			}
			topic, err := contractv2.Topic(*a.cfg.TenantID, *a.cfg.ProjectID, *a.cfg.RuntimeDeviceID, suffix)
			if err != nil {
				return
			}
			env, raw, err := a.nextEnvelope(kind, ev)
			if err != nil || contractv2.CheckPacketSize(topic, raw) != nil {
				a.oversizedDropCnt.Add(1)
				a.logger.Warn("event exceeds V2 packet budget; gap recorded", "event", "event_oversized", "factId", ev.FactId)
				return
			}
			items = append(items, OutboxItem{
				StreamKey: streamKey,
				MessageID: env.MessageId,
				Topic:     topic,
				Payload:   raw,
				Digest:    contractv2.PayloadDigest(raw),
				CreatedAt: a.nowFn().UTC(),
				State:     "PENDING",
			})
		}
		if err := a.reliable.CommitFactsAndCursor(ctx, streamKey, res.SourceEpoch, cursor, res.NextCursor, items); err != nil {
			a.outboxFull.Store(true)
			a.logger.Warn("reliable event commit paused; cursor NOT advanced", "event", "reliable_commit_error", "err", err.Error())
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-meterTicker.C:
			collectMeters()
		case <-eventTicker.C:
			collectEvents()
		}
	}
}

func (a *Agent) runPublisher(ctx context.Context) {
	connEvents := make(chan int64, 4)
	willFn := func() (string, []byte, error) {
		topic, err := contractv2.Topic(*a.cfg.TenantID, *a.cfg.ProjectID, *a.cfg.RuntimeDeviceID, "presence")
		if err != nil {
			return "", nil, err
		}
		// R06: Reserve the terminal sequence of a fresh connection generation block for this Will.
		willSeq, err := a.beginConnectionFence()
		if err != nil {
			return "", nil, err
		}
		_, raw, err := a.buildEnvelope("LWT", willSeq, contractv2.DeathPayload{Reason: "UNEXPECTED_DISCONNECT"})
		return topic, raw, err
	}
	onAck := func(ack contractv2.DataAckPayload) {
		if a.reliable == nil {
			return
		}
		if applied, err := a.reliable.ApplyAck(ctx, ack); err == nil && applied {
			a.outboxFull.Store(false)
		}
	}
	onUp := func(gen int64, subReady bool) {
		if a.conn.OnUp(gen, subReady) {
			select {
			case connEvents <- gen:
			default:
			}
		}
	}
	onDown := func(gen int64) {
		a.conn.OnDown(gen)
	}

	if err := a.transport.Start(ctx, willFn, onAck, onUp, onDown); err != nil {
		// Network / transport startup failure MUST NOT crash local acquisition!
		a.logger.Warn("MQTT transport start unavailable; local acquisition continues", "event", "mqtt_start_failed", "err", err.Error())
		<-ctx.Done()
		return
	}

	presenceTopic, _ := contractv2.Topic(*a.cfg.TenantID, *a.cfg.ProjectID, *a.cfg.RuntimeDeviceID, "presence")
	hbTopic, _ := contractv2.Topic(*a.cfg.TenantID, *a.cfg.ProjectID, *a.cfg.RuntimeDeviceID, "heartbeat")
	snapTopic, _ := contractv2.Topic(*a.cfg.TenantID, *a.cfg.ProjectID, *a.cfg.RuntimeDeviceID, "shadow/reported")

	sendBirth := func(gen int64) bool {
		_, _, ctrlH, sensH := a.latest.Health()
		sw := a.cfg.SoftwareVersion
		if sw == "" {
			sw = "real-agent-v2"
		}
		_, raw, err := a.nextConnEnvelope("BIRTH", contractv2.BirthPayload{
			EdgeHealth:       "OK",
			ControllerHealth: ctrlH,
			SensorHealth:     sensH,
			SoftwareVersion:  sw,
			SourceNamespace:  *a.cfg.SourceNamespace,
		})
		if err != nil {
			a.birthFails.Add(1)
			return false
		}
		if err := a.transport.PublishRaw(ctx, presenceTopic, 1, true, raw); err != nil {
			a.birthFails.Add(1)
			return false
		}
		a.conn.MarkBirthSent(gen)
		return true
	}

	hbTicker := time.NewTicker(a.cfg.HeartbeatInterval())
	snapTicker := time.NewTicker(a.cfg.SnapshotInterval())
	outboxTicker := time.NewTicker(500 * time.Millisecond)
	defer hbTicker.Stop()
	defer snapTicker.Stop()
	defer outboxTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case gen := <-connEvents:
			_ = sendBirth(gen)
		case <-hbTicker.C:
			gen, connected, subReady, birthSent := a.conn.Status()
			if !connected {
				continue
			}
			if !birthSent {
				_ = sendBirth(gen)
			}
			lastRead, readErrs, ctrlH, sensH := a.latest.Health()
			var depth int64
			if a.reliable != nil {
				if d, err := a.reliable.Depth(ctx); err == nil {
					depth = d
				}
			}
			_, raw, err := a.nextConnEnvelope("HEARTBEAT", contractv2.HeartbeatPayload{
				EdgeHealth:        "OK",
				ControllerHealth:  ctrlH,
				SensorHealth:      sensH,
				SubscriptionReady: subReady,
				LastSourceReadAt:  lastRead,
				SourceReadErrors:  readErrs,
				OutboxDepth:       depth,
			})
			if err == nil {
				_ = a.transport.PublishRaw(ctx, hbTopic, 0, false, raw)
			}
		case <-snapTicker.C:
			gen, connected, _, birthSent := a.conn.Status()
			if !connected {
				continue
			}
			if !birthSent {
				if !sendBirth(gen) {
					continue
				}
			}
			batch, ok := a.latest.Load()
			if !ok {
				continue
			}
			// Latest snapshot is published directly from LatestStore (never blocked by outbox backlog, never retained).
			_, raw, err := a.nextEnvelope("SNAPSHOT", contractv2.SnapshotPayload{
				SourceNamespace: batch.SourceNamespace,
				SourceEpoch:     batch.SourceEpoch,
				Observations:    batch.Observations,
			})
			if err == nil {
				_ = a.transport.PublishRaw(ctx, snapTopic, 1, false, raw)
			}
		case <-outboxTicker.C:
			if a.reliable == nil {
				continue
			}
			_, connected, subReady, birthSent := a.conn.Status()
			if !connected || !subReady || !birthSent {
				continue
			}
			items, err := a.reliable.NextPending(ctx, a.nowFn().UTC(), 4)
			if err != nil {
				continue
			}
			for _, item := range items {
				// Re-publish exact persisted raw bytes without re-marshalling!
				if err := a.transport.PublishRaw(ctx, item.Topic, 1, false, item.Payload); err != nil {
					_ = a.reliable.MarkRetry(ctx, item.MessageID, a.nowFn().UTC().Add(2*time.Second), "PUBLISH_ERROR")
				} else {
					_ = a.reliable.MarkRetry(ctx, item.MessageID, a.nowFn().UTC().Add(3*time.Second), "AWAITING_ACK")
				}
			}
		}
	}
}

func acquireExclusiveLock(lockPath string) (func(), error) {
	fl, err := filelock.TryLock(lockPath)
	if err != nil {
		return nil, fmt.Errorf("dataDir is already locked by another real-agent instance (%s): %w", lockPath, err)
	}
	return func() {
		_ = fl.Unlock()
	}, nil
}
