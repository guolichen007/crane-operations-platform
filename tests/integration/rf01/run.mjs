// Isolated full-stack R-F01 verifier (T03, T06, T07/T08/T09/T10, T12, T13).
// Spins up ephemeral loopback-only Docker containers (postgres:17.8-alpine + eclipse-mosquitto:2.0.22)
// with temporary PKI/CRL generated in os.tmpdir(), executes the Go integration suite, and tears
// everything down cleanly. Never touches production databases, production certs, or dev compose.
import { spawnSync } from 'node:child_process';
import { existsSync, mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';

const win = process.platform === 'win32';
const go = existsSync('tools/.cache/go/bin/go.exe') ? resolve('tools/.cache/go/bin/go.exe') : 'go';
const docker = win && existsSync('C:/Program Files/Docker/Docker/resources/bin/docker.exe')
  ? 'C:/Program Files/Docker/Docker/resources/bin/docker.exe'
  : 'docker';
const env = {
  ...process.env,
  GOCACHE: resolve('tools/.cache/gobuild'),
  GOMODCACHE: resolve('tools/.cache/gomod'),
  GOPATH: resolve('tools/.cache/gopath'),
};

function run(cmd, args, extraEnv = {}) {
  const r = spawnSync(cmd, args, { stdio: 'inherit', env: { ...env, ...extraEnv } });
  if (r.error) throw r.error;
  if (r.status !== 0) throw new Error(`${cmd} ${args.join(' ')} exited ${r.status}`);
}

const workDir = mkdtempSync(join(tmpdir(), 'rf01-iso-'));
const pgName = 'rf01-fullstack-pg';
const mqName = 'rf01-fullstack-mq';
const pgPort = 15433;
const mqPort = 18883;

try {
  // 1. Generate ephemeral isolated CA, certs, CRL, and ACLv2 in os.tmpdir() (outside repo)
  run(go, ['run', './tests/integration/rf01/setup', '--out', workDir]);

  // 2. Start isolated PostgreSQL 17.8 & Mosquitto 2.0.22 on loopback-only ports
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
    'eclipse-mosquitto:2.0.22',
  ]);

  // Wait for PG readiness
  for (let i = 0; i < 40; i++) {
    const r = spawnSync(docker, ['exec', pgName, 'pg_isready', '-U', 'crane_iso', '-d', 'crane_iso'], { stdio: 'ignore' });
    if (r.status === 0) break;
    Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 300);
  }
  Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 800);

  // 3. Execute real-stack Go integration suite
  run(go, ['test', '-v', '-count=1', '-timeout=120s', './services/cloud-api/internal/app', '-run', 'TestT03|TestT06|TestT13'], {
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
