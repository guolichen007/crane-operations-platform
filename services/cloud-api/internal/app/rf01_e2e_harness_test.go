//go:build rf01e2e

package app

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	contract "github.com/guolichen007/crane-operations-platform/contracts/go"
	"github.com/guolichen007/crane-operations-platform/deploy/postgres/migrations"
	"github.com/guolichen007/crane-operations-platform/edge/agent/realagent"
	"github.com/guolichen007/crane-operations-platform/edge/agent/realagent/synthsource"
	"github.com/guolichen007/crane-operations-platform/internal/auditlog"
	"github.com/guolichen007/crane-operations-platform/internal/commissioning"
	"github.com/guolichen007/crane-operations-platform/internal/equipmenttypes"
	"github.com/guolichen007/crane-operations-platform/internal/identity"
	"github.com/guolichen007/crane-operations-platform/internal/metering"
	"github.com/guolichen007/crane-operations-platform/internal/operations"
	"github.com/guolichen007/crane-operations-platform/internal/platform"
	"github.com/guolichen007/crane-operations-platform/internal/webauth"
	"github.com/guolichen007/crane-operations-platform/services/cloud-api/internal/alarm"
	"github.com/guolichen007/crane-operations-platform/services/cloud-api/internal/device"
	"github.com/guolichen007/crane-operations-platform/services/cloud-api/internal/session"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

const (
	e2eOIDCClient = "rf01-e2e-bff"
)

type e2eAuthCode struct {
	Subject   string
	Nonce     string
	Challenge string
	Redirect  string
}

type e2eOIDCServer struct {
	server       *httptest.Server
	key          *rsa.PrivateKey
	mu           sync.Mutex
	codes        map[string]e2eAuthCode
	users        map[string]string // username -> subject
	clientSecret string
	password     string
}

func newE2EOIDCServer(t *testing.T, users map[string]string, clientSecret, password string) *e2eOIDCServer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s := &e2eOIDCServer{
		key:          key,
		codes:        map[string]e2eAuthCode{},
		users:        users,
		clientSecret: clientSecret,
		password:     password,
	}
	s.server = httptest.NewTLSServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.server.Close)
	return s
}

func (s *e2eOIDCServer) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                s.server.URL,
			"authorization_endpoint":                s.server.URL + "/authorize",
			"token_endpoint":                        s.server.URL + "/token",
			"jwks_uri":                              s.server.URL + "/keys",
			"end_session_endpoint":                  s.server.URL + "/logout",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	case "/keys":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{
			Keys: []jose.JSONWebKey{{Key: &s.key.PublicKey, KeyID: "e2e-oidc", Algorithm: "RS256", Use: "sig"}},
		})
	case "/authorize":
		if r.Method == http.MethodGet {
			q := r.URL.Query()
			if q.Get("client_id") != e2eOIDCClient || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
				http.Error(w, "invalid authorization request", 400)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(w, `<!doctype html><html><body><h1>RF01 Isolated OIDC Login</h1>
<form method="POST" action="/authorize">
  <input type="hidden" name="redirect_uri" value="%s" />
  <input type="hidden" name="state" value="%s" />
  <input type="hidden" name="nonce" value="%s" />
  <input type="hidden" name="code_challenge" value="%s" />
  <label>Username <input id="username" name="username" /></label>
  <label>Password <input id="password" name="password" type="password" /></label>
  <button id="kc-login" type="submit">Sign In</button>
</form></body></html>`,
				html.EscapeString(q.Get("redirect_uri")),
				html.EscapeString(q.Get("state")),
				html.EscapeString(q.Get("nonce")),
				html.EscapeString(q.Get("code_challenge")),
			)
			return
		}
		if r.Method == http.MethodPost {
			if err := r.ParseForm(); err != nil {
				http.Error(w, "bad form", 400)
				return
			}
			user := strings.TrimSpace(r.PostForm.Get("username"))
			pass := r.PostForm.Get("password")
			sub, ok := s.users[user]
			if !ok || pass != s.password {
				http.Error(w, "invalid credentials", 401)
				return
			}
			code := platform.ID()
			s.mu.Lock()
			s.codes[code] = e2eAuthCode{
				Subject:   sub,
				Nonce:     r.PostForm.Get("nonce"),
				Challenge: r.PostForm.Get("code_challenge"),
				Redirect:  r.PostForm.Get("redirect_uri"),
			}
			s.mu.Unlock()
			target, err := url.Parse(r.PostForm.Get("redirect_uri"))
			if err != nil {
				http.Error(w, "invalid redirect", 400)
				return
			}
			values := target.Query()
			values.Set("code", code)
			values.Set("state", r.PostForm.Get("state"))
			target.RawQuery = values.Encode()
			http.Redirect(w, r, target.String(), http.StatusFound)
			return
		}
		http.Error(w, "method not allowed", 405)
	case "/token":
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad request", 400)
			return
		}
		client, secret, ok := r.BasicAuth()
		if !ok {
			client, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
		}
		s.mu.Lock()
		code, exists := s.codes[r.PostForm.Get("code")]
		delete(s.codes, r.PostForm.Get("code"))
		s.mu.Unlock()
		digest := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		challenge := base64.RawURLEncoding.EncodeToString(digest[:])
		if client != e2eOIDCClient || secret != s.clientSecret || !exists || subtle.ConstantTimeCompare([]byte(challenge), []byte(code.Challenge)) != 1 || r.PostForm.Get("redirect_uri") != code.Redirect {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
			return
		}
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: s.key, KeyID: "e2e-oidc"}}, nil)
		if err != nil {
			http.Error(w, "signing failed", 500)
			return
		}
		now := time.Now()
		token, err := jwt.Signed(signer).Claims(map[string]any{
			"iss":       s.server.URL,
			"sub":       code.Subject,
			"aud":       e2eOIDCClient,
			"azp":       e2eOIDCClient,
			"nonce":     code.Nonce,
			"iat":       now.Unix(),
			"exp":       now.Add(10 * time.Minute).Unix(),
			"auth_time": now.Unix(),
		}).Serialize()
		if err != nil {
			http.Error(w, "signing failed", 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "e2e-discarded-access-token",
			"token_type":   "Bearer",
			"expires_in":   600,
			"id_token":     token,
		})
	case "/logout":
		post := r.URL.Query().Get("post_logout_redirect_uri")
		if post != "" {
			http.Redirect(w, r, post, http.StatusFound)
			return
		}
		w.WriteHeader(200)
	default:
		http.NotFound(w, r)
	}
}

