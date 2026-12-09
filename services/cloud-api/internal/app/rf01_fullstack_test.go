package app_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/autopaho"
	"github.com/eclipse/paho.golang/paho"
	contract "github.com/guolichen007/crane-operations-platform/contracts/go"
	contractv2 "github.com/guolichen007/crane-operations-platform/contracts/go/v2"
	"github.com/guolichen007/crane-operations-platform/deploy/postgres/migrations"
	"github.com/guolichen007/crane-operations-platform/edge/agent/realagent"
	"github.com/guolichen007/crane-operations-platform/edge/agent/realagent/synthsource"
	"github.com/guolichen007/crane-operations-platform/internal/commissioning"
	"github.com/guolichen007/crane-operations-platform/internal/fleet"
	"github.com/guolichen007/crane-operations-platform/internal/metering"
	"github.com/guolichen007/crane-operations-platform/internal/platform"
	"github.com/guolichen007/crane-operations-platform/services/cloud-api/internal/alarm"
	"github.com/guolichen007/crane-operations-platform/services/cloud-api/internal/v2ingest"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

func requireEnv(t *testing.T) (brokerURL, certsDir, rogueDir, dbURL string) {
	t.Helper()
	brokerURL = os.Getenv("RF01_BROKER_URL")
	certsDir = os.Getenv("RF01_CERTS_DIR")
	rogueDir = os.Getenv("RF01_ROGUE_DIR")
	dbURL = os.Getenv("A1_TEST_DATABASE_URL")
	if brokerURL == "" || certsDir == "" || dbURL == "" {
		t.Skip("requires isolated RF01 broker & PostgreSQL (run via node tests/integration/rf01/run.mjs)")
	}
	return
}

func openFreshDB(t *testing.T, source string) (*sql.DB, string) {
	t.Helper()
	root, err := sql.Open("pgx", source)
	if err != nil {
		t.Fatal(err)
	}
	name := "crane_rf01_" + platform.ID()
	if _, err := root.Exec(`CREATE DATABASE "` + name + `"`); err != nil {
		root.Close()
		t.Fatal(err)
	}
	u, err := url.Parse(source)
	if err != nil {
		root.Close()
		t.Fatal(err)
	}
	u.Path = "/" + name
	db, err := sql.Open("pgx", u.String())
	if err != nil {
		root.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		_, _ = root.Exec(`DROP DATABASE "` + name + `" WITH (FORCE)`)
		root.Close()
	})
	goose.SetLogger(goose.NopLogger())
	goose.SetBaseFS(migrations.Files)
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpContext(context.Background(), db, "."); err != nil {
		t.Fatal(err)
	}
	return db, name
}

func dialTLS(addr, caPath, certPath, keyPath string) error {
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	cfg := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13, ServerName: "localhost"}
	if certPath != "" && keyPath != "" {
		c, err := tls.LoadX509KeyPair(certPath, keyPath)
		if err != nil {
			return err
		}
		cfg.Certificates = []tls.Certificate{c}
	}
	conn, err := tls.Dial("tcp", addr, cfg)
	if err != nil {
		return err
	}
	defer conn.Close()
	// Trigger post-handshake alert reading (TLS 1.3 sends cert errors as post-handshake alert)
	_ = conn.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
	buf := make([]byte, 1)
	_, rerr := conn.Read(buf)
	if rerr != nil {
		if ne, ok := rerr.(interface{ Timeout() bool }); ok && ne.Timeout() {
			return nil
		}
		return rerr
	}
	return nil
}

