package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	contract "github.com/guolichen007/crane-operations-platform/contracts/go"
	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/deploy/postgres/migrations"
	"github.com/guolichen007/crane-operations-platform/internal/commissioning"
	"github.com/guolichen007/crane-operations-platform/internal/geo"
	"github.com/guolichen007/crane-operations-platform/internal/metering"
	"github.com/guolichen007/crane-operations-platform/internal/operations"
	"github.com/guolichen007/crane-operations-platform/services/cloud-api/internal/alarm"
	"github.com/guolichen007/crane-operations-platform/services/cloud-api/internal/v2ingest"
	"log/slog"
	"strings"

	"github.com/guolichen007/crane-operations-platform/internal/fleet"
	"github.com/guolichen007/crane-operations-platform/internal/inventory"
	"github.com/guolichen007/crane-operations-platform/internal/kcadmin"
	"github.com/guolichen007/crane-operations-platform/internal/personnel"
	"github.com/guolichen007/crane-operations-platform/internal/platform"
	"github.com/guolichen007/crane-operations-platform/internal/webauth"
	"github.com/guolichen007/crane-operations-platform/services/cloud-api/internal/device"
	"github.com/guolichen007/crane-operations-platform/services/cloud-api/internal/session"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"
)

func Run(args []string) error {
	c, e := platform.Load(args)
	if e != nil {
		return e
	}
	// Operations summary configuration and the embedded administrative index are checked first
	// at startup: out-of-range OPS_* values or a corrupt index refuse to start (never defaulted).
	opsConfig, e := operations.LoadConfig(os.LookupEnv)
	if e != nil {
		return e
	}
	if _, e = geo.Default(); e != nil {
		return e
	}
	if e = c.ValidateCloud(); e != nil {
		return e
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	logger := platform.Logger("cloud-api")
	db, e := sql.Open("pgx", c.DatabaseURL)
	if e != nil {
		return e
	}
	defer db.Close()
	db.SetMaxOpenConns(10)
	startup, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	if e = db.PingContext(startup); e != nil {
		return e
	}
	if c.Migrate {
		goose.SetLogger(goose.NopLogger())
		goose.SetBaseFS(migrations.Files)
		if e = goose.SetDialect("postgres"); e != nil {
			return e
		}
		if e = goose.UpContext(startup, db, "."); e != nil {
			return e
		}
	}
	if c.InventoryFile != "" {
		imported, err := inventory.Startup(ctx, db, c.InventoryFile)
		if err != nil {
			return err
		}
		logger.Info("startup inventory", "event", "inventory_startup", "imported", imported)
	}
	manifest, e := fleet.Load(c.FleetFile, 20, c.FleetFile == "", false)
	if e != nil {
		return e
	}
	if c.FleetFile != "" {
		if e = device.ValidateFleet(startup, db, manifest); e != nil {
			return e
		}
	}
	store, e := device.New(ctx, db)
	if e != nil {
		return e
	}
	activeRuntime := func(v contract.Shadow) bool {
		return c.FleetFile == "" || fleet.Allows(manifest, contract.Envelope{TenantId: v.TenantId, ProjectId: v.ProjectId, DeviceId: v.DeviceId})
	}
	listRuntime := func() []contract.Shadow {
		values := []contract.Shadow{}
		for _, v := range store.List() {
			if activeRuntime(v) {
				values = append(values, v)
			}
		}
		return values
	}
	// R07: Enforce persistent external revocation manifest & post-restore freeze gate BEFORE starting MQTT ingest.
	recRep, err := commissioning.ApplyStartupRecoveryGate(
		startup,
		db,
		os.Getenv("CRANE_EXTERNAL_REVOCATION_FILE"),
		os.Getenv("CRANE_RESTORE_FREEZE_FILE"),
		time.Now().UTC(),
	)
	if err != nil {
		return fmt.Errorf("startup recovery gate failed (fail-closed): %w", err)
	}
	if recRep.ExternalRevokedLoaded > 0 || recRep.RestoreFreezeApplied {
		logger.Warn("startup recovery gate enforced", "event", "startup_recovery_gate",
			"externalRevokedLoaded", recRep.ExternalRevokedLoaded,
			"restoreFreezeApplied", recRep.RestoreFreezeApplied,
			"frozenRuntimes", recRep.FrozenRuntimes,
			"restoreEpoch", recRep.RestoreEpoch)
	}

	leases := session.New(db, time.Duration(c.TTL)*time.Second, time.Duration(c.Grace)*time.Second)
	var wsClients atomic.Int64
	rt, e := startRuntime(ctx, c, db, manifest, store, leases, logger)
	if e != nil {
		return e
	}
	defer rt.broker.CM.Disconnect(context.Background())
	broker, mqttUp, mqttMessages, dbErrors, eventAcks := rt.broker, &rt.mqttUp, &rt.mqttMessages, &rt.dbErrors, &rt.eventAcks
	mux := http.NewServeMux()
	respond := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /health/live", func(w http.ResponseWriter, r *http.Request) { respond(w, 200, map[string]string{"status": "alive"}) })
	mux.HandleFunc("GET /health/ready", func(w http.ResponseWriter, r *http.Request) {
		check, done := context.WithTimeout(r.Context(), 2*time.Second)
		defer done()
		if !mqttUp.Load() || db.PingContext(check) != nil {
			respond(w, 503, map[string]string{"status": "not-ready"})
			return
		}
		checkMQTT, doneMQTT := context.WithTimeout(r.Context(), time.Second)
		defer doneMQTT()
		if broker.CM.AwaitConnection(checkMQTT) != nil {
			respond(w, 503, map[string]string{"status": "mqtt-down"})
			return
		}
		respond(w, 200, map[string]string{"status": "ready"})
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		connected := 0
		for _, v := range listRuntime() {
			if v.Presence.Connectivity == "MQTT_CONNECTED" {
				connected++
			}
		}
		alarms, err := alarm.List(r.Context(), db)
		if err != nil {
			dbErrors.Add(1)
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		fmt.Fprintf(w, "mqtt_connected_devices %d\nremote_sessions 0\nmqtt_messages_total %d\nalarms_total %d\npointcloud_frames_total 0\npointcloud_frames_dropped_total 0\nwebsocket_clients %d\ndb_query_errors_total %d\n", connected, mqttMessages.Load(), len(alarms), wsClients.Load(), dbErrors.Load())
		fmt.Fprint(w, leases.Metrics(r.Context()))
		fmt.Fprintf(w, "event_application_acks_total %d\nmqtt_reconnects_total %d\n", eventAcks.Load(), platform.MQTTReconnects.Load())
		// R9 A3: broker connection monitoring (failed attempts, current outage length, up flag).
		up := 0
		if mqttUp.Load() {
			up = 1
		}
		fmt.Fprintf(w, "mqtt_connected %d\nmqtt_connect_failures_total %d\nmqtt_down_seconds %d\nmeter_batches_total %d\n", up, platform.MQTTConnectFailures.Load(), platform.MQTTDownSeconds(time.Now()), meterBatches.Load())
	})
	handlers := &apiHandler{config: c, db: db, store: store, leases: leases, active: activeRuntime, list: listRuntime,
		logger: logger, wsClients: &wsClients, dbErrors: dbErrors, ops: opsConfig, evaluate: rt.evaluate}
	if c.Env == "production" {
		clientSecret, err := platform.PrivateSecret(c.Production.ClientSecretFile, 32)
		if err != nil {
			return err
		}
		serverSecret, err := platform.PrivateSecret(c.Production.SessionSecretFile, 32)
		if err != nil {
			return err
		}
		handlers.web, err = webauth.New(startup, db, webauth.Config{PublicURL: c.Production.PublicURL, Issuer: c.Production.Issuer,
			ClientID: c.Production.ClientID, ClientSecret: clientSecret, ServerSecret: serverSecret,
			AbsoluteTTL: time.Duration(c.Production.AbsoluteSeconds) * time.Second, IdleTTL: time.Duration(c.Production.IdleSeconds) * time.Second,
			TrustedProxies: c.Production.TrustedProxyCIDRs})
		if err != nil {
			return err
		}
	}
	handlers.personnel = &personnel.Service{DB: db, RevokeLive: handlers.revokeLiveFor}
	if handlers.web != nil {
		handlers.personnel.Issuer = handlers.web.Issuer()
		if c.Production.AccountSecretFile != "" {
			secret, err := platform.PrivateSecret(c.Production.AccountSecretFile, 32)
			if err != nil {
				return err
			}
			admin, err := kcadmin.New(c.Production.Issuer, c.Production.KeycloakInternalURL, c.Production.AccountClientID, secret, nil)
			if err != nil {
				return err
			}
			handlers.personnel.IdP = admin
		} else {
			logger.Warn("account service not configured; personnel account operations disabled", "event", "account_service_missing")
		}
	}
	if err := handlers.register(mux); err != nil {
		return err
	}
	srv := &http.Server{Addr: c.HTTP, Handler: mux, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384}
	go func() {
		<-ctx.Done()
		shutdown, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		_ = srv.Shutdown(shutdown)
	}()
	logger.Info("cloud API ready", "event", "listening")
	e = srv.ListenAndServe()
	if errors.Is(e, http.ErrServerClosed) {
		return nil
	}
	return e
}

// runtimeLoop is the cloud side of the MQTT runtime chain (R7: extracted unchanged from Run so the
// SIM-E2E harness drives the exact production ingest): fleet-scoped subscriptions, envelope decode
// and Fleet authorization, shadow/alarm/event persistence with withheld acknowledgment on database
// failure, EVENT_STORED_ACK, WATCH ACK fencing by boot identity, LIVE lease acceptance, and the
// command pump (lease tick, WATCH_START/RENEW/STOP publish, reconnect reconciliation).
type runtimeLoop struct {
	broker                            *platform.Broker
	mqttUp                            atomic.Bool
	mqttMessages, dbErrors, eventAcks atomic.Int64
	evaluate                          chan string
}

// meterBatches counts accepted METER batches (process-wide, /metrics).
var meterBatches atomic.Int64

func startRuntime(ctx context.Context, c platform.Config, db *sql.DB, manifest contract.FleetManifest, store *device.Store, leases *session.Manager, logger *slog.Logger) (*runtimeLoop, error) {
	rt := &runtimeLoop{}
	mqttMessages, dbErrors, eventAcks, mqttUp := &rt.mqttMessages, &rt.dbErrors, &rt.eventAcks, &rt.mqttUp
	ackQueue := make(chan contract.Envelope, 256)
	type v2AckMsg struct {
		topic   string
		payload []byte
		device  string
		msgID   string
	}
	v2AckQueue := make(chan v2AckMsg, 256)
	// R9 B4: maintenance schedules are re-evaluated after new meter data (debounced per asset)
	// and once a minute for calendar progress (offline devices keep progressing).
	evaluate := make(chan string, 64)
	rt.evaluate = evaluate
	go maintenanceLoop(ctx, db, evaluate, logger)
	reconcileAll := make(chan struct{}, 1)
	cloudBoot := platform.ID()
	var cloudSequence atomic.Int64
	allSubs := append(fleet.Subscriptions(manifest), fleet.SubscriptionsV2(manifest)...)
	broker, e := platform.ConnectWithMeta(ctx, c, "cloud-api", allSubs, nil, func(meta platform.MQTTMessageMeta) error {
		topic, b := meta.Topic, meta.Payload
		mqttMessages.Add(1)
		if strings.HasPrefix(topic, "crane/v2/") {
			env2, err := contractv2.Decode(topic, b)
			if err != nil {
				logger.Warn("invalid V2 MQTT envelope", "event", "v2_message_rejected", "reason", err.Error())
				return nil
			}
			callCtx, done := context.WithTimeout(ctx, 5*time.Second)
			defer done()
			var res v2ingest.IngestResult
			switch env2.Kind {
			case "BIRTH", "LWT", "DEATH":
				res, err = v2ingest.HandlePresenceWithOptions(callCtx, db, env2, time.Now().UTC(), meta.Retained)
			case "HEARTBEAT":
				res, err = v2ingest.HandleHeartbeat(callCtx, db, env2, time.Now().UTC())
			case "SNAPSHOT", "LIVE":
				res, err = v2ingest.HandleSnapshot(callCtx, db, env2, v2ingest.Config{}, time.Now().UTC())
			case "METER":
				mres, merr := metering.IngestV2Meter(callCtx, db, env2, b, time.Now().UTC())
				if merr != nil && mres.Ack.Result == "RETRY" {
					dbErrors.Add(1)
					logger.Error("V2 METER transient failure; ACK withheld", "event", "v2_meter_retry", "deviceId", env2.DeviceId, "messageId", env2.MessageId)
					return merr
				}
				if mres.Ack.Result == "STORED" && mres.Stored > 0 && mres.AssetID != "" {
					meterBatches.Add(1)
					select {
					case evaluate <- mres.AssetID:
					default:
					}
				}
				if ackTopic, tErr := contractv2.Topic(env2.TenantId, env2.ProjectId, env2.DeviceId, "event/ack"); tErr == nil {
					if ackEnv, aErr := contractv2.WithPayload(contractv2.Envelope{
						SchemaVersion: 2, MessageId: platform.ID(), TenantId: env2.TenantId, ProjectId: env2.ProjectId, DeviceId: env2.DeviceId,
						RuntimeInstanceId: env2.RuntimeInstanceId, BindingRevision: env2.BindingRevision, ConfigRevision: env2.ConfigRevision,
						BootId: cloudBoot, BootSeq: 1, Sequence: cloudSequence.Add(1), SentAt: time.Now().UTC(), Kind: "DATA_ACK", CorrelationId: env2.MessageId,
					}, mres.Ack); aErr == nil {
						if ackRaw, mErr := json.Marshal(ackEnv); mErr == nil {
							select {
							case v2AckQueue <- v2AckMsg{topic: ackTopic, payload: ackRaw, device: env2.DeviceId, msgID: env2.MessageId}:
							default:
								logger.Warn("V2 DATA_ACK queue full; Edge retains outbox", "event", "v2_ack_queue_full", "deviceId", env2.DeviceId)
							}
						}
					}
				}
				return nil
			case "ALARM", "EVENT", "ALARM_STATE":
				var ares alarm.V2AlarmResult
				var aerr error
				if env2.Kind == "ALARM_STATE" {
					ares, aerr = alarm.ReconcileV2AlarmState(callCtx, db, env2, b, time.Now().UTC())
				} else {
					ares, aerr = alarm.IngestV2AlarmEvent(callCtx, db, env2, b, time.Now().UTC())
				}
				if aerr != nil && ares.Ack.Result == "RETRY" {
					dbErrors.Add(1)
					logger.Error("V2 alarm transient failure; ACK withheld", "event", "v2_alarm_retry", "deviceId", env2.DeviceId, "messageId", env2.MessageId)
					return aerr
				}
				if ackTopic, tErr := contractv2.Topic(env2.TenantId, env2.ProjectId, env2.DeviceId, "event/ack"); tErr == nil {
					if ackEnv, aErr := contractv2.WithPayload(contractv2.Envelope{
						SchemaVersion: 2, MessageId: platform.ID(), TenantId: env2.TenantId, ProjectId: env2.ProjectId, DeviceId: env2.DeviceId,
						RuntimeInstanceId: env2.RuntimeInstanceId, BindingRevision: env2.BindingRevision, ConfigRevision: env2.ConfigRevision,
						BootId: cloudBoot, BootSeq: 1, Sequence: cloudSequence.Add(1), SentAt: time.Now().UTC(), Kind: "DATA_ACK", CorrelationId: env2.MessageId,
					}, ares.Ack); aErr == nil {
						if ackRaw, mErr := json.Marshal(ackEnv); mErr == nil {
							select {
							case v2AckQueue <- v2AckMsg{topic: ackTopic, payload: ackRaw, device: env2.DeviceId, msgID: env2.MessageId}:
							default:
								logger.Warn("V2 DATA_ACK queue full; Edge retains outbox", "event", "v2_ack_queue_full", "deviceId", env2.DeviceId)
							}
						}
					}
				}
				return nil
			default:
				logger.Warn("unsupported V2 kind in current handler", "event", "v2_kind_ignored", "kind", env2.Kind, "deviceId", env2.DeviceId)
				return nil
			}
			if err != nil {
				if res.Code == "UNAUTHORIZED" || res.Code == "NAMESPACE_MISMATCH" || res.Code == "BAD_PAYLOAD" {
					logger.Warn("V2 message refused", "event", "v2_message_refused", "deviceId", env2.DeviceId, "kind", env2.Kind, "code", res.Code)
					return nil
				}
				dbErrors.Add(1)
				logger.Error("V2 persistence failed; protocol ACK withheld", "event", "v2_db_failed", "deviceId", env2.DeviceId, "messageId", env2.MessageId)
				return err
			}
			return nil
		}
		m, err := contract.Decode(topic, b)
		if err != nil || !fleet.Allows(manifest, m) {
			logger.Warn("invalid MQTT envelope", "event", "message_rejected")
			return nil
		}
		for attempt := 0; attempt < 3; attempt++ {
			err = nil
			refused := false
			callCtx, done := context.WithTimeout(ctx, 5*time.Second)
			switch m.Kind {
			case "ALARM", "EVENT", "METER":
				if m.Kind == "METER" {
					// R-F01 F1/F3 fix: refused or unrecognized V1 METER batches MUST NEVER return STORED.
					var r metering.Result
					r, err = metering.Ingest(callCtx, db, m)
					if errors.Is(err, metering.ErrNotBound) || errors.Is(err, metering.ErrModeMismatch) {
						logger.Warn("meter batch refused; STORED ACK withheld", "event", "meter_rejected", "deviceId", m.DeviceId, "messageId", m.MessageId, "reason", err.Error())
						err = nil
						refused = true
					} else if err == nil {
						if r.Stored == 0 && r.Duplicates == 0 && r.Faults == 0 && r.Unknown > 0 {
							logger.Warn("meter batch contained only unrecognized samples; STORED ACK withheld", "event", "meter_unrecognized", "deviceId", m.DeviceId, "messageId", m.MessageId, "unknown", r.Unknown)
							refused = true
						} else {
							meterBatches.Add(1)
							if r.Stored > 0 {
								select {
								case evaluate <- r.AssetID:
								default:
								}
							}
						}
					}
				} else {
					err = alarm.Record(callCtx, db, m)
				}
				if err == nil && !refused {
					ack := contract.WithPayload(contract.Envelope{SchemaVersion: 1, MessageId: platform.ID(), TenantId: m.TenantId, ProjectId: m.ProjectId, DeviceId: m.DeviceId, BootId: cloudBoot, BootSeq: 1, Sequence: cloudSequence.Add(1), SentAt: time.Now().UTC(), Kind: "EVENT_STORED_ACK", CorrelationId: m.MessageId}, contract.EventStoredAckPayload{SourceMessageId: m.MessageId, Result: "STORED"})
					select {
					case ackQueue <- ack:
					default:
						err = errors.New("application ACK queue full")
					}
				}
			case "WATCH_ACK":
				current, ok := store.Get(m.DeviceId)
				if ok && m.BootSeq == current.Presence.BootSeq && m.BootId == current.Presence.BootId {
					a := contract.Payload[contract.WatchAckPayload](m)
					err = leases.Ack(callCtx, m.DeviceId, a, time.Now())
					if err == nil {
						logger.Info("watch application ACK", "event", "watch_ack", "deviceId", m.DeviceId, "commandId", a.CommandId, "generation", a.Generation, "result", a.Result)
					}
				}
			default:
				allowed := true
				if m.Kind == "LIVE" {
					p := contract.Payload[contract.LiveTelemetryPayload](m)
					allowed, err = leases.AcceptLive(callCtx, m.DeviceId, p.LeaseId, p.Generation)
				}
				if err == nil && allowed {
					var accepted bool
					accepted, err = store.Apply(callCtx, m)
					if err == nil && accepted && m.Kind == "BIRTH" {
						err = leases.Reconcile(callCtx, m.DeviceId, time.Now())
					}
					if err == nil && accepted && (m.Kind == "DEATH" || m.Kind == "LWT") {
						err = leases.Offline(callCtx, m.DeviceId)
					}
				}
			}
			done()
			if err == nil {
				return nil
			}
			dbErrors.Add(1)
			logger.Error("message persistence failed; acknowledgment withheld", "event", "db_write_failed", "deviceId", m.DeviceId, "messageId", m.MessageId)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
		return err
	}, func() {
		mqttUp.Store(true)
		select {
		case reconcileAll <- struct{}{}:
		default:
		}
	}, func() { mqttUp.Store(false) })
	if e != nil {
		return nil, e
	}
	rt.broker = broker
	// Dedicated V2 DATA_ACK publisher goroutine decoupled from WATCH ticks.
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ack := <-v2AckQueue:
				if err := broker.PublishRaw(ctx, ack.topic, 1, false, ack.payload); err == nil {
					eventAcks.Add(1)
				} else {
					logger.Warn("V2 DATA_ACK unsent; Edge retains outbox", "event", "v2_ack_unsent", "deviceId", ack.device, "messageId", ack.msgID)
				}
			}
		}
	}()
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case ack := <-ackQueue:
				if err := broker.Publish(ctx, ack, "event/ack"); err == nil {
					eventAcks.Add(1)
				} else {
					logger.Warn("event ACK unsent; Edge retains spool", "event", "event_ack_unsent", "deviceId", ack.DeviceId, "messageId", ack.CorrelationId)
				}
			case <-reconcileAll:
				ids, err := leases.Devices(ctx)
				if err == nil {
					for _, id := range ids {
						if err = leases.Reconcile(ctx, id, time.Now()); err != nil {
							break
						}
					}
				}
				if err != nil {
					dbErrors.Add(1)
					logger.Error("desired-state reconciliation failed", "event", "reconcile_failed")
				}
			case now := <-ticker.C:
				if err := leases.Tick(ctx, now); err != nil {
					dbErrors.Add(1)
					continue
				}
				pending, err := leases.Pending(ctx, now)
				if err != nil {
					dbErrors.Add(1)
					continue
				}
				for _, m := range pending {
					suffix := map[string]string{"WATCH_START": "command/watch/start", "WATCH_RENEW": "command/watch/renew", "WATCH_STOP": "command/watch/stop"}[m.Kind]
					if err = broker.Publish(ctx, m, suffix); err != nil {
						continue
					}
					if err = leases.Published(ctx, m.MessageId, time.Now()); err != nil {
						dbErrors.Add(1)
					}
					logger.Info("watch command published; application ACK pending", "event", "watch_sent", "deviceId", m.DeviceId, "commandId", m.MessageId, "generation", contract.Payload[contract.WatchCommandPayload](m).Generation)
				}
			}
		}
	}()
	return rt, nil
}