func TestRF01RealBrowserE2EHarness(t *testing.T) {
	brokerURL := os.Getenv("RF01_BROKER_URL")
	certsDir := os.Getenv("RF01_CERTS_DIR")
	dbURL := os.Getenv("A1_TEST_DATABASE_URL")
	distDir := os.Getenv("RF01_WEB_DIST_DIR")
	readyFile := os.Getenv("RF01_E2E_READY_FILE")
	if brokerURL == "" || certsDir == "" || dbURL == "" || distDir == "" || readyFile == "" {
		t.Fatal("missing required RF01 E2E environment variables")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1. Fresh isolated database on real PostgreSQL 17.8 with migrations 00001..00019.
	rootDB, err := sql.Open("pgx", dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer rootDB.Close()
	dbName := "crane_rf01_e2e_" + platform.ID()
	if _, err := rootDB.ExecContext(ctx, `CREATE DATABASE "`+dbName+`"`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = rootDB.Exec(`DROP DATABASE "` + dbName + `" WITH (FORCE)`) }()
	u, err := url.Parse(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + dbName
	db, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(16)
	goose.SetLogger(goose.NopLogger())
	goose.SetBaseFS(migrations.Files)
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpContext(ctx, db, "."); err != nil {
		t.Fatal(err)
	}

	// 2. Seed synthetic tenant, projects, assets, equipment types, points, meters, rules, alarms, users.
	now := time.Now().UTC().Truncate(time.Second)
	installedAt := now.AddDate(0, 0, -45)
	const (
		tenantID   = "tenant-syn"
		p1ID       = "P-SYN"
		p2ID       = "P-SYN2"
		asset1ID   = "CRANE-RF01-E2E-1"
		asset2ID   = "CRANE-P002-E2E-1"
		runtime1ID = "EDGE-SYN-001"
		v1DeviceID = "SIM-V1-E2E-01"
		rule1Code  = "R-E2E-CONTACTOR"
		rule2Code  = "R-E2E-UNKNOWN-BASE"
		rule3Code  = "R-E2E-DETAIL"
	)

	for _, stmt := range []string{
		`INSERT INTO tenants(id,name) VALUES('tenant-syn','Synthetic Tenant') ON CONFLICT DO NOTHING`,
		`INSERT INTO projects(id,tenant_id,name,lifecycle) VALUES('P-SYN','tenant-syn','合成首台项目','PLANNED'),('P-SYN2','tenant-syn','跨项目隔离验证','PLANNED')`,
		`INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code,asset_type,asset_status,use_registration_no)
		 VALUES('CRANE-RF01-E2E-1','P-SYN','首台合成桥式起重机','PLANNED','SYN-CRANE-01','BRIDGE_CRANE','ACTIVE','REG-SYN-001'),
		       ('CRANE-P002-E2E-1','P-SYN2','跨项目隔离行车','PLANNED','SYN-CRANE-02','BRIDGE_CRANE','ACTIVE','REG-SYN-002')`,
		`INSERT INTO devices(id,project_id,asset_device_id,source_mode) VALUES('SIM-V1-E2E-01','P-SYN','CRANE-RF01-E2E-1','SIMULATION'),('EDGE-P002-001','P-SYN2','CRANE-P002-E2E-1','REAL')`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed stmt failed: %v\n%s", err, stmt)
		}
	}

	// Initialize equipment types via production code.
	typeScope, err := equipmenttypes.Scope(true, nil)
	if err != nil {
		t.Fatal(err)
	}
	typePlan, err := equipmenttypes.PlanTypes(ctx, db, typeScope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := equipmenttypes.Apply(ctx, db, typeScope, typePlan.Digest, "e2e-seeder", "seed-types"); err != nil {
		t.Fatal(err)
	}

	// Install 3 equipment slots on CRANE-RF01-E2E-1:
	// - EQ-CONTACTOR-01: has confirmed baseline (initial_usage=0), threshold reached -> E04 NOT_DONE + DONE rework
	// - EQ-HOIST-01: unknown initial_usage=NULL + exact 2^53+1 meter -> E04 数据不足 & G04 exact rendering
	// - EQ-BRAKE-01: has pre-created OPEN work order for MaintenanceCenter 工单详情
	if _, err := db.ExecContext(ctx, `INSERT INTO asset_equipment_installations(id,asset_id,equipment_code,type_code,semantic_slot,criticality,administrative_state,valid_from,installed_at)
VALUES('EQ-E2E-1','CRANE-RF01-E2E-1','EQ-CONTACTOR-01','CONTACTOR','EQ-CONTACTOR-01','HIGH','IN_SERVICE',$1,$1),
      ('EQ-E2E-2','CRANE-RF01-E2E-1','EQ-HOIST-01','MOTOR','EQ-HOIST-01','HIGH','IN_SERVICE',$1,$1),
      ('EQ-E2E-3','CRANE-RF01-E2E-1','EQ-BRAKE-01','BRAKE','EQ-BRAKE-01','HIGH','IN_SERVICE',$1,$1)`, installedAt); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO onboarding_source_rows(id,project_id,asset_id,source_filename,source_sha256,source_sheet,source_row,source_index,row_kind,group_name,item_name,raw,proposed,equipment_installation_id)
VALUES('SR-E2E-1','P-SYN','CRANE-RF01-E2E-1','syn.xlsx',repeat('a',64),'S1',1,1,'EQUIPMENT','大车机构','总接触器','{}','{}','EQ-E2E-1'),
      ('SR-E2E-2','P-SYN','CRANE-RF01-E2E-1','syn.xlsx',repeat('a',64),'S1',2,2,'EQUIPMENT','起升机构','主起升电机','{}','{}','EQ-E2E-2'),
      ('SR-E2E-3','P-SYN','CRANE-RF01-E2E-1','syn.xlsx',repeat('a',64),'S1',3,3,'EQUIPMENT','起升机构','主起升制动器','{}','{}','EQ-E2E-3')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO telemetry_points(id,asset_id,point_code,name,mechanism,equipment_slot,address_kind,raw_data_type,derived_type,unit,acquisition_source,confirmation_status,quality,source_row_id,reviewed_by,reviewed_at)
VALUES('TP-E2E-1','CRANE-RF01-E2E-1','P001','总接触器','大车机构','EQ-CONTACTOR-01','WORD','INT','EDGE_COUNT','count','PLC','CONFIRMED','VERIFIED','SR-E2E-1','e2e-admin',now()),
      ('TP-E2E-2','CRANE-RF01-E2E-1','P002','主起升电机','起升机构','EQ-HOIST-01','WORD','INT','EDGE_COUNT','count','PLC','CONFIRMED','VERIFIED','SR-E2E-2','e2e-admin',now()),
      ('TP-E2E-3','CRANE-RF01-E2E-1','P003','主起升制动器','起升机构','EQ-BRAKE-01','WORD','INT','EDGE_COUNT','count','PLC','CONFIRMED','VERIFIED','SR-E2E-3','e2e-admin',now())`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO meter_definitions(id,asset_id,point_id,meter_code,metric,meter_kind,unit,scope,equipment_slot,formula,status)
VALUES('MD-E2E-1','CRANE-RF01-E2E-1','TP-E2E-1','P001.cycles','cycles','CUMULATIVE','count','EQUIPMENT','EQ-CONTACTOR-01','raw','ACTIVE'),
      ('MD-E2E-2','CRANE-RF01-E2E-1','TP-E2E-2','P002.cycles','cycles','CUMULATIVE','count','EQUIPMENT','EQ-HOIST-01','raw','ACTIVE'),
      ('MD-E2E-3','CRANE-RF01-E2E-1','TP-E2E-3','P003.cycles','cycles','CUMULATIVE','count','EQUIPMENT','EQ-BRAKE-01','raw','ACTIVE')`); err != nil {
		t.Fatal(err)
	}

	// Commission EDGE-SYN-001 as REAL V2 in DIAGNOSTIC with DIAGNOSTIC_OBSERVATION=DIAGNOSTIC and C4_ALARM=ACTIVE (for alarm instances).
	commReq := commissioning.Request{
		TenantId: tenantID,
		Entries: []commissioning.Entry{{
			RuntimeDeviceId:   runtime1ID,
			ProjectId:         p1ID,
			AssetDeviceId:     asset1ID,
			RuntimeInstanceId: "inst-e2e-01",
			SourceNamespace:   "http.v1_2.syn",
			ProtocolVersion:   2,
			SyntheticFixture:  true,
		}},
	}
	commPlan, err := commissioning.PlanRegistration(ctx, db, commReq)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := commissioning.Apply(ctx, db, commReq, commPlan.Digest, "e2e-admin", "e2e-comm-apply"); err != nil {
		t.Fatal(err)
	}
	cv, err := commissioning.TransitionState(ctx, db, runtime1ID, 1, commissioning.TransitionInput{ToState: commissioning.StatePrepared}, "e2e-admin", "e2e-comm-prep", now)
	if err != nil {
		t.Fatal(err)
	}
	cv, err = commissioning.TransitionState(ctx, db, runtime1ID, cv.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateApproved, EvidenceRef: "e2e-approved"}, "e2e-admin", "e2e-comm-appr", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := commissioning.TransitionState(ctx, db, runtime1ID, cv.RowVersion, commissioning.TransitionInput{ToState: commissioning.StateDiagnostic}, "e2e-admin", "e2e-comm-diag", now); err != nil {
		t.Fatal(err)
	}
	if _, err := commissioning.SetCapability(ctx, db, runtime1ID, 0, commissioning.CapabilityInput{
		CapabilityKey: commissioning.CapC4Alarm("default"), State: commissioning.CapStateActive, EvidenceRef: "e2e-c4-active",
	}, "e2e-admin", "e2e-cap-c4", now); err != nil {
		t.Fatal(err)
	}

	// Seed REAL meter states + baselines:
	// - MD-E2E-1: 10,000 cycles, baseline initial_usage=0 -> 100% of 10,000 threshold!
	// - MD-E2E-2: 9,007,199,254,740,993 (2^53+1) cycles, baseline initial_usage=NULL -> 数据不足 & exact 2^53+1 display!
	// - MD-E2E-3: 5,000 cycles, baseline initial_usage=0 -> 100% of 5,000 threshold -> pre-opened work order!
	if _, err := db.ExecContext(ctx, `INSERT INTO meter_states(meter_id,source_mode,runtime_device_id,last_raw_value,accumulated,last_sampled_at,last_quality,trust_state)
VALUES('MD-E2E-1','REAL','EDGE-SYN-001',10000,10000,$1,'GOOD','OK'),
      ('MD-E2E-2','REAL','EDGE-SYN-001',9007199254740993,9007199254740993,$1,'GOOD','OK'),
      ('MD-E2E-3','REAL','EDGE-SYN-001',5000,5000,$1,'GOOD','OK')`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO equipment_meter_baselines(id,equipment_installation_id,meter_id,source_mode,baseline_accumulated,initial_usage,baseline_kind,recorded_by,recorded_at,note)
VALUES('BL-E2E-1','EQ-E2E-1','MD-E2E-1','REAL',0,0,'INITIAL_RECORD','e2e-admin',$1,'confirmed zero baseline'),
      ('BL-E2E-2','EQ-E2E-2','MD-E2E-2','REAL',9007199254740993,NULL,'INITIAL_RECORD','e2e-admin',$1,'unknown historical usage'),
      ('BL-E2E-3','EQ-E2E-3','MD-E2E-3','REAL',0,0,'INITIAL_RECORD','e2e-admin',$1,'confirmed brake baseline')`, installedAt); err != nil {
		t.Fatal(err)
	}

	// Seed 3 approved maintenance rules and evaluate them!
	if _, err := db.ExecContext(ctx, `INSERT INTO maintenance_rules(id,asset_id,rule_code,name,rule_kind,rule_type,equipment_slot,meter_id,interval_meter,basis,approval_status,approved_by,approved_at,effective_from,created_by)
VALUES('RULE-E2E-1','CRANE-RF01-E2E-1','R-E2E-CONTACTOR','大车总接触器寿命保养','MAINTENANCE','METER_BASED','EQ-CONTACTOR-01','MD-E2E-1',10000,'E2E 合成依据','APPROVED','e2e-admin',$1,$1,'e2e-admin'),
      ('RULE-E2E-2','CRANE-RF01-E2E-1','R-E2E-UNKNOWN-BASE','起升电机大修（未知基准）','MAINTENANCE','METER_BASED','EQ-HOIST-01','MD-E2E-2',5000,'E2E 未知基准依据','APPROVED','e2e-admin',$1,$1,'e2e-admin'),
      ('RULE-E2E-3','CRANE-RF01-E2E-1','R-E2E-DETAIL','起升制动器检修','MAINTENANCE','METER_BASED','EQ-BRAKE-01','MD-E2E-3',5000,'E2E 工单详情依据','APPROVED','e2e-admin',$1,$1,'e2e-admin')`, installedAt); err != nil {
		t.Fatal(err)
	}
	if _, err := metering.EvaluateAll(ctx, db, asset1ID, now); err != nil {
		t.Fatalf("initial EvaluateAll failed: %v", err)
	}
	// Create one OPEN work order on RULE-E2E-3 so MaintenanceCenter immediately has an open work order for 工单详情.
	var brakeAlertID string
	if err := db.QueryRowContext(ctx, `SELECT id FROM maintenance_alerts WHERE rule_id='RULE-E2E-3' AND status='OPEN' LIMIT 1`).Scan(&brakeAlertID); err != nil {
		t.Fatalf("missing brake alert: %v", err)
	}
	detailWO, err := metering.CreateFromAlert(ctx, db, brakeAlertID, "e2e-maintainer", "seed-wo-detail")
	if err != nil {
		t.Fatalf("CreateFromAlert for detail WO failed: %v", err)
	}

	// Seed 115 V2 alarm instances in P001 (>100 for E03 server-side pagination + filter + ACK) + 1 in P002.
	var targetAlarmID string
	for i := 1; i <= 115; i++ {
		id := fmt.Sprintf("alm-e2e-%03d", i)
		ts := now.Add(-time.Duration(i) * time.Minute)
		sev := "WARNING"
		state := "ACTIVE"
		code := fmt.Sprintf("WARN_%03d", i)
		text := fmt.Sprintf("合成警告实例 #%03d", i)
		if i == 65 {
			sev = "CRITICAL"
			state = "ACTIVE"
			code = "HOIST_OVERLOAD_P2"
			text = "第2页目标严重过载告警（E03）"
			targetAlarmID = id
		} else if i > 65 {
			sev = "INFO"
			state = "CLEARED"
			code = fmt.Sprintf("INFO_%03d", i)
			text = fmt.Sprintf("历史已恢复告警 #%03d", i)
		}
		var clearedAt any
		clearedKnown := false
		if state == "CLEARED" {
			clearedAt = ts.Add(30 * time.Second)
			clearedKnown = true
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO alarm_instances(
			id, project_id, asset_id, runtime_id, source_mode,
			source_namespace, source_epoch, scope, condition_key, instance_id, severity, code, text,
			state, occurred_at, cleared_at, cleared_time_known, ack_state,
			row_version, created_at, updated_at
		) VALUES($1,$2,$3,$4,'REAL','http.v1_2.syn','ep-e2e-1','default',$5,$6,$7,$8,$9,$10,$11,$12,$13,'UNACKED',1,$11,$11)`,
			id, p1ID, asset1ID, runtime1ID,
			fmt.Sprintf("cond.%03d", i), fmt.Sprintf("i-%03d", i), sev, code, text,
			state, ts, clearedAt, clearedKnown,
		); err != nil {
			t.Fatalf("seed alarm %d failed: %v", i, err)
		}
	}
	const p002AlarmID = "alm-p002-001"
	if _, err := db.ExecContext(ctx, `INSERT INTO alarm_instances(
		id, project_id, asset_id, runtime_id, source_mode,
		source_namespace, source_epoch, scope, condition_key, instance_id, severity, code, text,
		state, occurred_at, cleared_time_known, ack_state,
		row_version, created_at, updated_at
	) VALUES($1,'P-SYN2','CRANE-P002-E2E-1','EDGE-P002-001','REAL','http.v1_2.syn','ep-p2','default','cond.p2','i-p2','CRITICAL','P2_ISOLATED','跨项目隔离告警','ACTIVE',$2,false,'UNACKED',1,$2,$2)`,
		p002AlarmID, now); err != nil {
		t.Fatal(err)
	}

	// 3. Start real HTTPS OIDC Identity Provider & bind real users in PostgreSQL.
	// Generate synthetic test credentials at runtime (never hardcoded literals).
	runtimeOIDCSecret := platform.ID() + platform.ID()
	runtimeLoginPass := platform.ID()
	oidcUsers := map[string]string{
		"e2e-admin":      "sub-e2e-admin",
		"e2e-maintainer": "sub-e2e-maintainer",
		"e2e-viewer":     "sub-e2e-viewer",
		"e2e-p002":       "sub-e2e-p002",
	}
	oidcSrv := newE2EOIDCServer(t, oidcUsers, runtimeOIDCSecret, runtimeLoginPass)
	userSpecs := []struct {
		id, sub, name, project, role string
	}{
		{"user-e2e-admin", "sub-e2e-admin", "e2e-admin", p1ID, "platform_admin"},
		{"user-e2e-maintainer", "sub-e2e-maintainer", "e2e-maintainer", p1ID, "maintainer"},
		{"user-e2e-viewer", "sub-e2e-viewer", "e2e-viewer", p1ID, "viewer"},
		{"user-e2e-p002", "sub-e2e-p002", "e2e-p002", p2ID, "maintainer"},
	}
	for _, uSpec := range userSpecs {
		if err := identity.Bind(ctx, db, uSpec.id, oidcSrv.server.URL, uSpec.sub, uSpec.name, true, auditlog.Event{Actor: "e2e-seed"}); err != nil {
			t.Fatal(err)
		}
		if err := identity.ChangeGrant(ctx, db, uSpec.id, uSpec.project, uSpec.role, false, auditlog.Event{Actor: "e2e-seed"}); err != nil {
			t.Fatal(err)
		}
	}

	// 4. Start real production device.Store, V1 simulation shadow (for V1 WATCH compatibility), and MQTT runtimeLoop.
	store, err := device.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	v1Birth := contract.WithPayload(contract.Envelope{
		SchemaVersion: 1, MessageId: platform.ID(), TenantId: tenantID, ProjectId: p1ID, DeviceId: v1DeviceID,
		BootId: "v1-e2e-boot", BootSeq: 1, Sequence: 1, Kind: "BIRTH", SentAt: now,
	}, contract.BirthPayload{
		EdgeHealth: "EDGE_HEALTHY", ControllerHealth: "CONTROLLER_HEALTHY", SensorHealth: "HEALTHY",
		Reported: contract.ReportedState{OperatingState: "SILENT", Mode: "AUTO", AlarmState: "OK"},
	})
	if accepted, err := store.Apply(ctx, v1Birth); err != nil || !accepted {
		t.Fatalf("seed V1 shadow failed: accepted=%v err=%v", accepted, err)
	}

	a1Copy := asset1ID
	manifest := contract.FleetManifest{
		TenantId: tenantID,
		Devices: []contract.RuntimeDescriptor{
			{RuntimeDeviceId: runtime1ID, ProjectId: p1ID, SourceMode: "REAL", AssetDeviceId: &a1Copy},
			{RuntimeDeviceId: v1DeviceID, ProjectId: p1ID, SourceMode: "SIMULATION", AssetDeviceId: &a1Copy},
		},
	}
	cloudCfg := platform.Config{
		Env:     "production",
		MQTTURL: brokerURL,
		CertDir: certsDir,
		TTL:     30,
		Grace:   5,
	}
	leases := session.New(db, 30*time.Second, 5*time.Second)
	logger := platform.Logger("rf01-e2e-cloud")
	rt, err := startRuntime(ctx, cloudCfg, db, manifest, store, leases, logger)
	if err != nil {
		t.Fatalf("startRuntime failed: %v", err)
	}
	defer rt.broker.CM.Disconnect(context.Background())

	// Wait until cloud-api MQTT connection is up and subscribed.
	waitDeadline := time.Now().Add(10 * time.Second)
	for !rt.mqttUp.Load() && time.Now().Before(waitDeadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if !rt.mqttUp.Load() {
		t.Fatal("cloud-api MQTT runtime did not become ready")
	}

	// 5. Start real same-origin HTTPS server hosting real webauth BFF + real Cloud API + real built Web Console dist.
	var delegate atomic.Value
	appSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		delegate.Load().(http.Handler).ServeHTTP(w, r)
	}))
	defer appSrv.Close()

	webMgr, err := webauth.New(ctx, db, webauth.Config{
		PublicURL:    appSrv.URL,
		Issuer:       oidcSrv.server.URL,
		ClientID:     e2eOIDCClient,
		ClientSecret: []byte(runtimeOIDCSecret),
		ServerSecret: []byte(platform.ID() + platform.ID()),
		AbsoluteTTL:  time.Hour,
		IdleTTL:      15 * time.Minute,
		HTTPClient:   oidcSrv.server.Client(),
	})
	if err != nil {
		t.Fatalf("webauth.New failed: %v", err)
	}
	mux := http.NewServeMux()
	handlers := &apiHandler{
		config:    cloudCfg,
		db:        db,
		store:     store,
		leases:    leases,
		active:    func(contract.Shadow) bool { return true },
		list:      store.List,
		logger:    logger,
		wsClients: &atomic.Int64{},
		dbErrors:  &atomic.Int64{},
		web:       webMgr,
		ops:       operations.Config{StaleAfter: operations.DefaultStaleAfter, MaxFutureSkew: operations.DefaultMaxFutureSkew},
		evaluate:  rt.evaluate,
	}
	if err := handlers.register(mux); err != nil {
		t.Fatalf("handlers.register failed: %v", err)
	}
	// Static SPA fallback for built apps/web-console/dist on the same HTTPS origin.
	fileSrv := http.FileServer(http.Dir(distDir))
	rootHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/auth/") || strings.HasPrefix(r.URL.Path, "/ws/") || strings.HasPrefix(r.URL.Path, "/health/") || r.URL.Path == "/metrics" {
			mux.ServeHTTP(w, r)
			return
		}
		clean := filepath.Clean(strings.TrimPrefix(r.URL.Path, "/"))
		if clean == "." || clean == "" {
			http.ServeFile(w, r, filepath.Join(distDir, "index.html"))
			return
		}
		target := filepath.Join(distDir, clean)
		if info, err := os.Stat(target); err == nil && !info.IsDir() {
			fileSrv.ServeHTTP(w, r)
			return
		}
		http.ServeFile(w, r, filepath.Join(distDir, "index.html"))
	})
	delegate.Store(http.Handler(rootHandler))

	// 6. Start real synthsource HTTP V1.2 server + real Go realagent.Agent over mTLS Mosquitto 2.0.23.
	src := synthsource.NewServer()
	unitM := "m"
	initObs := time.Now().UTC().Format(time.RFC3339)
	src.SetDevice(&synthsource.DeviceFixture{
		AssetDeviceID:    asset1ID,
		SourceEpoch:      "ep-e2e-1",
		ControllerHealth: "HEALTHY",
		SensorHealth:     "HEALTHY",
		Signals: map[string]synthsource.SignalState{
			"position.x": {Value: 12.34, Unit: &unitM, Quality: "GOOD", ObservedAt: &initObs, TimeBasis: "SOURCE_TIME"},
			"position.y": {Value: 6.78, Unit: &unitM, Quality: "GOOD", ObservedAt: &initObs, TimeBasis: "SOURCE_TIME"},
		},
	})
	srcSrv := httptest.NewServer(src.Handler())
	defer srcSrv.Close()

	storeDir := t.TempDir()
	st, err := realagent.OpenFileReliableStore(filepath.Join(storeDir, runtime1ID), 4*1024*1024)
	if err != nil {
		t.Fatalf("OpenFileReliableStore failed: %v", err)
	}
	defer st.Close()
	tID, pID, aID, rID := tenantID, p1ID, asset1ID, runtime1ID
	instID, ns := "inst-e2e-01", "http.v1_2.syn"
	srcURL := srcSrv.URL
	agentCfg := realagent.Config{
		ConfigSchemaVersion: 1,
		Status:              "READY",
		SyntheticFixture:    true,
		TenantID:            &tID,
		ProjectID:           &pID,
		AssetDeviceID:       &aID,
		RuntimeDeviceID:     &rID,
		RuntimeInstanceID:   &instID,
		SourceNamespace:     &ns,
		BindingRevision:     1,
		ConfigRevision:      1,
		AdapterKind:         "http_v1_2_ext",
		AdapterVersion:      "1.2.0-ext",
		SourceBaseURL:       &srcURL,
		BrokerURL:           &brokerURL,
		CertDir:             &certsDir,
		DataDir:             &storeDir,
		DiskBudgetBytes:     4 * 1024 * 1024,
		PollIntervalMs:      300,
		MeterIntervalMs:     1500,
		EventIntervalMs:     1500,
		HeartbeatIntervalMs: 500,
		SnapshotIntervalMs:  400,
		HTTPTimeoutMs:       1500,
		MaxResponseBytes:    262144,
		FutureSkewSeconds:   30,
		SoftwareVersion:     "rf01-e2e",
		EnableReliable:      false,
		Signals: []realagent.SignalMapping{
			{SignalCode: "position.x", SourceField: "position.x", ValueKind: "NUMBER", ExpectedUnit: "m"},
			{SignalCode: "position.y", SourceField: "position.y", ValueKind: "NUMBER", ExpectedUnit: "m"},
		},
	}
	agent, err := realagent.NewAgent(agentCfg, nil, nil, st, nil)
	if err != nil {
		t.Fatalf("realagent.NewAgent failed: %v", err)
	}
	agentErrCh := make(chan error, 1)
	go func() { agentErrCh <- agent.Run(ctx) }()

	// Wait until initial diagnostic observation position.x arrives in PostgreSQL from real Edge -> Mosquitto -> cloud-api.
	obsDeadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(obsDeadline) {
		var cnt int
		_ = db.QueryRowContext(ctx, `SELECT count(*) FROM runtime_diagnostic_latest WHERE runtime_id=$1 AND signal_code='position.x'`, runtime1ID).Scan(&cnt)
		if cnt > 0 {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	var initCnt int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM runtime_diagnostic_latest WHERE runtime_id=$1 AND signal_code='position.x'`, runtime1ID).Scan(&initCnt); err != nil || initCnt == 0 {
		t.Fatalf("initial realagent diagnostic observation did not land in PostgreSQL (cnt=%d err=%v)", initCnt, err)
	}

	// 7. Loopback-only control server for Playwright to mutate synthsource & read back PostgreSQL state.
	shutdownCh := make(chan struct{}, 1)
	ctrlMux := http.NewServeMux()
	ctrlMux.HandleFunc("POST /ctrl/source", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			X          *float64 `json:"x"`
			Y          *float64 `json:"y"`
			MissingY   bool     `json:"missingY"`
			FailStatus int      `json:"failStatus"`
			AgeSeconds int      `json:"ageSeconds"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		obs := time.Now().UTC().Add(-time.Duration(body.AgeSeconds) * time.Second).Format(time.RFC3339)
		src.UpdateDevice(asset1ID, func(d *synthsource.DeviceFixture) {
			d.FailStatus = body.FailStatus
			if body.X != nil {
				d.Signals["position.x"] = synthsource.SignalState{Value: *body.X, Unit: &unitM, Quality: "GOOD", ObservedAt: &obs, TimeBasis: "SOURCE_TIME"}
			}
			if body.MissingY {
				d.Signals["position.y"] = synthsource.SignalState{Value: nil, Unit: &unitM, Quality: "MISSING", ObservedAt: &obs, TimeBasis: "SOURCE_TIME"}
			} else if body.Y != nil {
				d.Signals["position.y"] = synthsource.SignalState{Value: *body.Y, Unit: &unitM, Quality: "GOOD", ObservedAt: &obs, TimeBasis: "SOURCE_TIME"}
			}
		})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "observedAt": obs, "writeAttempts": src.WriteAttempts.Load()})
	})
	ctrlMux.HandleFunc("GET /ctrl/db/alarm", func(w http.ResponseWriter, r *http.Request) {
		inst, err := alarm.GetInstance(r.Context(), db, r.URL.Query().Get("id"))
		if err != nil {
			http.Error(w, err.Error(), 404)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(inst)
	})
	ctrlMux.HandleFunc("POST /ctrl/db/bump-alarm", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		var newVer int64
		if err := db.QueryRowContext(r.Context(), `UPDATE alarm_instances SET row_version = row_version + 1, updated_at = now() WHERE id = $1 RETURNING row_version`, id).Scan(&newVer); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "rowVersion": newVer})
	})
	ctrlMux.HandleFunc("GET /ctrl/db/maintenance", func(w http.ResponseWriter, r *http.Request) {
		asset := r.URL.Query().Get("assetId")
		var openObligations, satisfiedObligations, cycleNo, woCount, replCount int
		_ = db.QueryRowContext(r.Context(), `SELECT count(*) FROM maintenance_obligations WHERE rule_id='RULE-E2E-1' AND status='OPEN'`).Scan(&openObligations)
		_ = db.QueryRowContext(r.Context(), `SELECT count(*) FROM maintenance_obligations WHERE rule_id='RULE-E2E-1' AND status='SATISFIED'`).Scan(&satisfiedObligations)
		_ = db.QueryRowContext(r.Context(), `SELECT cycle_no FROM maintenance_schedules WHERE rule_id='RULE-E2E-1' AND source_mode='REAL'`).Scan(&cycleNo)
		_ = db.QueryRowContext(r.Context(), `SELECT count(*) FROM maintenance_work_orders WHERE rule_id='RULE-E2E-1'`).Scan(&woCount)
		_ = db.QueryRowContext(r.Context(), `SELECT count(*) FROM equipment_replacements WHERE asset_id=$1`, asset).Scan(&replCount)
		var latestInitialUsage sql.NullFloat64
		_ = db.QueryRowContext(r.Context(), `SELECT b.initial_usage FROM equipment_meter_baselines b JOIN asset_equipment_installations i ON i.id = b.equipment_installation_id WHERE i.asset_id=$1 AND i.semantic_slot='EQ-CONTACTOR-01' ORDER BY b.recorded_at DESC LIMIT 1`, asset).Scan(&latestInitialUsage)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"openObligations":       openObligations,
			"satisfiedObligations":  satisfiedObligations,
			"cycleNo":               cycleNo,
			"workOrders":            woCount,
			"replacements":          replCount,
			"latestInitialUsageNil": !latestInitialUsage.Valid,
		})
	})
	ctrlMux.HandleFunc("GET /ctrl/db/diagnostics", func(w http.ResponseWriter, r *http.Request) {
		var xVal sql.NullFloat64
		var xObs sql.NullTime
		var lastHb sql.NullTime
		var readErrs int
		_ = db.QueryRowContext(r.Context(), `SELECT number_value, observed_at FROM runtime_diagnostic_latest WHERE runtime_id=$1 AND signal_code='position.x'`, runtime1ID).Scan(&xVal, &xObs)
		_ = db.QueryRowContext(r.Context(), `SELECT last_heartbeat_at, source_read_errors FROM runtime_connection_state WHERE runtime_id=$1`, runtime1ID).Scan(&lastHb, &readErrs)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"xValue":           xVal.Float64,
			"xObservedAt":      xObs.Time.UTC().Format(time.RFC3339Nano),
			"lastHeartbeatAt":  lastHb.Time.UTC().Format(time.RFC3339Nano),
			"sourceReadErrors": readErrs,
			"writeAttempts":    src.WriteAttempts.Load(),
		})
	})
	ctrlMux.HandleFunc("POST /ctrl/db/revoke-user", func(w http.ResponseWriter, r *http.Request) {
		userID := r.URL.Query().Get("userId")
		projectID := r.URL.Query().Get("projectId")
		if err := identity.ChangeGrant(r.Context(), db, userID, projectID, "", true, auditlog.Event{Actor: "e2e-ctrl"}); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"revoked": true})
	})
	ctrlMux.HandleFunc("POST /ctrl/shutdown", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		select {
		case shutdownCh <- struct{}{}:
		default:
		}
	})
	ctrlSrv := httptest.NewServer(ctrlMux)
	defer ctrlSrv.Close()

	// 8. Publish ready manifest for e2e-run.mjs + Playwright!
	readyData, err := json.MarshalIndent(map[string]any{
		"webOrigin":         appSrv.URL,
		"ctrlOrigin":        ctrlSrv.URL,
		"assetId":           asset1ID,
		"p002AssetId":       asset2ID,
		"runtimeId":         runtime1ID,
		"v1DeviceId":        v1DeviceID,
		"targetAlarmId":     targetAlarmID,
		"p002AlarmId":       p002AlarmID,
		"detailWorkOrderId": detailWO.ID,
		"detailWorkOrderCo": detailWO.Code,
		"ruleCode":          rule1Code,
		"unknownRuleCode":   rule2Code,
		"password":          runtimeLoginPass,
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(readyFile, readyData, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("RF01_E2E_HARNESS=READY web=%s ctrl=%s", appSrv.URL, ctrlSrv.URL)

	select {
	case <-shutdownCh:
		cancel()
	case <-time.After(4 * time.Minute):
		cancel()
		t.Fatal("E2E harness timed out waiting for shutdown signal")
	}
	<-agentErrCh
}
