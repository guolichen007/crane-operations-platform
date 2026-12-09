// Real-stack R-F02 Q1.1 Playwright E2E runner:
// - Real built @crane/web-console (VITE_DATA_MODE=api, VITE_AUTH_MODE=oidc)
// - Real isolated Docker PostgreSQL 17.8 (fsync=on, synchronous_commit=on)
// - Real isolated Docker Mosquitto 2.0.23@sha256:6a332cc... (exact target prod digest, mTLS+CRL+ACLv2)
// - Real cloud-api OIDC BFF + HTTP API + MQTT runtimeLoop + real Go realagent + synthsource HTTP V1.2
// - Real Chromium browser via Playwright executing E01..E05 with UI + PostgreSQL readback assertions.
import { spawn, spawnSync } from 'node:child_process';
import { createServer } from 'node:net';
import { mkdtempSync, readFileSync, rmSync, existsSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';

const ROOT = resolve(process.cwd());
const GO = existsSync(join(ROOT, 'tools/.cache/go/bin/go.exe'))
  ? join(ROOT, 'tools/.cache/go/bin/go.exe')
  : 'go';
const DOCKER =
  process.platform === 'win32' && existsSync('C:/Program Files/Docker/Docker/resources/bin/docker.exe')
    ? 'C:/Program Files/Docker/Docker/resources/bin/docker.exe'
    : 'docker';
const MOSQUITTO_IMAGE =
  process.env.RF01_MOSQUITTO_IMAGE ||
  'eclipse-mosquitto:2.0.23@sha256:6a332cc7a8dbe011cbc076180cbb76b37c6f0f55809682ea08e7980ef0112ad9';

const goEnv = {
  ...process.env,
  GOCACHE: join(ROOT, 'tools/.cache/gobuild'),
  GOMODCACHE: join(ROOT, 'tools/.cache/gomod'),
  GOPATH: join(ROOT, 'tools/.cache/gopath'),
};

function runSync(cmd, args, opts = {}) {
  const res = spawnSync(cmd, args, {
    cwd: ROOT,
    env: opts.env || goEnv,
    encoding: 'utf8',
    stdio: opts.capture ? 'pipe' : 'inherit',
  });
  if (res.error || res.status !== 0) {
    throw new Error(
      `Command failed (${res.status ?? res.error?.message}): ${cmd} ${args.join(' ')}\n${res.stderr || ''}`,
    );
  }
  return (res.stdout || '').trim();
}

async function freePort() {
  const srv = createServer();
  await new Promise((r) => srv.listen(0, '127.0.0.1', r));
  const p = srv.address().port;
  await new Promise((r) => srv.close(r));
  return p;
}

async function waitForFile(path, timeoutMs, isDead) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (isDead && isDead()) throw new Error('Go harness process exited before becoming ready');
    if (existsSync(path)) {
      const txt = readFileSync(path, 'utf8').trim();
      if (txt.startsWith('{') && txt.endsWith('}')) return JSON.parse(txt);
    }
    await new Promise((r) => setTimeout(r, 250));
  }
  throw new Error(`Timed out waiting for ready file: ${path}`);
}

const npmCli =
  process.platform === 'win32'
    ? [process.execPath, [join(dirname(process.execPath), 'node_modules/npm/bin/npm-cli.js')]]
    : ['npm', []];

const workDir = mkdtempSync(join(tmpdir(), 'rf01-e2e-'));
const readyFile = join(workDir, 'ready.json');

const suffix = `${process.pid}-${Date.now().toString(36)}`;
const pgName = `rf01-e2e-pg-${suffix}`;
const mosqName = `rf01-e2e-mosq-${suffix}`;
let harnessProc = null;
let readyCfg = null;