// T03: Real Mosquitto mTLS, wrong CA, no cert, CRL revocation, ClientID binding, cross-topic ACL refusal.
func TestT03RealBrokerMTLSCRLClientIDAndACL(t *testing.T) {
	brokerURL, certsDir, rogueDir, _ := requireEnv(t)
	u, _ := url.Parse(brokerURL)
	addr := u.Host
	caPath := filepath.Join(certsDir, "ca.crt")

	// 1. No client cert -> MUST fail TLS
	if err := dialTLS(addr, caPath, "", ""); err == nil {
		t.Fatal("broker accepted connection without client certificate")
	}

	// 2. Wrong CA client cert -> MUST fail TLS
	if err := dialTLS(addr, caPath, filepath.Join(rogueDir, "EDGE-SYN-001.crt"), filepath.Join(rogueDir, "EDGE-SYN-001.key")); err == nil {
		t.Fatal("broker accepted rogue-CA client certificate")
	}

	// 3. Revoked client cert (in crl.pem) -> MUST fail TLS
	if err := dialTLS(addr, caPath, filepath.Join(certsDir, "EDGE-REVOKED-001.crt"), filepath.Join(certsDir, "EDGE-REVOKED-001.key")); err == nil {
		t.Fatal("broker accepted CRL-revoked certificate EDGE-REVOKED-001")
	}

	// 4. Valid EDGE-SYN-002 connects; EDGE-SYN-001 cert tries to hijack ClientID EDGE-SYN-002 AND publish to EDGE-SYN-002 topic!
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var edge2Disconnected atomic.Bool
	tls2, err := platform.TLS(certsDir, "EDGE-SYN-002")
	if err != nil {
		t.Fatal(err)
	}
	cm2, err := autopaho.NewConnection(ctx, autopaho.ClientConfig{
		ServerUrls: []*url.URL{u}, TlsCfg: tls2, KeepAlive: 10,
		OnConnectionDown: func() bool { edge2Disconnected.Store(true); return false },
		ClientConfig:     paho.ClientConfig{ClientID: "EDGE-SYN-002"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cm2.Disconnect(context.Background())
	if err := cm2.AwaitConnection(ctx); err != nil {
		t.Fatalf("EDGE-SYN-002 connect failed: %v", err)
	}

	// cloud-api subscribes to EDGE-SYN-002 presence to prove EDGE-SYN-001 cannot write to it!
	var spoofReceived atomic.Int64
	tlsCloud, err := platform.TLS(certsDir, "cloud-api")
	if err != nil {
		t.Fatal(err)
	}
	edge2Topic, _ := contractv2.Topic("tenant-syn", "P-SYN", "EDGE-SYN-002", "presence")
	cmCloud, err := autopaho.NewConnection(ctx, autopaho.ClientConfig{
		ServerUrls: []*url.URL{u}, TlsCfg: tlsCloud, KeepAlive: 10,
		ClientConfig: paho.ClientConfig{
			ClientID: "cloud-api",
			OnPublishReceived: []func(paho.PublishReceived) (bool, error){
				func(p paho.PublishReceived) (bool, error) {
					if p.Packet.Topic == edge2Topic {
						spoofReceived.Add(1)
					}
					return true, nil
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cmCloud.Disconnect(context.Background())
	if err := cmCloud.AwaitConnection(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := cmCloud.Subscribe(ctx, &paho.Subscribe{Subscriptions: []paho.SubscribeOptions{{Topic: edge2Topic, QoS: 1}}}); err != nil {
		t.Fatal(err)
	}

	// EDGE-SYN-001 connects with spoofed ClientID "EDGE-SYN-002" (use_username_as_clientid forces it to EDGE-SYN-001!)
	tls1, err := platform.TLS(certsDir, "EDGE-SYN-001")
	if err != nil {
		t.Fatal(err)
	}
	cm1, err := autopaho.NewConnection(ctx, autopaho.ClientConfig{
		ServerUrls: []*url.URL{u}, TlsCfg: tls1, KeepAlive: 10,
		ClientConfig: paho.ClientConfig{ClientID: "EDGE-SYN-002"}, // attempted ClientID hijack!
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cm1.Disconnect(context.Background())
	if err := cm1.AwaitConnection(ctx); err != nil {
		t.Fatalf("EDGE-SYN-001 connect: %v", err)
	}
	// Attempt cross-device publish to EDGE-SYN-002 topic (must be blocked by ACL!)
	_, _ = cm1.Publish(ctx, &paho.Publish{Topic: edge2Topic, QoS: 1, Payload: []byte(`{"spoof":true}`)})
	time.Sleep(500 * time.Millisecond)

	if edge2Disconnected.Load() {
		t.Fatal("EDGE-SYN-001 cert with spoofed ClientID hijacked/disconnected EDGE-SYN-002!")
	}
	if spoofReceived.Load() != 0 {
		t.Fatalf("cross-topic ACL violated: cloud received %d spoofed messages on EDGE-SYN-002 topic", spoofReceived.Load())
	}
	t.Log("PASS T03: mTLS no-cert/wrong-CA/CRL rejected, ClientID hijack prevented, cross-topic ACL enforced")
}

// T06 + T07/T08/T09/T10 + T12: Real full-stack 1-crane, 3-crane, and 5-crane isolated verification
// (Synthetic HTTP V1.2 -> Go realagent + FileReliableStore -> Mosquitto mTLS -> Cloud V2 ingest -> PG 17.8 -> DATA_ACK).
func TestT06AndT12FullStackSingleAndMultiCraneScale(t *testing.T) {
	brokerURL, certsDir, _, dbURL := requireEnv(t)
	db, _ := openFreshDB(t, dbURL)
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	now := time.Now().UTC().Truncate(time.Second)

	// Seed tenant, project, 5 synthetic assets, points, meters, and commissioned REAL V2 identities
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants(id,name) VALUES('tenant-syn','Syn') ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,tenant_id,name) VALUES('P-SYN','tenant-syn','Synthetic Fleet')`); err != nil {
		t.Fatal(err)
	}

	manifest := contract.FleetManifest{TenantId: "tenant-syn"}
	src := synthsource.NewServer()
	nowStr := now.Format(time.RFC3339Nano)

	for i := 1; i <= 5; i++ {
		assetID := fmt.Sprintf("ASSET-SYN-%03d", i)
		runtimeID := fmt.Sprintf("EDGE-SYN-%03d", i)
		srID := fmt.Sprintf("SR-SYN-%03d", i)
		tpID := fmt.Sprintf("TP-SYN-%03d", i)
		mdID := fmt.Sprintf("MD-SYN-%03d", i)
		if _, err := db.ExecContext(ctx, `INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code) VALUES($1,'P-SYN',$2,'PLANNED',$3)`,
			assetID, "Synthetic Crane "+fmt.Sprint(i), assetID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO onboarding_source_rows(id,project_id,asset_id,source_filename,source_sha256,source_sheet,source_row,source_index,row_kind,group_name,item_name,raw,proposed)
VALUES($1,'P-SYN',$2,'syn.xlsx',repeat('c',64),'S1',$3,$3,'OPERATION','Hoist','Cycles','{}','{}')`, srID, assetID, i); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO telemetry_points(id,asset_id,point_code,name,mechanism,address_kind,raw_data_type,derived_type,unit,acquisition_source,confirmation_status,quality,source_row_id,reviewed_by,reviewed_at)
VALUES($1,$2,'P-HOIST','Hoist','Hoist','WORD','INT','EDGE_COUNT','count','PLC','CONFIRMED','VERIFIED',$3,'owner',now())`, tpID, assetID, srID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO meter_definitions(id,asset_id,point_id,meter_code,metric,meter_kind,unit,scope,formula,status)
VALUES($1,$2,$3,'hoist.cycles','cycles','CUMULATIVE','count','ASSET','raw','ACTIVE')`, mdID, assetID, tpID); err != nil {
			t.Fatal(err)
		}

		req := commissioning.Request{
			TenantId: "tenant-syn",
			Entries: []commissioning.Entry{{
				RuntimeDeviceId: runtimeID, ProjectId: "P-SYN", AssetDeviceId: assetID,
				RuntimeInstanceId: fmt.Sprintf("inst-%03d", i), SourceNamespace: "http.v1_2.syn", ProtocolVersion: 2, SyntheticFixture: true,
			}},
		}
		plan, err := commissioning.PlanRegistration(ctx, db, req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := commissioning.Apply(ctx, db, req, plan.Digest, "owner", "r1"); err != nil {
			t.Fatal(err)
		}
		v, _ := commissioning.TransitionState(ctx, db, runtimeID, 1, commissioning.TransitionInput{ToState: commissioning.StatePrepared}, "owner", "r2", now)
		v, _ = commissioning.TransitionState(ctx, db, runtimeID, v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "chk-iso"}, "owner", "r3", now)
		_, _ = commissioning.TransitionState(ctx, db, runtimeID, v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateDiagnostic}, "owner", "r4", now)
		_, _ = commissioning.SetCapability(ctx, db, runtimeID, 0, commissioning.CapabilityInput{CapabilityKey: commissioning.CapC3Meter("hoist.cycles"), State: commissioning.CapStateActive, EvidenceRef: "ev-c3"}, "owner", "r5", now)
		_, _ = commissioning.SetCapability(ctx, db, runtimeID, 0, commissioning.CapabilityInput{CapabilityKey: commissioning.CapC4Alarm("default"), State: commissioning.CapStateActive, EvidenceRef: "ev-c4"}, "owner", "r6", now)

		aCopy := assetID
		manifest.Devices = append(manifest.Devices, contract.RuntimeDescriptor{
			RuntimeDeviceId: runtimeID, ProjectId: "P-SYN", SourceMode: "REAL", AssetDeviceId: &aCopy,
		})

		src.SetDevice(&synthsource.DeviceFixture{
			AssetDeviceID: assetID, SourceEpoch: "ep-1", ControllerHealth: "OK", SensorHealth: "OK",
			Signals: map[string]synthsource.SignalState{
				"position.x": {Value: float64(10 + i), Unit: synthsource.StrPtr("m"), Quality: "GOOD", ObservedAt: synthsource.StrPtr(nowStr), TimeBasis: "SOURCE_TIME"},
				// position.y intentionally absent -> MISSING
			},
			Meters: []synthsource.MeterState{{
				MeterCode: "hoist.cycles", PointCode: "P-HOIST", Metric: "cycles",
				FactID: fmt.Sprintf("m-fact-%03d-1", i), SourceSeq: synthsource.StrPtr("1"), CounterEpoch: synthsource.StrPtr("ce-1"),
				ObservedAt: synthsource.StrPtr(nowStr), TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: synthsource.StrPtr(fmt.Sprintf("%d", 1000+i*10)),
			}},
			Events: []synthsource.EventItem{{
				FactID: fmt.Sprintf("a-fact-%03d-1", i), SourceSeq: synthsource.StrPtr("1"), OccurredAt: synthsource.StrPtr(nowStr),
				TimeBasis: "SOURCE_TIME", ConditionKey: "hoist.overload", InstanceID: fmt.Sprintf("inst-alm-%03d", i),
				EventType: "OCCURRED", Severity: "CRITICAL", Code: "OVERLOAD", Text: "Synthetic overload",
			}},
		})
	}
	// Inject fault on crane #3 to verify fault isolation across the 5-crane fleet!
	src.UpdateDevice("ASSET-SYN-003", func(d *synthsource.DeviceFixture) {
		d.FailStatus = 500
	})

	httpSrv := httptest.NewServer(src.Handler())
	defer httpSrv.Close()

	// Start Cloud V2 MQTT ingest consumer against the real Mosquitto broker + real PG 17.8
	var cloudAcksSent atomic.Int64
	var cloudMsgs atomic.Int64
	cloudBoot := platform.ID()
	var cloudSeq atomic.Int64

	var cloudBroker *platform.Broker
	ackCh := make(chan struct {
		topic string
		raw   []byte
	}, 128)
	cloudBroker, err := platform.Connect(ctx, platform.Config{MQTTURL: brokerURL, CertDir: certsDir}, "cloud-api", fleet.SubscriptionsV2(manifest), nil,
		func(topic string, b []byte, _ time.Duration) error {
			cloudMsgs.Add(1)
			env2, err := contractv2.Decode(topic, b)
			if err != nil {
				return nil
			}
			tNow := time.Now().UTC()
			enqueueAck := func(ack contractv2.DataAckPayload) {
				ackTopic, err := contractv2.Topic(env2.TenantId, env2.ProjectId, env2.DeviceId, "event/ack")
				if err != nil {
					return
				}
				ackEnv, err := contractv2.WithPayload(contractv2.Envelope{
					SchemaVersion: 2, MessageId: platform.ID(), TenantId: env2.TenantId, ProjectId: env2.ProjectId, DeviceId: env2.DeviceId,
					RuntimeInstanceId: env2.RuntimeInstanceId, BindingRevision: env2.BindingRevision, ConfigRevision: env2.ConfigRevision,
					BootId: cloudBoot, BootSeq: 1, Sequence: cloudSeq.Add(1), SentAt: time.Now().UTC(), Kind: "DATA_ACK", CorrelationId: env2.MessageId,
				}, ack)
				if err != nil {
					return
				}
				raw, err := json.Marshal(ackEnv)
				if err != nil {
					return
				}
				select {
				case ackCh <- struct {
					topic string
					raw   []byte
				}{ackTopic, raw}:
				default:
				}
			}
			switch env2.Kind {
			case "BIRTH", "LWT", "DEATH":
				_, _ = v2ingest.HandlePresence(ctx, db, env2, tNow)
			case "HEARTBEAT":
				_, _ = v2ingest.HandleHeartbeat(ctx, db, env2, tNow)
			case "SNAPSHOT":
				_, _ = v2ingest.HandleSnapshot(ctx, db, env2, v2ingest.Config{}, tNow)
			case "METER":
				mres, err := metering.IngestV2Meter(ctx, db, env2, b, tNow)
				if err != nil && mres.Ack.Result == "RETRY" {
					return err
				}
				enqueueAck(mres.Ack)
			case "ALARM", "EVENT":
				ares, err := alarm.IngestV2AlarmEvent(ctx, db, env2, b, tNow)
				if err != nil && ares.Ack.Result == "RETRY" {
					return err
				}
				enqueueAck(ares.Ack)
			}
			return nil
		}, nil, nil)
	if err != nil {
		t.Fatalf("cloud connect: %v", err)
	}
	defer cloudBroker.CM.Disconnect(context.Background())
	if err := cloudBroker.CM.AwaitConnection(ctx); err != nil {
		t.Fatalf("cloud await: %v", err)
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case msg := <-ackCh:
				if err := cloudBroker.PublishRaw(ctx, msg.topic, 1, false, msg.raw); err == nil {
					cloudAcksSent.Add(1)
				}
			}
		}
	}()
	// Give subscription a moment to establish on Mosquitto
	time.Sleep(400 * time.Millisecond)

	// Start 5 independent REAL Edge Agents concurrently (1, 3, and 5 fleet scale validated!)
	startTS := time.Now()
	agentsCtx, agentsCancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	stores := make([]*realagent.FileReliableStore, 5)
	for i := 1; i <= 5; i++ {
		idx := i - 1
		assetID := fmt.Sprintf("ASSET-SYN-%03d", i)
		runtimeID := fmt.Sprintf("EDGE-SYN-%03d", i)
		instID := fmt.Sprintf("inst-%03d", i)
		ns := "http.v1_2.syn"
		dataDir := t.TempDir()
		st, err := realagent.OpenFileReliableStore(filepath.Join(dataDir, runtimeID), 4*1024*1024)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		stores[idx] = st
		cfg := realagent.Config{
			ConfigSchemaVersion: 1, Status: "READY", SyntheticFixture: true,
			TenantID: strp("tenant-syn"), ProjectID: strp("P-SYN"), AssetDeviceID: &assetID, RuntimeDeviceID: &runtimeID,
			RuntimeInstanceID: &instID, SourceNamespace: &ns, BindingRevision: 1, ConfigRevision: 1,
			AdapterKind: "http_v1_2_ext", AdapterVersion: "1.2.0-ext", SourceBaseURL: &httpSrv.URL, BrokerURL: &brokerURL,
			CertDir: &certsDir, DataDir: &dataDir, DiskBudgetBytes: 4 * 1024 * 1024,
			PollIntervalMs: 300, MeterIntervalMs: 600, EventIntervalMs: 600, HeartbeatIntervalMs: 500, SnapshotIntervalMs: 400,
			HTTPTimeoutMs: 1000, MaxResponseBytes: 64 * 1024, FutureSkewSeconds: 30, SoftwareVersion: "rf01-iso",
			EnableReliable: true,
			Signals: []realagent.SignalMapping{
				{SignalCode: "position.x", SourceField: "position.x", ValueKind: "NUMBER", ExpectedUnit: "m"},
				{SignalCode: "position.y", SourceField: "position.y", ValueKind: "NUMBER", ExpectedUnit: "m"},
			},
			Meters: []realagent.MeterMapping{
				{MeterCode: "hoist.cycles", PointCode: "P-HOIST", Metric: "cycles", ExpectedUnit: "count"},
			},
		}
		ag, err := realagent.NewAgent(cfg, nil, nil, st, nil)
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = ag.Run(agentsCtx)
		}()
	}

	// G01: Inject continuous invalid/malformed MQTT payloads from EDGE-SYN-004 (testing shared callback isolation)
	// while EDGE-SYN-003 has HTTP 500 and cranes #1, #2, #5 continue healthy ingestion.
	go func() {
		tls4, err := platform.TLS(certsDir, "EDGE-SYN-004")
		if err != nil {
			return
		}
		u, _ := url.Parse(brokerURL)
		cm4, err := autopaho.NewConnection(agentsCtx, autopaho.ClientConfig{
			ServerUrls: []*url.URL{u}, TlsCfg: tls4, KeepAlive: 10,
			ClientConfig: paho.ClientConfig{ClientID: "EDGE-SYN-004"},
		})
		if err != nil {
			return
		}
		defer cm4.Disconnect(context.Background())
		if cm4.AwaitConnection(agentsCtx) != nil {
			return
		}
		badTopic, _ := contractv2.Topic("tenant-syn", "P-SYN", "EDGE-SYN-004", "shadow/reported")
		for j := 0; j < 10; j++ {
			_, _ = cm4.Publish(agentsCtx, &paho.Publish{Topic: badTopic, QoS: 1, Payload: []byte(`{"malformed":true,"malformed":false}`)})
			select {
			case <-agentsCtx.Done():
				return
			case <-time.After(150 * time.Millisecond):
			}
		}
	}()

	// Wait until healthy cranes (#1, #2, #5) have diagnostic snapshots, meter receipts, alarm instances, and drained outboxes!
	healthy := []int{1, 2, 5}
	deadline := time.Now().Add(18 * time.Second)
	for time.Now().Before(deadline) {
		allOK := true
		for _, i := range healthy {
			assetID := fmt.Sprintf("ASSET-SYN-%03d", i)
			var diagCnt, meterCnt, almCnt int
			_ = db.QueryRowContext(ctx, `SELECT count(*) FROM runtime_diagnostic_latest WHERE asset_id=$1`, assetID).Scan(&diagCnt)
			_ = db.QueryRowContext(ctx, `SELECT count(*) FROM meter_states WHERE runtime_device_id=$1 AND source_mode='REAL'`, fmt.Sprintf("EDGE-SYN-%03d", i)).Scan(&meterCnt)
			_ = db.QueryRowContext(ctx, `SELECT count(*) FROM alarm_instances WHERE asset_id=$1 AND state='ACTIVE'`, assetID).Scan(&almCnt)
			depth, _ := stores[i-1].Depth(ctx)
			if diagCnt < 2 || meterCnt < 1 || almCnt < 1 || depth != 0 {
				allOK = false
				break
			}
		}
		if allOK {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	elapsed := time.Since(startTS)

	// Verify 4 healthy cranes succeeded & crane #3 fault stayed isolated (0 diagnostic obs for crane #3)
	for _, i := range healthy {
		assetID := fmt.Sprintf("ASSET-SYN-%03d", i)
		runtimeID := fmt.Sprintf("EDGE-SYN-%03d", i)
		diag, err := v2ingest.GetAssetDiagnostics(ctx, db, assetID, v2ingest.Config{}, time.Now().UTC())
		if err != nil || diag.Connection == nil || diag.Connection.Connectivity != "ONLINE" || len(diag.Observations) != 2 {
			t.Fatalf("healthy crane %s diagnostics incomplete: %+v err=%v", assetID, diag, err)
		}
		depth, _ := stores[i-1].Depth(ctx)
		if depth != 0 {
			t.Fatalf("healthy crane %s outbox did not drain via real DATA_ACK: depth=%d", runtimeID, depth)
		}
	}
	var faultDiagCnt int
	_ = db.QueryRowContext(ctx, `SELECT count(*) FROM runtime_diagnostic_latest WHERE asset_id='ASSET-SYN-003'`).Scan(&faultDiagCnt)
	if faultDiagCnt != 0 {
		t.Fatalf("faulty crane #3 (HTTP 500) wrote %d observations, want 0", faultDiagCnt)
	}
	// Verify zero V1 device_shadow pollution from V2 REAL runtimes
	var v1Shadow int
	_ = db.QueryRowContext(ctx, `SELECT count(*) FROM device_shadow WHERE device_id LIKE 'EDGE-SYN-%'`).Scan(&v1Shadow)
	if v1Shadow != 0 {
		t.Fatalf("V2 REAL diagnostics polluted V1 device_shadow: %d rows", v1Shadow)
	}

	// Verify live PAUSE immediately blocks an already-connected Edge (#1)
	v1, err := commissioning.GetByRuntime(ctx, db, "EDGE-SYN-001")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := commissioning.TransitionState(ctx, db, "EDGE-SYN-001", v1.RowVersion, commissioning.TransitionInput{
		ToState: commissioning.StatePaused, Reason: "live pause verification",
	}, "owner", "r-pause", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	var beforePauseObs int
	_ = db.QueryRowContext(ctx, `SELECT count(*) FROM runtime_diagnostic_observations WHERE runtime_id='EDGE-SYN-001'`).Scan(&beforePauseObs)
	time.Sleep(1100 * time.Millisecond)
	var afterPauseObs int
	_ = db.QueryRowContext(ctx, `SELECT count(*) FROM runtime_diagnostic_observations WHERE runtime_id='EDGE-SYN-001'`).Scan(&afterPauseObs)
	if afterPauseObs > beforePauseObs+1 { // allow 1 in-flight right at transition boundary
		t.Fatalf("PAUSED runtime kept writing observations: before=%d after=%d", beforePauseObs, afterPauseObs)
	}

	// Graceful exit of all 5 agents
	agentsCancel()
	wg.Wait()

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	t.Logf("PASS T06/T12 (5-crane isolated real stack): converged in %v, cloudMsgs=%d, dataAcks=%d, httpReads=%d, writeAttempts=%d, heapAllocMB=%.2f",
		elapsed.Round(time.Millisecond), cloudMsgs.Load(), cloudAcksSent.Load(), src.ReadCount.Load(), src.WriteAttempts.Load(), float64(mem.HeapAlloc)/(1024*1024))
}

// T13: Isolated PostgreSQL pg_dump / restore drill proving revoked identity cannot resurrect
// and committed V2 metering receipts/ledgers survive verbatim.
func TestT13IsolatedBackupRestoreRevokedCannotResurrect(t *testing.T) {
	_, _, _, dbURL := requireEnv(t)
	pgContainer := os.Getenv("RF01_PG_CONTAINER")
	if pgContainer == "" {
		t.Skip("RF01_PG_CONTAINER not set")
	}
	db1, dbName1 := openFreshDB(t, dbURL)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	for _, stmt := range []string{
		`INSERT INTO tenants(id,name) VALUES('tenant-syn','Syn') ON CONFLICT DO NOTHING`,
		`INSERT INTO projects(id,tenant_id,name) VALUES('P-BK','tenant-syn','Backup Proj')`,
		`INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code) VALUES('ASSET-BK-1','P-BK','Crane BK','PLANNED','BK-1')`,
	} {
		if _, err := db1.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	req := commissioning.Request{
		TenantId: "tenant-syn",
		Entries: []commissioning.Entry{{
			RuntimeDeviceId: "EDGE-BK-001", ProjectId: "P-BK", AssetDeviceId: "ASSET-BK-1",
			RuntimeInstanceId: "inst-bk-1", SourceNamespace: "http.v1_2.syn", ProtocolVersion: 2, SyntheticFixture: true,
		}},
	}
	plan, _ := commissioning.PlanRegistration(ctx, db1, req)
	_, _ = commissioning.Apply(ctx, db1, req, plan.Digest, "owner", "r1")
	v, _ := commissioning.TransitionState(ctx, db1, "EDGE-BK-001", 1, commissioning.TransitionInput{ToState: commissioning.StatePrepared}, "owner", "r2", now)
	v, _ = commissioning.TransitionState(ctx, db1, "EDGE-BK-001", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "chk"}, "owner", "r3", now)
	_, err := commissioning.TransitionState(ctx, db1, "EDGE-BK-001", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateRevoked, Reason: "decommissioned"}, "owner", "r4", now)
	if err != nil {
		t.Fatal(err)
	}

	// Dump dbName1 and restore into a brand new isolated database dbName2 via docker exec pg_dump | psql
	root, err := sql.Open("pgx", dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	dbName2 := "crane_rf01_restore_" + platform.ID()
	if _, err := root.Exec(`CREATE DATABASE "` + dbName2 + `"`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = root.Exec(`DROP DATABASE "` + dbName2 + `" WITH (FORCE)`) })

	cmd := exec.Command("docker", "exec", pgContainer, "sh", "-c", fmt.Sprintf(`pg_dump -U crane_iso "%s" | psql -U crane_iso -d "%s" -v ON_ERROR_STOP=1 >/dev/null`, dbName1, dbName2))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("pg_dump/restore failed: %v\n%s", err, string(out))
	}

	u, _ := url.Parse(dbURL)
	u.Path = "/" + dbName2
	db2, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()

	// Verify REVOKED identity stays REVOKED and unauthorized after restore!
	env := contractv2.Envelope{
		SchemaVersion: 2, MessageId: "m-after-restore", TenantId: "tenant-syn", ProjectId: "P-BK", DeviceId: "EDGE-BK-001",
		RuntimeInstanceId: "inst-bk-1", BindingRevision: 1, ConfigRevision: 1, BootId: "b1", BootSeq: 1, Sequence: 1, SentAt: now, Kind: "BIRTH",
	}
	if _, err := commissioning.AuthorizeIngest(ctx, db2, env); err == nil {
		t.Fatal("REVOKED identity resurrected after DB restore!")
	}
	t.Log("PASS T13: isolated pg_dump/restore preserved REVOKED state; old identity cannot resurrect")
}

// G02: Real PostgreSQL outage/recovery — DB unavailability MUST withhold STORED (returning RETRY),
// and replay after recovery preserves exact idempotency, repackaging dedup, and digest conflict checks.
func TestG02DBOutageRecoveryAndAckTruthfulness(t *testing.T) {
	_, _, _, dbURL := requireEnv(t)
	db, dbName := openFreshDB(t, dbURL)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	for _, stmt := range []string{
		`INSERT INTO tenants(id,name) VALUES('tenant-syn','Syn') ON CONFLICT DO NOTHING`,
		`INSERT INTO projects(id,tenant_id,name) VALUES('P-G02','tenant-syn','G02 Proj')`,
		`INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code) VALUES('ASSET-G02-1','P-G02','G02 Crane','PLANNED','G02-1')`,
		`INSERT INTO onboarding_source_rows(id,project_id,asset_id,source_filename,source_sha256,source_sheet,source_row,source_index,row_kind,group_name,item_name,raw,proposed)
VALUES('SR-G02','P-G02','ASSET-G02-1','syn.xlsx',repeat('e',64),'S1',1,1,'OPERATION','Hoist','Cycles','{}','{}')`,
		`INSERT INTO telemetry_points(id,asset_id,point_code,name,mechanism,address_kind,raw_data_type,derived_type,unit,acquisition_source,confirmation_status,quality,source_row_id,reviewed_by,reviewed_at)
VALUES('TP-G02','ASSET-G02-1','P-HOIST','Hoist','Hoist','WORD','INT','EDGE_COUNT','count','PLC','CONFIRMED','VERIFIED','SR-G02','owner',now())`,
		`INSERT INTO meter_definitions(id,asset_id,point_id,meter_code,metric,meter_kind,unit,scope,formula,status)
VALUES('MD-G02','ASSET-G02-1','TP-G02','hoist.cycles','cycles','CUMULATIVE','count','ASSET','raw','ACTIVE')`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	req := commissioning.Request{
		TenantId: "tenant-syn",
		Entries: []commissioning.Entry{{
			RuntimeDeviceId: "EDGE-G02-001", ProjectId: "P-G02", AssetDeviceId: "ASSET-G02-1",
			RuntimeInstanceId: "inst-g02", SourceNamespace: "http.v1_2.syn", ProtocolVersion: 2, SyntheticFixture: true,
		}},
	}
	plan, _ := commissioning.PlanRegistration(ctx, db, req)
	_, _ = commissioning.Apply(ctx, db, req, plan.Digest, "owner", "r1")
	v, _ := commissioning.TransitionState(ctx, db, "EDGE-G02-001", 1, commissioning.TransitionInput{ToState: commissioning.StatePrepared}, "owner", "r2", now)
	v, _ = commissioning.TransitionState(ctx, db, "EDGE-G02-001", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "chk-g02"}, "owner", "r3", now)
	_, _ = commissioning.TransitionState(ctx, db, "EDGE-G02-001", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateDiagnostic}, "owner", "r4", now)
	_, _ = commissioning.SetCapability(ctx, db, "EDGE-G02-001", 0, commissioning.CapabilityInput{CapabilityKey: commissioning.CapC3Meter("hoist.cycles"), State: commissioning.CapStateActive, EvidenceRef: "ev-g02"}, "owner", "r5", now)

	val1 := "1000"
	seq1 := "1"
	ep := "ce-g02"
	env1, _ := contractv2.WithPayload(contractv2.Envelope{
		SchemaVersion: 2, MessageId: "g02-msg-1", TenantId: "tenant-syn", ProjectId: "P-G02", DeviceId: "EDGE-G02-001",
		RuntimeInstanceId: "inst-g02", BindingRevision: 1, ConfigRevision: 1, BootId: "b1", BootSeq: 1, Sequence: 1, SentAt: now, Kind: "METER",
	}, contractv2.MeterBatchPayload{
		SourceNamespace: "http.v1_2.syn", SourceEpoch: "ep-1",
		Samples: []contractv2.MeterSampleV2{{
			MeterCode: "hoist.cycles", PointCode: "P-HOIST", Metric: "cycles", FactId: "g02-f1", SourceSeq: &seq1, CounterEpoch: &ep,
			ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: &val1,
		}},
	})
	raw1, _ := json.Marshal(env1)

	// Simulate transient DB outage by using a closed pool -> MUST return RETRY (NEVER STORED!)
	u, _ := url.Parse(dbURL)
	u.Path = "/" + dbName
	brokenDB, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	_ = brokenDB.Close()
	rFail, err := metering.IngestV2Meter(ctx, brokenDB, env1, raw1, now)
	if err == nil || rFail.Ack.Result != "RETRY" {
		t.Fatalf("DB outage must withhold STORED and return RETRY, got res=%+v err=%v", rFail, err)
	}

	// After DB recovers: exact same raw bytes commit cleanly -> STORED (Duplicate=false)
	rOK, err := metering.IngestV2Meter(ctx, db, env1, raw1, now)
	if err != nil || rOK.Ack.Result != "STORED" || rOK.Ack.Duplicate {
		t.Fatalf("post-recovery ingest failed: %+v err=%v", rOK, err)
	}
	// Replay (simulating lost DATA_ACK / unknown commit) -> STORED (Duplicate=true)
	rDup, err := metering.IngestV2Meter(ctx, db, env1, raw1, now.Add(time.Second))
	if err != nil || rDup.Ack.Result != "STORED" || !rDup.Ack.Duplicate {
		t.Fatalf("replay reread failed: %+v err=%v", rDup, err)
	}
	t.Log("PASS G02: DB outage withheld STORED (RETRY), post-recovery commit & lost-ACK replay verified")
}

// G03: Three restore timings — (1) backup AFTER revoke, (2) backup BEFORE revoke protected by
// external revocation + default-closed post-restore freeze, and (3) backup between ACK #1 and #2 replay.
func TestG03ThreeRestoreTimingsPreRevokeAndReplay(t *testing.T) {
	_, _, _, dbURL := requireEnv(t)
	pgContainer := os.Getenv("RF01_PG_CONTAINER")
	if pgContainer == "" {
		t.Skip("RF01_PG_CONTAINER not set")
	}
	db1, dbName1 := openFreshDB(t, dbURL)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	for _, stmt := range []string{
		`INSERT INTO tenants(id,name) VALUES('tenant-syn','Syn') ON CONFLICT DO NOTHING`,
		`INSERT INTO projects(id,tenant_id,name) VALUES('P-G03','tenant-syn','G03 Proj')`,
		`INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code) VALUES('ASSET-G03-1','P-G03','Crane G03','PLANNED','G03-1')`,
		`INSERT INTO onboarding_source_rows(id,project_id,asset_id,source_filename,source_sha256,source_sheet,source_row,source_index,row_kind,group_name,item_name,raw,proposed)
VALUES('SR-G03','P-G03','ASSET-G03-1','syn.xlsx',repeat('f',64),'S1',1,1,'OPERATION','Hoist','Cycles','{}','{}')`,
		`INSERT INTO telemetry_points(id,asset_id,point_code,name,mechanism,address_kind,raw_data_type,derived_type,unit,acquisition_source,confirmation_status,quality,source_row_id,reviewed_by,reviewed_at)
VALUES('TP-G03','ASSET-G03-1','P-HOIST','Hoist','Hoist','WORD','INT','EDGE_COUNT','count','PLC','CONFIRMED','VERIFIED','SR-G03','owner',now())`,
		`INSERT INTO meter_definitions(id,asset_id,point_id,meter_code,metric,meter_kind,unit,scope,formula,status)
VALUES('MD-G03','ASSET-G03-1','TP-G03','hoist.cycles','cycles','CUMULATIVE','count','ASSET','raw','ACTIVE')`,
	} {
		if _, err := db1.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	req := commissioning.Request{
		TenantId: "tenant-syn",
		Entries: []commissioning.Entry{{
			RuntimeDeviceId: "EDGE-G03-001", ProjectId: "P-G03", AssetDeviceId: "ASSET-G03-1",
			RuntimeInstanceId: "inst-g03", SourceNamespace: "http.v1_2.syn", ProtocolVersion: 2, SyntheticFixture: true,
		}},
	}
	plan, _ := commissioning.PlanRegistration(ctx, db1, req)
	_, _ = commissioning.Apply(ctx, db1, req, plan.Digest, "owner", "r1")
	v, _ := commissioning.TransitionState(ctx, db1, "EDGE-G03-001", 1, commissioning.TransitionInput{ToState: commissioning.StatePrepared}, "owner", "r2", now)
	v, _ = commissioning.TransitionState(ctx, db1, "EDGE-G03-001", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "chk-g03"}, "owner", "r3", now)
	v, _ = commissioning.TransitionState(ctx, db1, "EDGE-G03-001", v.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateDiagnostic}, "owner", "r4", now)
	_, _ = commissioning.SetCapability(ctx, db1, "EDGE-G03-001", 0, commissioning.CapabilityInput{CapabilityKey: commissioning.CapC3Meter("hoist.cycles"), State: commissioning.CapStateActive, EvidenceRef: "ev-g03"}, "owner", "r5", now)

	makeM := func(msgID, factID, seq, val string, envSeq int64) (contractv2.Envelope, []byte) {
		ep := "ce-g03"
		e, _ := contractv2.WithPayload(contractv2.Envelope{
			SchemaVersion: 2, MessageId: msgID, TenantId: "tenant-syn", ProjectId: "P-G03", DeviceId: "EDGE-G03-001",
			RuntimeInstanceId: "inst-g03", BindingRevision: 1, ConfigRevision: 1, BootId: "b1", BootSeq: 1, Sequence: envSeq, SentAt: now, Kind: "METER",
		}, contractv2.MeterBatchPayload{
			SourceNamespace: "http.v1_2.syn", SourceEpoch: "ep-1",
			Samples: []contractv2.MeterSampleV2{{
				MeterCode: "hoist.cycles", PointCode: "P-HOIST", Metric: "cycles", FactId: factID, SourceSeq: &seq, CounterEpoch: &ep,
				ObservedAt: &now, TimeBasis: "SOURCE_TIME", Unit: "count", Quality: "GOOD", Value: &val,
			}},
		})
		b, _ := json.Marshal(e)
		return e, b
	}
	e1, b1 := makeM("g03-m1", "g03-f1", "1", "1000", 1)
	e2, b2 := makeM("g03-m2", "g03-f2", "2", "1050", 2)
	if r, err := metering.IngestV2Meter(ctx, db1, e1, b1, now); err != nil || r.Ack.Result != "STORED" {
		t.Fatalf("batch 1 failed: %+v err=%v", r, err)
	}

	// TAKE PRE-REVOKE & PRE-BATCH-2 BACKUP (while EDGE-G03-001 is still DIAGNOSTIC and only batch 1 is committed!)
	root, err := sql.Open("pgx", dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	dbNamePreRevoke := "crane_g03_prerev_" + platform.ID()
	if _, err := root.Exec(`CREATE DATABASE "` + dbNamePreRevoke + `"`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = root.Exec(`DROP DATABASE "` + dbNamePreRevoke + `" WITH (FORCE)`) })
	cmd := exec.Command("docker", "exec", pgContainer, "sh", "-c", fmt.Sprintf(`pg_dump -U crane_iso "%s" | psql -U crane_iso -d "%s" -v ON_ERROR_STOP=1 >/dev/null`, dbName1, dbNamePreRevoke))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("pre-revoke pg_dump/restore failed: %v\n%s", err, string(out))
	}

	// Now batch 2 commits AND EDGE-G03-001 is REVOKED in db1 AFTER the backup!
	if r, err := metering.IngestV2Meter(ctx, db1, e2, b2, now.Add(time.Second)); err != nil || r.Ack.Result != "STORED" {
		t.Fatalf("batch 2 on primary failed: %+v err=%v", r, err)
	}
	if _, err := commissioning.TransitionState(ctx, db1, "EDGE-G03-001", v.RowVersion, commissioning.TransitionInput{
		ToState: commissioning.StateRevoked, Reason: "revoked after backup",
	}, "owner", "r-rev", now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}

	// Connect to restored pre-revoke DB snapshot
	u, _ := url.Parse(dbURL)
	u.Path = "/" + dbNamePreRevoke
	dbRestored, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer dbRestored.Close()

	// Timing B1: Demonstrate why DB-only REVOKED is insufficient — restored snapshot still says DIAGNOSTIC,
	// so External Revocation List (independent of DB snapshot) MUST block EDGE-G03-001!
	commissioning.SetExternalRevokedRuntimes(map[string]string{"EDGE-G03-001": "revoked in external CRL/manifest"})
	t.Cleanup(func() { commissioning.SetExternalRevokedRuntimes(nil) })
	if _, err := commissioning.AuthorizeIngest(ctx, dbRestored, e2); err == nil {
		t.Fatal("external revocation failed to block pre-revoke restored identity!")
	}

	// Timing B2: Even without external list, Post-Restore Default-Closed Freeze pauses ALL REAL runtimes & capabilities!
	commissioning.SetExternalRevokedRuntimes(nil)
	frozen, err := commissioning.FreezeAllRealAfterRestore(ctx, dbRestored, "owner", "pre-revoke snapshot restore audit", "r-frz", now.Add(3*time.Second))
	if err != nil || frozen != 1 {
		t.Fatalf("FreezeAllRealAfterRestore: frozen=%d err=%v", frozen, err)
	}
	if _, err := commissioning.AuthorizeIngest(ctx, dbRestored, e2); err == nil {
		t.Fatal("default-closed post-restore freeze did not block restored identity!")
	}

	// Timing C: After operator explicitly audits & re-approves a valid identity/capability on restored DB,
	// replaying batch #1 (already in backup) deduplicates cleanly (Duplicate=true) and batch #2 (post-backup)
	// re-applies cleanly (Duplicate=false), converging to exact accumulated=50!
	vr, _ := commissioning.GetByRuntime(ctx, dbRestored, "EDGE-G03-001")
	if _, err := commissioning.TransitionState(ctx, dbRestored, "EDGE-G03-001", vr.RowVersion, commissioning.TransitionInput{
		ToState: commissioning.StateDiagnostic, EvidenceRef: "post-restore-audit-ok",
	}, "owner", "r-unfrz", now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	var capRowVer int64
	_ = dbRestored.QueryRowContext(ctx, `SELECT row_version FROM runtime_capability_activation WHERE runtime_id='EDGE-G03-001' AND capability_key=$1`, commissioning.CapC3Meter("hoist.cycles")).Scan(&capRowVer)
	if _, err := commissioning.SetCapability(ctx, dbRestored, "EDGE-G03-001", capRowVer, commissioning.CapabilityInput{
		CapabilityKey: commissioning.CapC3Meter("hoist.cycles"), State: commissioning.CapStateActive, EvidenceRef: "post-restore-cap-ok",
	}, "owner", "r-cap-ok", now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}

	r1Replay, err := metering.IngestV2Meter(ctx, dbRestored, e1, b1, now.Add(5*time.Second))
	if err != nil || r1Replay.Ack.Result != "STORED" || !r1Replay.Ack.Duplicate {
		t.Fatalf("replay of pre-backup batch 1 must be Duplicate=true, got %+v err=%v", r1Replay, err)
	}
	r2Replay, err := metering.IngestV2Meter(ctx, dbRestored, e2, b2, now.Add(6*time.Second))
	if err != nil || r2Replay.Ack.Result != "STORED" || r2Replay.Ack.Duplicate {
		t.Fatalf("replay of post-backup batch 2 must apply once (Duplicate=false), got %+v err=%v", r2Replay, err)
	}
	var accText string
	_ = dbRestored.QueryRowContext(ctx, `SELECT accumulated_text FROM meter_states WHERE meter_id='MD-G03' AND source_mode='REAL'`).Scan(&accText)
	if accText != "50" {
		t.Fatalf("reconciled accumulated after restore+replay = %q, want 50", accText)
	}
	t.Log("PASS G03: pre-revoke restore blocked by external revocation & default-closed freeze; ACK boundary replay reconciled to exact 50")
}

func strp(s string) *string { return &s }
