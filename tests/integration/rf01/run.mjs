// Isolated full-stack R-F01 verifier (T03, T06, T07/T08/T09/T10, T12, T13).
// Spins up ephemeral loopback-only Docker containers (postgres:17.8-alpine + eclipse-mosquitto:2.0.23)
// with temporary PKI/CRL generated in os.tmpdir(), executes the Go integration suite, and tears
// everything down cleanly. Never touches production databases, production certs, or dev compose.
import { spawnSync } from 'node:child_process';
import { chmodSync, existsSync, mkdtempSync, rmSync } from 'node:fs';
import { createServer } from 'node:net';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';

async function freePort() {
  const srv = createServer();
  await new Promise((r) => srv.listen(0, '127.0.0.1', r));
  const p = srv.address().port;
  await new Promise((r) => srv.close(r));
  return p;
}

const win = process.platform === 'win32';
const localGo = existsSync('tools/.cache/go/bin/go.exe');
const go = localGo ? resolve('tools/.cache/go/bin/go.exe') : 'go';
const docker = win && existsSync('C:/Program Files/Docker/Docker/resources/bin/docker.exe')
  ? 'C:/Program Files/Docker/Docker/resources/bin/docker.exe'
  : 'docker';
const env = localGo
  ? {
      ...process.env,
      GOCACHE: resolve('tools/.cache/gobuild'),
      GOMODCACHE: resolve('tools/.cache/gomod'),
      GOPATH: resolve('tools/.cache/gopath'),
    }
  : { ...process.env };

function run(cmd, args, extraEnv = {}) {
  const r = spawnSync(cmd, args, { stdio: 'inherit', env: { ...env, ...extraEnv } });
  if (r.error) throw r.error;
  if (r.status !== 0) throw new Error(`${cmd} ${args.join(' ')} exited ${r.status}`);
}

const workDir = mkdtempSync(join(tmpdir(), 'rf01-iso-'));
if (!win) chmodSync(workDir, 0o755);
const pgName = 'rf01-fullstack-pg';
const mqName = 'rf01-fullstack-mq';
const pgPort = Number(process.env.RF01_PG_PORT) || (await freePort());
const mqPort = Number(process.env.RF01_MQ_PORT) || (await freePort());
// Target Mosquitto image aligned with deploy/compose/docker-compose.prod.yml:69.
const mosquittoImage = process.env.RF01_MOSQUITTO_IMAGE || 'eclipse-mosquitto:2.0.23@sha256:6a332cc7a8dbe011cbc076180cbb76b37c6f0f55809682ea08e7980ef0112ad9';

try {
  // 1. Generate ephemeral isolated CA, certs, CRL, and ACLv2 in os.tmpdir() (outside repo)
  run(go, ['run', './tests/integration/rf01/setup', '--out', workDir]);

  // 2. Start isolated PostgreSQL 17.8 & Mosquitto 2.0.23 (exact prod digest) on loopback-only ports
  spawnSync(docker, ['rm', '-f', pgName, mqName], { stdio: 'ignore' });
  run(docker, [
    'run', '-d', '--name', pgName,
    '-e', 'POSTGRES_USER=crane_iso',
    '-e', 'POSTGRES_PASSWORD=iso_test_only_pw',
    '-e', 'POSTGRES_DB=crane_iso',
    '-p', `127.0.0.1:${pgPort}:5432`,
    'postgres:17.8-alpine',
  ]);
  run(docker, [
    'run', '-d', '--name', mqName,
    '-p', `127.0.0.1:${mqPort}:8883`,
    '-v', `${resolve('deploy/mosquitto/mosquitto.isolated-v2.conf')}:/mosquitto/config/mosquitto.conf:ro`,
    '-v', `${join(workDir, 'certs')}:/mosquitto/certs:ro`,
    '-v', `${join(workDir, 'acl')}:/mosquitto/acl:ro`,
    mosquittoImage,
  ]);

  // Wait for PG readiness and verify durability settings (fsync=on, synchronous_commit=on)
  let pgDurOut = '';
  for (let i = 0; i < 60; i++) {
    const r = spawnSync(docker, ['exec', pgName, 'psql', '-U', 'crane_iso', '-d', 'crane_iso', '-At', '-c', 'SHOW fsync; SHOW synchronous_commit;'], { encoding: 'utf8' });
    if (r.status === 0 && r.stdout.trim()) {
      pgDurOut = r.stdout.trim().replace(/\r?\n/g, ',');
      break;
    }
    Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 300);
  }
  console.log('RF01_MOSQUITTO_IMAGE=' + mosquittoImage);
  console.log('RF01_PG_DURABILITY=' + pgDurOut);
  if (pgDurOut !== 'on,on') {
    throw new Error('PostgreSQL durability settings not on,on: ' + pgDurOut);
  }
  Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 800);

  // 3. Execute real-stack Go integration suite (including R-F03 real compiled binaries + app.startRuntime)
  run(go, ['test', '-v', '-count=1', '-timeout=300s', './services/cloud-api/internal/app', '-run', 'TestT03|TestT06|TestT13|TestG02|TestG03|TestRF03'], {
    RF01_BROKER_URL: `tls://127.0.0.1:${mqPort}`,
    RF01_CERTS_DIR: join(workDir, 'certs'),
    RF01_ROGUE_DIR: join(workDir, 'rogue'),
    RF01_PG_CONTAINER: pgName,
    A1_TEST_DATABASE_URL: `postgres://crane_iso:iso_test_only_pw@127.0.0.1:${pgPort}/crane_iso?sslmode=disable`,
  });
} finally {
  spawnSync(docker, ['rm', '-f', pgName, mqName], { stdio: 'ignore' });
  rmSync(workDir, { recursive: true, force: true });
}
