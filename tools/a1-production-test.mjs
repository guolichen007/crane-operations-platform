// Real Keycloak + production BFF/Web + mTLS MQTT, all on an isolated anonymous Compose project.
import { spawnSync } from 'node:child_process';
import { createServer } from 'node:net';
import { mkdirSync, writeFileSync, existsSync, readFileSync, readdirSync, chmodSync } from 'node:fs';
import { resolve, dirname, join } from 'node:path';
import { productionProject } from './production-contract.mjs';
import assert from 'node:assert/strict';
import { fixtureIngress, createFixtureNetwork } from './production-topology.mjs';
const docker = process.platform === 'win32' ? 'C:/Program Files/Docker/Docker/resources/bin/docker.exe' : 'docker';
const go = existsSync('tools/.cache/go/bin/go.exe') ? resolve('tools/.cache/go/bin/go.exe') : 'go';
const directory = resolve(`deploy/compose/runtime/a1-production-${process.pid}`); mkdirSync(directory, { recursive: true, mode: 0o700 });
const env = { ...process.env, GOCACHE: resolve('tools/.cache/gobuild'), GOMODCACHE: resolve('tools/.cache/gomod'), GOPATH: resolve('tools/.cache/gopath') };
function run(command, args, extra = {}, capture = false) { const result = spawnSync(command, args, { env: { ...env, ...extra }, encoding: 'utf8', stdio: capture ? 'pipe' : 'inherit' }); if (result.error || result.status) { const step = `${command} ${args.filter(a => !/password|secret/i.test(a)).slice(0, 8).join(' ')}`; if (process.env.GITHUB_ACTIONS) console.log(`::error title=A1/B4 fixture step failed::${step.replace(/[\r\n%]/g, ' ')} (exit ${result.status ?? result.error?.code})`); throw Error('A1 production fixture command failed: ' + step); } return result.stdout || ''; }
async function port() { const server = createServer(); await new Promise(resolve => server.listen(0, '127.0.0.1', resolve)); const selected = server.address().port; await new Promise(resolve => server.close(resolve)); return selected; }
const [webPort, directWebPort, directAuthPort, httpPort] = await Promise.all([port(), port(), port(), port()]);
run(go, ['run', './tests/integration/a1fixture', '--out', directory]);
run(go, ['build', '-trimpath', '-o', join(directory, 'a1-fixture'), './tests/integration/a1fixture'], { GOOS: 'linux', GOARCH: 'amd64', CGO_ENABLED: '0' });
const webOrigin = `https://crane.test:${webPort}`, authOrigin = webOrigin;
const configuration = {
  CRANE_CLOUD_IMAGE: process.env.A1_CLOUD_IMAGE || 'crane-a1-cloud:local', CRANE_WEB_IMAGE: process.env.A1_WEB_IMAGE || 'crane-a1-web:local',
  CRANE_PUBLIC_URL: webOrigin, CRANE_AUTH_URL: authOrigin, CRANE_WEB_PORT: directWebPort, CRANE_AUTH_PORT: directAuthPort,
  CRANE_PROXY_CIDRS: '172.16.0.0/12,192.168.0.0/16', CRANE_SECRET_DIR: join(directory, 'secrets').replaceAll('\\', '/'),
  CRANE_MQTT_DIR: directory.replaceAll('\\', '/'), CRANE_MQTT_ACL: join(directory, 'acl').replaceAll('\\', '/'),
  CRANE_INVENTORY_FILE: join(directory, 'inventory.json').replaceAll('\\', '/'), CRANE_FLEET_FILE: join(directory, 'fleet.json').replaceAll('\\', '/'),
  A1_PROD_FIXTURE_DIR: directory.replaceAll('\\', '/'), A1_WEB_PORT: webPort, A1_HTTP_PORT: httpPort,
};
const envFile = join(directory, '.env');
writeFileSync(join(directory, 'mosquitto.conf'), readFileSync('deploy/mosquitto/mosquitto.prod.conf', 'utf8').replaceAll('/mosquitto/certs', '/fixture/broker').replace('/mosquitto/acl', '/fixture/acl'));
const httpWebroot = join(directory, 'http-webroot/.well-known/acme-challenge');
mkdirSync(httpWebroot, { recursive: true, mode: 0o755 });
writeFileSync(join(httpWebroot, 'fixture-http01'), 'fixture-http01', { mode: 0o644 });
const recoveryDir = join(directory, 'recovery');
mkdirSync(recoveryDir, { recursive: true, mode: 0o755 });
writeFileSync(join(recoveryDir, 'external-revocations.json'), JSON.stringify({ schemaVersion: 1, revoked: {} }, null, 2) + '\n', { mode: 0o644 });
writeFileSync(join(directory, 'ingress.conf'), fixtureIngress(webPort, httpPort));
const fixtureProject = `crane-a1-prod-${process.pid}`;
if (fixtureProject === productionProject) throw Error('Anonymous fixture must not use the production project');
// The schema every freshly migrated database has: the highest shipped migration (never a literal).
const LATEST_SCHEMA = Math.max(...readdirSync('deploy/postgres/migrations').map((f) => /^(\d{5})_.*\.sql$/.exec(f)?.[1]).filter(Boolean).map(Number));
const compose = ['compose', '--project-name', fixtureProject, '--env-file', envFile, '-f', 'deploy/compose/docker-compose.prod.yml', '-f', 'tests/integration/a1-production/compose.yml'];
let ownedNetwork;
const holders = [];
function serviceIP(service) {
  const id = run(docker, [...compose, 'ps', '-q', service], {}, true).trim();
  return JSON.parse(run(docker, ['inspect', '--format', '{{json .NetworkSettings.Networks}}', id], {}, true))[ownedNetwork.name].IPAddress;
}
function recreateDifferentIP(service) {
  const previous = serviceIP(service);
  run(docker, [...compose, 'rm', '--stop', '--force', service]);
  const image = JSON.parse(readFileSync('deploy/production/images.json', 'utf8')).base_images.alpine_runtime;
  // Consume an allocation before recreate; require the observed new IP to differ below.
  // Do not request --ip on Docker's automatically allocated test subnet.
  const holder = run(docker, ['run', '-d', '--network', ownedNetwork.name, image, 'sleep', '600'], {}, true).trim();
  assert.match(holder, /^[a-f0-9]{64}$/); holders.push(holder);
  run(docker, [...compose, 'up', '-d', '--no-deps', '--wait', '--wait-timeout', '180', service]);
  assert.notEqual(serviceIP(service), previous);
}
try {
  ownedNetwork = createFixtureNetwork(args => run(docker, args, {}, true));
  configuration.CRANE_FRONTEND_NETWORK = ownedNetwork.name;
  writeFileSync(envFile, Object.entries(configuration).map(([key, value]) => `${key}=${value}`).join('\n') + '\n', { mode: 0o600 }); chmodSync(envFile, 0o600);
  run(docker, [...compose, 'config', '--quiet']);
  run(docker, [...compose, 'run', '--rm', '--no-deps', 'fixture-init']);
  run(docker, [...compose, 'run', '--rm', '--no-deps', 'ingress', 'nginx', '-t', '-c', '/fixture/ingress.conf']);
  run(docker, [...compose, 'up', '-d', '--no-deps', 'ingress']);
  console.log('PRODUCTION_INGRESS_START_WITHOUT_UPSTREAMS=PASS');
  run(docker, [...compose, 'up', '-d', '--wait', '--wait-timeout', '300', 'postgres', 'keycloak', 'mosquitto', 'ingress']);
  run(docker, [...compose, 'run', '--rm', '--no-deps', 'provisioner']);
  run(docker, [...compose, 'run', '--rm', '--no-deps', 'provisioner']); // Repeat must be safe and retain exact client secret.
  // P1: deployment mode on an EXISTING realm — only crane-account-service is converged; realm,
  // crane-bff, required actions, users and credentials are digested before/after and must be unchanged.
  const accountOnly = run(docker, [...compose, 'run', '--rm', '--no-deps', '--entrypoint', 'provision-keycloak', '-e', 'KEYCLOAK_ADMIN_URL=http://keycloak:8080',
    '-e', 'KEYCLOAK_BOOTSTRAP_PASSWORD_FILE=/fixture/secrets/keycloak_bootstrap_password', '-e', 'ACCOUNT_SERVICE_SECRET_FILE=/fixture/secrets/account_service_secret',
    'provisioner', '--account-service-only'], {}, true);
  process.stdout.write(accountOnly);
  for (const k of ['realm', 'client:crane-bff', 'required-actions', 'users+credentials']) assert.match(accountOnly, new RegExp('UNCHANGED ' + k.replace('+', '\\+') + ' '));
  assert.match(accountOnly, /realm, crane-bff, users and policies unchanged/);
  console.log('P1_ACCOUNT_SERVICE_ONLY_PROVISION=PASS PROTECTED_CONFIG=UNCHANGED');
  // P1: the restricted crane-account-service is proven least-privilege against the real realm.
  const probeOut = run(docker, [...compose, 'run', '--rm', '--no-deps', 'fixture-tool', '--operation', 'probe-account-service'], {}, true);
  process.stdout.write(probeOut);
  assert.match(probeOut, /P1_ACCOUNT_SERVICE_LEAST_PRIVILEGE=PASS/);
  assert.doesNotMatch(probeOut, /ACCOUNT_SERVICE_PROBE FAIL/);
  run(docker, [...compose, 'run', '--rm', '--no-deps', 'fixture-tool', '--operation', 'probe-discovery']);
  run(docker, [...compose, 'run', '--rm', '--no-deps', 'fixture-tool', '--operation', 'probe-http01']);
  console.log('PRODUCTION_HTTP01_WEBROOT=PASS HTTP_REDIRECT=PASS HTTPS_ROUTES=UNCHANGED');
  run(docker, [...compose, 'run', '--rm', '--no-deps', 'fixture-tool', '--operation', 'probe-callback-unavailable']);
  recreateDifferentIP('keycloak');
  run(docker, [...compose, 'run', '--rm', '--no-deps', 'fixture-tool', '--operation', 'probe-discovery']);
  run(docker, [...compose, 'up', '-d', '--wait', '--wait-timeout', '180', 'cloud-api', 'web-console']);
  run(docker, [...compose, 'run', '--rm', '--no-deps', 'fixture-tool', '--operation', 'seed']);
  // P1: b4-admin becomes a managed system_admin through the production host recovery path.
  run(docker, [...compose, 'run', '--rm', '--no-deps', 'fixture-tool', '--operation', 'seed-personnel']);
  run(docker, [...compose, 'run', '--rm', '--no-deps', 'fixture-tool', '--operation', 'probe-topology']);
  recreateDifferentIP('web-console');
  run(docker, [...compose, 'run', '--rm', '--no-deps', 'fixture-tool', '--operation', 'probe-topology']);
  const accessLog = run(docker, [...compose, 'exec', '-T', 'ingress', 'cat', '/var/log/nginx/crane-access.log'], {}, true);
  assert.doesNotMatch(accessLog, /fixture-oidc-marker|\/auth\/callback/);
  assert.doesNotMatch(run(docker, [...compose, 'logs', '--no-color', 'ingress'], {}, true), /fixture-oidc-marker/);
  console.log('PRODUCTION_INGRESS_TOPOLOGY=PASS TEMPLATE=PRODUCTION RECREATE_CHANGED_IP=2 CALLBACK_LOG=REDACTED');
  const state = run(docker, [...compose, 'ps', '--services'], {}, true).trim().split('\n');
  if (state.some(name => /simulator|remote|pointcloud/.test(name))) throw Error('Unexpected production fixture service');
  const npm = process.platform === 'win32' ? [process.execPath, [join(dirname(process.execPath), 'node_modules/npm/bin/npm-cli.js'), 'exec', '--', 'playwright', 'test', '--config', 'playwright.auth.config.ts']] : ['npx', ['playwright', 'test', '--config', 'playwright.auth.config.ts']];
  run(npm[0], npm[1], { A1_WEB_ORIGIN: webOrigin, A1_AUTH_ORIGIN: authOrigin, A1_BROWSER_PASSWORD_FILE: join(directory, 'secrets/browser_test_password') });
  if (process.env.B4_BUSINESS === '1') {
    // B4 real-Keycloak browser business acceptance (asset/equipment CRUD, RBAC,
    // CSRF, 1280 visual) on the same isolated environment. The fixture seed
    // always provisions the B4 identities, so this never touches production.
    const b4Args = [...npm[1]];
    b4Args[b4Args.indexOf('--config') + 1] = 'playwright.b4.config.ts';
    // Pin the run id so the DB verifier can locate this run's run-unique codes.
    const b4RunId = Math.random().toString(16).slice(2, 10).toUpperCase().padEnd(8, '0');
    const b4Env = { A1_WEB_ORIGIN: webOrigin, A1_AUTH_ORIGIN: authOrigin, A1_BROWSER_PASSWORD_FILE: join(directory, 'secrets/browser_test_password'), B4_RUN_ID: b4RunId };
    // R6-BIZ-R1 F-02: (1) the freshly migrated directory is empty — prove the UI/API refusal first;
    // (2) initialize MOTOR/PLC with the production equipment-types binary from the candidate image
    //     (read-only plan → apply bound to the plan digest → verify), keeping its JSON records;
    // (3) run the rest of the B4 suite on the initialized directory.
    const r6Dir = resolve('test-results-r6'); mkdirSync(r6Dir, { recursive: true });
    run(npm[0], [...b4Args, '--grep', '@r6-empty-types'], b4Env);
    const typesTool = [...compose, 'run', '--rm', '--no-deps', '--entrypoint', 'equipment-types', '-e', 'DATABASE_URL=postgres://crane_app@postgres:5432/crane_app?sslmode=disable', '-e', 'DATABASE_PASSWORD_FILE=/fixture/secrets/app_db_password', 'fixture-tool'];
    const planOut = run(docker, [...typesTool, 'plan', '--types', 'MOTOR,PLC'], {}, true);
    const plan = JSON.parse(planOut).plan;
    assert.deepEqual(plan.toCreate, ['MOTOR', 'PLC']);
    assert.equal(plan.target.database, 'crane_app'); assert.equal(plan.target.role, 'crane_app'); assert.equal(plan.target.schemaVersion, LATEST_SCHEMA);
    const applyOut = run(docker, [...typesTool, 'apply', '--types', 'MOTOR,PLC', '--approve', plan.digest, '--actor', 'b4-fixture-operator'], {}, true);
    assert.equal(JSON.parse(applyOut).record.result, 'success');
    // The approved digest is single-use: re-presenting it after the apply is refused (exit 1).
    const stale = spawnSync(docker, [...typesTool, 'apply', '--types', 'MOTOR,PLC', '--approve', plan.digest, '--actor', 'b4-fixture-operator'], { env, encoding: 'utf8' });
    assert.equal(stale.status, 1);
    const verifyOut = run(docker, [...typesTool, 'verify', '--types', 'MOTOR,PLC', '--expect-installable', '2'], {}, true);
    assert.equal(JSON.parse(verifyOut).report.consistent, true);
    const replanOut = run(docker, [...typesTool, 'plan', '--types', 'MOTOR,PLC'], {}, true);
    const reapplyOut = run(docker, [...typesTool, 'apply', '--types', 'MOTOR,PLC', '--approve', JSON.parse(replanOut).plan.digest, '--actor', 'b4-fixture-operator'], {}, true);
    assert.equal(JSON.parse(reapplyOut).record.result, 'noop');
    for (const [name, text] of [['plan', planOut], ['apply', applyOut], ['verify', verifyOut], ['replan', replanOut], ['reapply', reapplyOut]]) {
      assert.doesNotMatch(text, /postgres:\/\/|password/i);
      writeFileSync(join(r6Dir, `equipment-types-${name}.json`), text);
    }
    console.log('R6_EQUIPMENT_TYPES_BOOTSTRAP=PASS CREATED=MOTOR,PLC SECOND_APPLY=noop');
    run(npm[0], [...b4Args, '--grep-invert', '@r6-empty-types|@r9-lhk'], b4Env);
    run(docker, [...compose, 'run', '--rm', '--no-deps', 'fixture-tool', '--operation', 'verify-b4-state', '--b4-run-id', b4RunId]);
    const personnelOut = run(docker, [...compose, 'run', '--rm', '--no-deps', 'fixture-tool', '--operation', 'verify-personnel-state', '--b4-run-id', b4RunId], {}, true);
    process.stdout.write(personnelOut);
    assert.match(personnelOut, /P1_PERSONNEL_DB_STATE=VERIFIED/);
    console.log('P1_PERSONNEL_ACCEPTANCE=PASS KEYCLOAK=REAL BROWSER=REAL WEB_ACCOUNT_CREATE=PASS FIRST_LOGIN_PASSWORD_CHANGE=PASS');
    // R9 B7: first real asset (production onboarding import + SIMULATION runtime + reviewed fixture
    // batches + one test-only threshold rule), then the browser flow, then the PostgreSQL state.
    const lhkSeed = run(docker, [...compose, 'run', '--rm', '--no-deps', 'fixture-tool', '--operation', 'seed-lhk'], {}, true);
    process.stdout.write(lhkSeed);
    assert.match(lhkSeed, /R9_LHK_FIXTURE=READY RAW_ROWS=55 EQUIPMENT=51 OPERATION_ROWS=4 RUNTIME=SIMULATION METERS=57/);
    run(npm[0], [...b4Args, '--grep', '@r9-lhk'], b4Env);
    const lhkState = run(docker, [...compose, 'run', '--rm', '--no-deps', 'fixture-tool', '--operation', 'verify-lhk-state'], {}, true);
    process.stdout.write(lhkState);
    assert.match(lhkState, /R9_LHK_DB_STATE=VERIFIED RAW_ROWS_IMPORTED=55\/55 EQUIPMENT_SOURCE_ROWS=51\/51 OPERATION_RECORDS=4\/4 SIM_REAL_ISOLATION=PASS/);
    console.log('R9_LHK_REAL_BROWSER_E2E=PASS KEYCLOAK=REAL BROWSER=REAL ONBOARDING=PRODUCTION_CODE METERING=SIMULATION WORK_ORDER=COMPLETED NEXT_CYCLE=PASS REAL_HARDWARE=NONE');
    console.log('B4_BUSINESS_ACCEPTANCE=PASS KEYCLOAK=REAL E2E_BROWSER_CRUD=REAL RBAC=REAL DB_STATE=VERIFIED');
  }
  // Backup CLI uses the same isolated project through a generated resolved Compose file; no secrets are emitted.
  const resolvedFile = join(directory, 'resolved.yml'); writeFileSync(resolvedFile, run(docker, [...compose, 'config'], {}, true), { mode: 0o600 });
  const python = process.platform === 'win32' ? 'python' : 'python3';
  const backupRoot = join(directory, 'backups'), sourceSHA = run('git', ['rev-parse', 'HEAD'], {}, true).trim();
  const backupArgs = ['deploy/scripts/backup.py', '--project-name', fixtureProject, '--compose', resolvedFile, '--env-file', envFile, '--docker', docker];
  run(python, [...backupArgs, 'backup', '--root', backupRoot, '--source-sha', sourceSHA]);
  const completed = readdirSync(backupRoot).find(name => name.startsWith('crane-backup-')); if (!completed) throw Error('Missing complete backup set');
  run(python, [...backupArgs, 'drill', '--backup', join(backupRoot, completed)]);
  const evidenceDirectory = resolve('local-private/validation/phase1-a1'); mkdirSync(evidenceDirectory, { recursive: true, mode: 0o700 });
  writeFileSync(join(evidenceDirectory, 'production-integration.json'), JSON.stringify({ status: 'PASS', source_sha: sourceSHA, keycloak: '26.8.1', browser_tests: 3, backup: 'PASS', restore: 'PASS', production_deployed: false }, null, 2), { mode: 0o600 });
  console.log('A1_PRODUCTION_INTEGRATION=PASS KEYCLOAK=REAL E2E_AUTH=PASS BACKUP=PASS RESTORE=PASS');
} finally {
  if (ownedNetwork) {
    try { run(docker, [...compose, 'down', '--volumes', '--remove-orphans']); }
    finally {
      try { for (const id of holders) run(docker, ['rm', '-f', id]); }
      finally { ownedNetwork.remove(); }
    }
  }
}
