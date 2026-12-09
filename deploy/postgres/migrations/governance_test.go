package migrations_test

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/guolichen007/crane-operations-platform/deploy/postgres/migrations"
	"github.com/guolichen007/crane-operations-platform/internal/platform"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

// Migration-version governance: the goose version record must stay consistent
// with the applied schema. 00012 adds spec_json and is forward-only, so its Down
// must refuse to run (not silently no-op) — a no-op Down would roll the version
// record back to 11 while leaving the spec_json column behind, making a later Up
// fail on a duplicate column.

func setupGoose(t *testing.T) {
	t.Helper()
	goose.SetLogger(goose.NopLogger())
	goose.SetBaseFS(migrations.Files)
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
}

func openIsolated(t *testing.T) *sql.DB {
	t.Helper()
	source := os.Getenv("A1_TEST_DATABASE_URL")
	if source == "" {
		t.Skip("requires isolated PostgreSQL (A1_TEST_DATABASE_URL)")
	}
	root, err := sql.Open("pgx", source)
	if err != nil {
		t.Fatal(err)
	}
	name := "crane_mig_gov_" + platform.ID()
	if _, err := root.Exec(`CREATE DATABASE "` + name + `"`); err != nil {
		root.Close()
		t.Fatalf("isolated test DB create failed: %v", err)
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
	return db
}

func specColumnPresent(t *testing.T, db *sql.DB) bool {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM information_schema.columns WHERE table_name='asset_equipment_installations' AND column_name='spec_json'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func currentVersion(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	var v int64
	if err := db.QueryRow(`SELECT max(version_id) FROM goose_db_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestMigrationUpFromEmptyAppliesSpec(t *testing.T) {
	db := openIsolated(t)
	setupGoose(t)
	if err := goose.UpContext(context.Background(), db, "."); err != nil {
		t.Fatal(err)
	}
	if !specColumnPresent(t, db) {
		t.Fatal("spec_json column missing after up from empty")
	}
	if v := currentVersion(t, db); v != migrations.Latest() {
		t.Fatalf("version = %d, want %d", v, migrations.Latest())
	}
}

func TestMigrationDownRefusedKeepsVersionConsistent(t *testing.T) {
	db := openIsolated(t)
	setupGoose(t)
	if err := goose.UpContext(context.Background(), db, "."); err != nil {
		t.Fatal(err)
	}
	// A forward-only Down must refuse, not roll back the version record while
	// leaving the spec_json column behind.
	if err := goose.DownContext(context.Background(), db, "."); err == nil {
		t.Fatal("goose down succeeded, want forward-only refusal")
	}
	if !specColumnPresent(t, db) {
		t.Fatal("spec_json column lost after refused down")
	}
	if v := currentVersion(t, db); v != migrations.Latest() {
		t.Fatalf("version after refused down = %d, want %d (record must stay consistent with schema)", v, migrations.Latest())
	}
}

func TestMigrationUpFromOldDatabase(t *testing.T) {
	db := openIsolated(t)
	setupGoose(t)
	// An environment frozen at 00011 (pre-spec_json) must upgrade cleanly.
	if err := goose.UpToContext(context.Background(), db, ".", 11); err != nil {
		t.Fatal(err)
	}
	if specColumnPresent(t, db) {
		t.Fatal("spec_json column present before 00012, want absent")
	}
	if err := goose.UpContext(context.Background(), db, "."); err != nil {
		t.Fatalf("upgrade from 00011 to latest failed: %v", err)
	}
	if !specColumnPresent(t, db) {
		t.Fatal("spec_json column missing after upgrade")
	}
	if v := currentVersion(t, db); v != migrations.Latest() {
		t.Fatalf("version = %d, want %d", v, migrations.Latest())
	}
}

// P1: a populated schema-12 database (OIDC users, project + portfolio grants, sessions, audit) is
// migrated to 13 without losing or changing anything; existing identities stay enabled and
// unmanaged (no username, idp_state SYNCED, no system role), new tables start empty, and the new
// constraints accept the existing rows.
func TestMigration12To13PreservesPopulatedData(t *testing.T) {
	db := openIsolated(t)
	setupGoose(t)
	ctx := context.Background()
	if err := goose.UpToContext(ctx, db, ".", 12); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO tenants(id,name) VALUES('t1','t1') ON CONFLICT DO NOTHING`,
		`INSERT INTO projects(id,tenant_id,name) VALUES('P-M','t1','迁移项目')`,
		`INSERT INTO portfolio_scopes(id,tenant_id,code,name) VALUES('PS-M','t1','PS-M','组合')`,
		`INSERT INTO users(id,subject,issuer,display_name,enabled) VALUES('owner','00000000-0000-4000-8000-0000000000aa','https://crane.example/realms/crane','OWNER',true),('old','00000000-0000-4000-8000-0000000000bb','https://crane.example/realms/crane','Old',false)`,
		`INSERT INTO project_memberships(user_id,project_id,role) VALUES('owner','P-M','platform_admin')`,
		`INSERT INTO portfolio_memberships(user_id,portfolio_scope_id,role) VALUES('owner','PS-M','portfolio_manager')`,
		`INSERT INTO web_sessions(session_hash,user_id,csrf_hash,created_at,last_seen_at,expires_at,idle_expires_at) VALUES(decode(repeat('ab',32),'hex'),'owner',decode(repeat('cd',32),'hex'),now(),now(),now()+interval '1 hour',now()+interval '10 minutes')`,
		`INSERT INTO audit_logs(user_id,project_id,action,result,request_id) VALUES('owner','P-M','login_success','success','r-1')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(stmt, err)
		}
	}
	fingerprint := func() string {
		var s string
		if err := db.QueryRow(`SELECT md5(
		  (SELECT string_agg(id||'|'||subject||'|'||coalesce(issuer,'')||'|'||display_name||'|'||enabled::text, ',' ORDER BY id) FROM users)||'#'||
		  (SELECT string_agg(user_id||'|'||project_id||'|'||role, ',' ORDER BY user_id) FROM project_memberships)||'#'||
		  (SELECT string_agg(user_id||'|'||portfolio_scope_id||'|'||role, ',' ORDER BY user_id) FROM portfolio_memberships)||'#'||
		  (SELECT count(*)::text FROM web_sessions)||'#'||
		  (SELECT string_agg(user_id||'|'||action||'|'||result||'|'||request_id, ',' ORDER BY id) FROM audit_logs))`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := fingerprint()
	if err := goose.UpToContext(ctx, db, ".", 13); err != nil {
		t.Fatalf("12 -> 13 on populated data: %v", err)
	}
	if v := currentVersion(t, db); v != 13 {
		t.Fatalf("version = %d", v)
	}
	if after := fingerprint(); after != before {
		t.Fatal("existing users / grants / sessions / audit changed by 00013")
	}
	var unmanaged, roles, provisions, departments int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM users WHERE id IN ('owner','old') AND username IS NULL AND idp_state='SYNCED' AND version=1 AND sessions_revoked_at IS NULL),
	  (SELECT count(*) FROM system_memberships),(SELECT count(*) FROM account_provisions),(SELECT count(*) FROM departments)`).Scan(&unmanaged, &roles, &provisions, &departments); err != nil {
		t.Fatal(err)
	}
	if unmanaged != 2 || roles != 0 || provisions != 0 || departments != 0 {
		t.Fatalf("post-migration defaults: unmanaged=%d roles=%d provisions=%d departments=%d", unmanaged, roles, provisions, departments)
	}
	// Forward-only: Down refuses and the version stays 13.
	if err := goose.DownContext(ctx, db, "."); err == nil {
		t.Fatal("00013 down must refuse")
	}
	if v := currentVersion(t, db); v != 13 {
		t.Fatalf("version after refused down = %d", v)
	}
}

// R9 A1: a populated schema-13 database (people, roles, provisions, audit) migrates to 14 without
// changing anything; nobody is archived or protected by the migration; the new CHECKs accept every
// existing row; an archived person can never be enabled again; forward-only.
func TestMigration13To14PersonnelArchive(t *testing.T) {
	db := openIsolated(t)
	setupGoose(t)
	ctx := context.Background()
	if err := goose.UpToContext(ctx, db, ".", 13); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO tenants(id,name) VALUES('t1','t1') ON CONFLICT DO NOTHING`,
		`INSERT INTO users(id,subject,issuer,display_name,enabled,username) VALUES('owner','00000000-0000-4000-8000-0000000000aa','https://crane.example/realms/crane','OWNER',true,'owner'),('off','00000000-0000-4000-8000-0000000000bb','https://crane.example/realms/crane','Off',false,'off')`,
		`INSERT INTO system_memberships(user_id,role,granted_by) VALUES('owner','system_admin','host:ops')`,
		`INSERT INTO account_provisions(id,actor,idempotency_key,payload_sha256,username,request,state) VALUES('p1','owner','key-0000001','x','off','{}','COMPLETED')`,
		`INSERT INTO audit_logs(user_id,action,result,request_id,target_user_id) VALUES('owner','account_disabled','success','r-1','off')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(stmt, err)
		}
	}
	fingerprint := func() string {
		var s string
		if err := db.QueryRow(`SELECT md5((SELECT string_agg(id||'|'||enabled::text||'|'||coalesce(username,'')||'|'||version::text, ',' ORDER BY id) FROM users)||'#'||
		  (SELECT string_agg(user_id||role, ',') FROM system_memberships)||'#'||(SELECT string_agg(id||state, ',') FROM account_provisions)||'#'||(SELECT count(*)::text FROM audit_logs))`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := fingerprint()
	if err := goose.UpToContext(ctx, db, ".", 14); err != nil {
		t.Fatalf("13 -> 14: %v", err)
	}
	if fingerprint() != before {
		t.Fatal("00014 changed existing people / roles / provisions / audit")
	}
	var archived, protected int
	if err := db.QueryRow(`SELECT count(*) FILTER (WHERE archived_at IS NOT NULL), count(*) FILTER (WHERE protected_reason IS NOT NULL) FROM users`).Scan(&archived, &protected); err != nil || archived != 0 || protected != 0 {
		t.Fatalf("migration archived/protected people: %d/%d %v", archived, protected, err)
	}
	if _, err := db.Exec(`UPDATE users SET archived_at=now() WHERE id='owner'`); err == nil {
		t.Fatal("an enabled person was archived (CHECK users_archived_disabled missing)")
	}
	if _, err := db.Exec(`UPDATE users SET archived_at=now() WHERE id='off'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE users SET enabled=true WHERE id='off'`); err == nil {
		t.Fatal("an archived person was re-enabled")
	}
	if _, err := db.Exec(`UPDATE users SET protected_reason='OWNER' WHERE id='off'`); err == nil {
		t.Fatal("an archived person was marked protected")
	}
	if _, err := db.Exec(`UPDATE account_provisions SET state='PURGED' WHERE id='p1'`); err != nil {
		t.Fatal("PURGED provision state refused:", err)
	}
	if err := goose.DownContext(ctx, db, "."); err == nil {
		t.Fatal("00014 down must refuse")
	}
}

// R9 B: 14 → 15 is additive (no existing row changes), forward-only, and the database itself keeps
// SIMULATION / TEST rules away from REAL schedules / alerts / work orders.
func TestMigration14To15MeteringIsAdditiveAndIsolated(t *testing.T) {
	db := openIsolated(t)
	setupGoose(t)
	ctx := context.Background()
	if err := goose.UpToContext(ctx, db, ".", 14); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO tenants(id,name) VALUES('t1','t1') ON CONFLICT DO NOTHING`,
		`INSERT INTO projects(id,tenant_id,name) VALUES('P','t1','P')`,
		`INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code) VALUES('A','P','A','PLANNED','A-1')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(stmt, err)
		}
	}
	var before string
	_ = db.QueryRow(`SELECT md5(string_agg(id||display_name||asset_status||version::text, ',')) FROM asset_devices`).Scan(&before)
	if err := goose.UpToContext(ctx, db, ".", 15); err != nil {
		t.Fatalf("14 -> 15: %v", err)
	}
	var after string
	_ = db.QueryRow(`SELECT md5(string_agg(id||display_name||asset_status||version::text, ',')) FROM asset_devices`).Scan(&after)
	if after != before {
		t.Fatal("00015 changed existing assets")
	}
	for _, stmt := range []string{
		`INSERT INTO maintenance_rules(id,asset_id,rule_code,name,rule_kind,rule_type,interval_days,basis,created_by,test_only) VALUES('R-T','A','T','t','MAINTENANCE','TIME_BASED',30,'x','x',true),('R-R','A','R','r','MAINTENANCE','TIME_BASED',30,'x','x',false)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(stmt, err)
		}
	}
	for name, stmt := range map[string]string{
		"test rule → REAL schedule":    `INSERT INTO maintenance_schedules(rule_id,source_mode) VALUES('R-T','REAL')`,
		"real rule → SIMULATION alert": `INSERT INTO maintenance_alerts(id,rule_id,asset_id,source_mode,cycle_no,stage,triggered_at) VALUES('x','R-R','A','SIMULATION',1,'DUE',now())`,
		"test rule approved":           `UPDATE maintenance_rules SET approval_status='APPROVED',approved_by='x',approved_at=now(),effective_from=now() WHERE id='R-T'`,
		"negative meter accumulation":  `INSERT INTO meter_states(meter_id,source_mode,runtime_device_id,accumulated) VALUES('nope','REAL','d',-1)`,
	} {
		if _, err := db.Exec(stmt); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	if _, err := db.Exec(`INSERT INTO maintenance_schedules(rule_id,source_mode) VALUES('R-T','SIMULATION'),('R-R','REAL')`); err != nil {
		t.Fatal("legal schedules refused:", err)
	}
	if err := goose.DownContext(ctx, db, "."); err == nil {
		t.Fatal("00015 down must refuse")
	}
}

// R9 收口: 00016 is additive. Existing meter states start trusted (OK, no pending window), existing
// schedules get no data gaps, existing users are no test accounts (purge needs an explicit mark);
// the new CHECKs refuse an inconsistent pending window and a protected test account.
func TestMigration15To16TrustAndReadinessAreAdditive(t *testing.T) {
	db := openIsolated(t)
	setupGoose(t)
	ctx := context.Background()
	if err := goose.UpToContext(ctx, db, ".", 15); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO tenants(id,name) VALUES('t1','t1') ON CONFLICT DO NOTHING`,
		`INSERT INTO projects(id,tenant_id,name) VALUES('P','t1','P')`,
		`INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code) VALUES('A','P','A','PLANNED','A-1')`,
		`INSERT INTO users(id,subject,issuer,display_name,enabled,protected_reason) VALUES('owner','s-o','https://x','OWNER',true,'OWNER'),('staff','s-s','https://x','员工',true,NULL)`,
		`INSERT INTO maintenance_rules(id,asset_id,rule_code,name,rule_kind,rule_type,interval_days,basis,created_by,test_only) VALUES('R-T','A','T','t','MAINTENANCE','TIME_BASED',30,'x','x',true)`,
		`INSERT INTO maintenance_schedules(rule_id,source_mode,status) VALUES('R-T','SIMULATION','NORMAL')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(stmt, err)
		}
	}
	if err := goose.UpToContext(ctx, db, ".", 16); err != nil {
		t.Fatalf("15 -> 16: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM users WHERE test_account`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("existing users marked as test accounts: %d %v", n, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM maintenance_schedules WHERE data_gaps='{}' AND reason IS NULL AND status='NORMAL'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("existing schedule changed: %d %v", n, err)
	}
	for name, stmt := range map[string]string{
		"protected test account": `UPDATE users SET test_account=true WHERE id='owner'`,
	} {
		if _, err := db.Exec(stmt); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	// The pending window CHECK itself (a meter_states row needs a full point / meter chain; the
	// constraint text is the evidence that OK ⇔ no window and the three window columns go together).
	var def string
	if err := db.QueryRow(`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='meter_states_pending_consistent'`).Scan(&def); err != nil ||
		!strings.Contains(def, "trust_state") || !strings.Contains(def, "pending_first_raw") || !strings.Contains(def, "pending_last_raw") {
		t.Fatalf("pending window CHECK missing: %q %v", def, err)
	}
	if _, err := db.Exec(`UPDATE users SET test_account=true WHERE id='staff'`); err != nil {
		t.Fatal("explicit test mark refused:", err)
	}
	if err := goose.DownContext(ctx, db, "."); err == nil {
		t.Fatal("00016 down must refuse")
	}
}

func TestMigration16To17CommissioningAndDiagnosticsAreAdditive(t *testing.T) {
	db := openIsolated(t)
	setupGoose(t)
	ctx := context.Background()
	if err := goose.UpToContext(ctx, db, ".", 16); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpToContext(ctx, db, ".", 17); err != nil {
		t.Fatalf("16 -> 17: %v", err)
	}
	for _, tbl := range []string{"runtime_commissioning", "runtime_capability_activation", "runtime_connection_state", "runtime_diagnostic_latest", "runtime_diagnostic_observations"} {
		var exists bool
		if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM information_schema.tables WHERE table_name=$1)`, tbl).Scan(&exists); err != nil || !exists {
			t.Fatalf("table %s missing after 00017: %v", tbl, err)
		}
	}
	if err := goose.DownContext(ctx, db, "."); err == nil {
		t.Fatal("00017 down must refuse")
	}
}

func TestMigration16To19PreservesPopulatedHistoryAndNotDone(t *testing.T) {
	db := openIsolated(t)
	setupGoose(t)
	ctx := context.Background()
	if err := goose.UpToContext(ctx, db, ".", 16); err != nil {
		t.Fatal(err)
	}
	// Seed populated schema-16 records: asset, runtime, point, meter (DECREASE_PENDING), V1 alarm,
	// two maintenance rules with a historical DONE order and a historical NOT_DONE order.
	for _, stmt := range []string{
		`INSERT INTO tenants(id,name) VALUES('t1','t1') ON CONFLICT DO NOTHING`,
		`INSERT INTO projects(id,tenant_id,name) VALUES('P16','t1','P16')`,
		`INSERT INTO asset_devices(id,project_id,display_name,lifecycle,asset_code) VALUES('A16','P16','Crane 16','PLANNED','A-16')`,
		`INSERT INTO devices(id,project_id,source_mode,asset_device_id) VALUES('SIM-16','P16','SIMULATION','A16')`,
		`INSERT INTO alarms(message_id,device_id,observed_at,payload_json) VALUES('m16','SIM-16',now(),'{"code":"OLD_ALARM"}')`,
		`INSERT INTO onboarding_source_rows(id,project_id,asset_id,source_filename,source_sha256,source_sheet,source_row,source_index,row_kind,group_name,item_name,raw,proposed)
VALUES('SR16','P16','A16','s.xlsx',repeat('d',64),'S1',1,1,'OPERATION','G','M','{}','{}')`,
		`INSERT INTO telemetry_points(id,asset_id,point_code,name,mechanism,address_kind,raw_data_type,derived_type,unit,acquisition_source,confirmation_status,quality,source_row_id)
VALUES('TP16','A16','P16','P','G','WORD','INT','EDGE_COUNT','count','PLC','UNCONFIRMED','UNVERIFIED','SR16')`,
		`INSERT INTO meter_definitions(id,asset_id,point_id,meter_code,metric,meter_kind,unit,scope,formula,status)
VALUES('MD16','A16','TP16','p16.cycles','cycles','CUMULATIVE','count','ASSET','raw','PENDING_REVIEW')`,
		`INSERT INTO meter_states(meter_id,source_mode,runtime_device_id,last_raw_value,accumulated,trust_state,pending_since,pending_first_raw,pending_last_raw)
VALUES('MD16','SIMULATION','SIM-16',100,100,'DECREASE_PENDING',now(),80,85)`,
		`INSERT INTO maintenance_rules(id,asset_id,rule_code,name,rule_kind,rule_type,interval_days,basis,created_by,test_only)
VALUES('R16-A','A16','R-A','Rule A','MAINTENANCE','TIME_BASED',30,'b','u',true),
      ('R16-B','A16','R-B','Rule B','MAINTENANCE','TIME_BASED',30,'b','u',true)`,
		`INSERT INTO maintenance_work_orders(id,code,project_id,asset_id,source_mode,rule_id,cycle_no,wo_type,status,title,created_by,assigned_to,completed_at,completed_by,result,basis)
VALUES('WO16-DONE','WO-16-1','P16','A16','SIMULATION','R16-A',1,'PREVENTIVE','COMPLETED','Done','u','tech',now(),'tech','DONE','completed'),
      ('WO16-ND','WO-16-2','P16','A16','SIMULATION','R16-B',1,'PREVENTIVE','COMPLETED','NotDone','u','tech',now(),'tech','NOT_DONE','parts missing')`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed16 %s: %v", stmt, err)
		}
	}

	if err := goose.UpToContext(ctx, db, ".", 19); err != nil {
		t.Fatalf("16 -> 19 on populated data: %v", err)
	}

	// 1. Old V1 alarm preserved; old UNCONFIRMED point & DECREASE_PENDING meter trust NOT auto-upgraded!
	var alarmCnt int
	var trustSt, confSt string
	if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM alarms WHERE message_id='m16'), (SELECT trust_state FROM meter_states WHERE meter_id='MD16'), (SELECT confirmation_status FROM telemetry_points WHERE id='TP16')`).Scan(&alarmCnt, &trustSt, &confSt); err != nil {
		t.Fatal(err)
	}
	if alarmCnt != 1 || trustSt != "DECREASE_PENDING" || confSt != "UNCONFIRMED" {
		t.Fatalf("post-19 preservation failed: alarm=%d trust=%s conf=%s", alarmCnt, trustSt, confSt)
	}

	// 2. Old DONE order satisfies obligation; old NOT_DONE order stays satisfies_obligation=false and allows rework!
	var doneSat, ndSat bool
	var doneObl, ndObl int
	_ = db.QueryRowContext(ctx, `SELECT satisfies_obligation FROM maintenance_work_orders WHERE id='WO16-DONE'`).Scan(&doneSat)
	_ = db.QueryRowContext(ctx, `SELECT satisfies_obligation FROM maintenance_work_orders WHERE id='WO16-ND'`).Scan(&ndSat)
	_ = db.QueryRowContext(ctx, `SELECT count(*) FROM maintenance_obligations WHERE rule_id='R16-A' AND status='SATISFIED'`).Scan(&doneObl)
	_ = db.QueryRowContext(ctx, `SELECT count(*) FROM maintenance_obligations WHERE rule_id='R16-B' AND status='SATISFIED'`).Scan(&ndObl)
	if !doneSat || ndSat || doneObl != 1 || ndObl != 0 {
		t.Fatalf("obligation migration mismatch: doneSat=%v ndSat=%v doneObl=%d ndObl=%d", doneSat, ndSat, doneObl, ndObl)
	}

	// 3. Rework work order on R16-B cycle 1 is now allowed by the new partial unique index!
	if _, err := db.ExecContext(ctx, `INSERT INTO maintenance_work_orders(id,code,project_id,asset_id,source_mode,rule_id,cycle_no,wo_type,status,title,created_by)
VALUES('WO16-REWORK','WO-16-3','P16','A16','SIMULATION','R16-B',1,'PREVENTIVE','OPEN','Rework','u')`); err != nil {
		t.Fatalf("rework after migrated NOT_DONE blocked: %v", err)
	}

	// 4. Forward-only Down from 19 refused cleanly.
	if err := goose.DownContext(ctx, db, "."); err == nil {
		t.Fatal("00019 down must refuse")
	}
	if v := currentVersion(t, db); v != 19 {
		t.Fatalf("version after refused down = %d, want 19", v)
	}
}