try {
  // 1. Build real web-console bundle in production API + OIDC mode.
  console.log('RF01_E2E_STEP=BUILD_WEB_CONSOLE');
  runSync(npmCli[0], [...npmCli[1], 'run', 'build', '--workspace', '@crane/web-console'], {
    env: { ...process.env, VITE_DATA_MODE: 'api', VITE_AUTH_MODE: 'oidc' },
  });
  const distDir = join(ROOT, 'apps/web-console/dist');
  if (!existsSync(join(distDir, 'index.html'))) {
    throw new Error(`Built web-console dist missing: ${distDir}`);
  }

  // 2. Generate ephemeral mTLS PKI + CRL + ACLv2 via existing rf01/setup tool.
  console.log('RF01_E2E_STEP=GEN_CERTS');
  runSync(GO, ['run', './tests/integration/rf01/setup', '--out', workDir]);
  const certsDir = join(workDir, 'certs');

  // 3. Start isolated PG 17.8 (fsync=on, synchronous_commit=on) + exact target Mosquitto 2.0.23.
  const [pgPort, mqttPort] = await Promise.all([freePort(), freePort()]);
  console.log(`RF01_E2E_STEP=START_CONTAINERS pg=${pgPort} mqtt=${mqttPort} mosquitto=${MOSQUITTO_IMAGE}`);
  runSync(DOCKER, [
    'run', '-d', '--name', pgName,
    '-p', `127.0.0.1:${pgPort}:5432`,
    '-e', 'POSTGRES_USER=crane',
    '-e', 'POSTGRES_PASSWORD=crane_test',
    '-e', 'POSTGRES_DB=crane_test',
    'postgres:17.8-alpine',
  ], { capture: true });

  runSync(DOCKER, [
    'run', '-d', '--name', mosqName,
    '-p', `127.0.0.1:${mqttPort}:8883`,
    '-v', `${resolve('deploy/mosquitto/mosquitto.isolated-v2.conf')}:/mosquitto/config/mosquitto.conf:ro`,
    '-v', `${certsDir}:/mosquitto/certs:ro`,
    '-v', `${join(workDir, 'acl')}:/mosquitto/acl:ro`,
    MOSQUITTO_IMAGE,
  ], { capture: true });

  for (let i = 0; i < 40; i++) {
    const r = spawnSync(DOCKER, ['exec', pgName, 'pg_isready', '-U', 'crane', '-d', 'crane_test'], { encoding: 'utf8' });
    if (r.status === 0) break;
    await new Promise((res) => setTimeout(res, 250));
  }
  const pgDur = runSync(
    DOCKER,
    ['exec', pgName, 'psql', '-U', 'crane', '-d', 'crane_test', '-At', '-c', "SELECT current_setting('fsync') || ',' || current_setting('synchronous_commit');"],
    { capture: true },
  );
  if (pgDur !== 'on,on') throw new Error(`Expected PG fsync,synchronous_commit=on,on, got ${pgDur}`);
  console.log(`RF01_E2E_PG_DURABILITY=${pgDur}`);

  // 4. Launch real cloud-api + OIDC BFF + MQTT runtime + realagent + synthsource harness.
  console.log('RF01_E2E_STEP=START_GO_HARNESS');
  harnessProc = spawn(
    GO,
    ['test', '-tags=rf01e2e', '-v', '-count=1', '-timeout=5m', '-run', '^TestRF01RealBrowserE2EHarness$', './services/cloud-api/internal/app'],
    {
      cwd: ROOT,
      env: {
        ...goEnv,
        RF01_BROKER_URL: `tls://127.0.0.1:${mqttPort}`,
        RF01_CERTS_DIR: certsDir,
        A1_TEST_DATABASE_URL: `postgres://crane:crane_test@127.0.0.1:${pgPort}/crane_test?sslmode=disable`,
        RF01_WEB_DIST_DIR: distDir,
        RF01_E2E_READY_FILE: readyFile,
      },
      stdio: 'inherit',
    },
  );
  let harnessExited = false;
  harnessProc.on('exit', (code) => {
    harnessExited = true;
    if (code && !readyCfg) {
      console.error(`RF01 E2E Go harness exited early with code ${code}`);
    }
  });

  readyCfg = await waitForFile(readyFile, 90000, () => harnessExited);
  console.log(`RF01_E2E_HARNESS_READY webOrigin=${readyCfg.webOrigin} ctrlOrigin=${readyCfg.ctrlOrigin}`);

  // 5. Run Playwright E01..E05 against the live real stack!
  console.log('RF01_E2E_STEP=RUN_PLAYWRIGHT');
  runSync(
    npmCli[0],
    [...npmCli[1], 'exec', '--', 'playwright', 'test', '--config', 'playwright.rf01.config.ts'],
    {
      env: {
        ...process.env,
        RF01_WEB_ORIGIN: readyCfg.webOrigin,
        RF01_E2E_READY_FILE: readyFile,
      },
    },
  );
  console.log('RF01_REAL_BROWSER_E2E=PASS SCENARIOS=E01,E02,E03,E04,E05');
} finally {
  if (readyCfg?.ctrlOrigin) {
    try {
      await fetch(`${readyCfg.ctrlOrigin}/ctrl/shutdown`, { method: 'POST' });
    } catch {}
  }
  if (harnessProc) {
    await new Promise((resolveExit) => {
      const timer = setTimeout(() => {
        try { harnessProc.kill(); } catch {}
        resolveExit();
      }, 5000);
      harnessProc.once('exit', () => {
        clearTimeout(timer);
        resolveExit();
      });
    });
  }
  for (const name of [pgName, mosqName]) {
    spawnSync(DOCKER, ['rm', '-f', name], { stdio: 'ignore' });
  }
  try {
    rmSync(workDir, { recursive: true, force: true });
  } catch {}
}