// maintenanceLoop evaluates the maintenance schedules of assets with new meter data (coalesced)
// and every asset that has rules once a minute (calendar progress without telemetry).
func maintenanceLoop(ctx context.Context, db *sql.DB, evaluate <-chan string, logger *slog.Logger) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	run := func(asset string) {
		call, done := context.WithTimeout(ctx, 20*time.Second)
		defer done()
		if _, err := metering.EvaluateAll(call, db, asset, time.Now()); err != nil {
			logger.Warn("maintenance evaluation failed", "event", "maintenance_eval_failed", "assetId", asset)
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case asset := <-evaluate:
			pending := map[string]bool{asset: true}
			for drained := false; !drained; {
				select {
				case a := <-evaluate:
					pending[a] = true
				default:
					drained = true
				}
			}
			for a := range pending {
				run(a)
			}
		case <-ticker.C:
			call, done := context.WithTimeout(ctx, 10*time.Second)
			rows, err := db.QueryContext(call, `SELECT DISTINCT asset_id FROM maintenance_rules WHERE approval_status='APPROVED' OR (test_only AND approval_status<>'RETIRED')`)
			assets := []string{}
			if err == nil {
				for rows.Next() {
					var a string
					if rows.Scan(&a) == nil {
						assets = append(assets, a)
					}
				}
				rows.Close()
			}
			done()
			for _, a := range assets {
				run(a)
			}
		}
	}
}
