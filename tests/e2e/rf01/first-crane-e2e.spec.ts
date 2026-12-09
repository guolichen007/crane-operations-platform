import { test, expect, type Page } from '@playwright/test';
import { readFileSync } from 'node:fs';

interface ReadyConfig {
  webOrigin: string;
  ctrlOrigin: string;
  assetId: string;
  p002AssetId: string;
  runtimeId: string;
  v1DeviceId: string;
  targetAlarmId: string;
  p002AlarmId: string;
  detailWorkOrderId: string;
  detailWorkOrderCo: string;
  ruleCode: string;
  unknownRuleCode: string;
  password: string;
}

const cfg: ReadyConfig = JSON.parse(readFileSync(process.env.RF01_E2E_READY_FILE!, 'utf8'));

async function oidcLogin(page: Page, username: string): Promise<void> {
  await page.goto('/');
  await page.getByRole('link', { name: '账号登录', exact: true }).click();
  await expect(page.locator('#username')).toBeVisible();
  await page.locator('#username').fill(username);
  await page.locator('#password').fill(cfg.password);
  await page.locator('#kc-login').click();
  await expect(page.getByTestId('session-user')).toContainText(username);
}

async function oidcLogout(page: Page): Promise<void> {
  await Promise.all([
    page.waitForURL((u) => u.pathname === '/' && (!u.hash || u.hash === '#/' || u.hash.startsWith('#/assets'))),
    page.getByTestId('production-session').getByRole('button', { name: '退出' }).click(),
  ]);
  await expect(page.getByTestId('brand-login-cover')).toBeVisible();
  await page.waitForLoadState('networkidle');
}

async function ctrlPost(path: string, body?: unknown): Promise<Record<string, unknown>> {
  const res = await fetch(`${cfg.ctrlOrigin}${path}`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: body ? JSON.stringify(body) : undefined,
  });
  expect(res.ok, `ctrl POST ${path} failed: ${res.status}`).toBe(true);
  const text = await res.text();
  return text ? (JSON.parse(text) as Record<string, unknown>) : {};
}

async function ctrlGet<T>(path: string): Promise<T> {
  const res = await fetch(`${cfg.ctrlOrigin}${path}`);
  expect(res.ok, `ctrl GET ${path} failed: ${res.status}`).toBe(true);
  return (await res.json()) as T;
}

async function getSessionCsrf(page: Page): Promise<string> {
  return page.evaluate(async () => {
    const res = await fetch('/auth/session');
    const json = (await res.json()) as { csrfToken: string };
    return json.csrfToken;
  });
}

test('E01 准入/连接/采集/能力分离呈现与诊断域隔离', async ({ page }) => {
  await oidcLogin(page, 'e2e-admin');
  await page.goto(`/#/assets/${cfg.assetId}`);
  const detail = page.getByTestId('asset-detail');
  await expect(detail).toContainText('首台合成桥式起重机');

  await detail.getByTestId('tab-readiness').click();
  const panel = detail.getByTestId('rf01-diagnostics-panel');
  await expect(panel).toBeVisible();

  const dims = panel.getByTestId('rf01-diag-dimensions');
  await expect(dims).toContainText('准入状态');
  await expect(dims).toContainText('只读诊断中');
  await expect(dims).toContainText('连接状态');
  await expect(dims).toContainText('在线');
  await expect(dims).toContainText('源采集错误 0');

  const caps = panel.getByTestId('rf01-diag-capabilities');
  await expect(caps).toContainText('C4:ALARM:default');
  await expect(caps).toContainText('已投用');

  const obs = panel.getByTestId('rf01-diag-observations');
  await expect(obs.locator('[data-signal="position.x"]')).toContainText('12.34');
  await expect(obs.locator('[data-signal="position.x"]')).toContainText('有效 · 新鲜');

  // Verify REAL diagnostics are isolated from formal operations summary (real.connected stays 0!).
  const summary = await page.evaluate(async () => {
    const res = await fetch('/api/v1/operations/summary');
    return { status: res.status, body: await res.json() };
  });
  expect(summary.status).toBe(200);
  expect(summary.body.scope.authorizedProjects).toBe(1);
  expect(summary.body.metrics.real.connected).toBe(0);
});

test('E02 真实源变化更新、缺轴非0、源故障陈旧且心跳不刷新观测、历史与V1兼容', async ({ page }) => {
  await oidcLogin(page, 'e2e-maintainer');
  await page.goto(`/#/assets/${cfg.assetId}`);
  const detail = page.getByTestId('asset-detail');
  await detail.getByTestId('tab-readiness').click();
  const panel = detail.getByTestId('rf01-diagnostics-panel');
  await expect(panel).toContainText('V2 实时 WATCH/LIVE 流暂未开放');

  // 1. Mutate real synthetic HTTP source: position.x = 28.75, position.y = MISSING.
  await ctrlPost('/ctrl/source', { x: 28.75, missingY: true, failStatus: 0 });
  await expect
    .poll(
      async () => {
        await panel.getByTestId('rf01-diag-refresh').click();
        const xRow = await panel.locator('[data-signal="position.x"]').innerText();
        const yRow = await panel.locator('[data-signal="position.y"]').innerText();
        return xRow.includes('28.75') && yRow.includes('缺失（非 0）');
      },
      { timeout: 15000, intervals: [500, 1000] },
    )
    .toBe(true);

  const beforeFailure = await ctrlGet<{
    xValue: number;
    xObservedAt: string;
    lastHeartbeatAt: string;
    sourceReadErrors: number;
    writeAttempts: number;
  }>('/ctrl/db/diagnostics');
  expect(beforeFailure.xValue).toBeCloseTo(28.75, 2);
  expect(beforeFailure.writeAttempts).toBe(0);

  // 2. Inject source HTTP 500 failure; verify sourceReadErrors increases and heartbeat advances WITHOUT altering xObservedAt!
  await ctrlPost('/ctrl/source', { failStatus: 500 });
  await expect
    .poll(
      async () => {
        const st = await ctrlGet<{ xObservedAt: string; lastHeartbeatAt: string; sourceReadErrors: number }>(
          '/ctrl/db/diagnostics',
        );
        return st.sourceReadErrors > beforeFailure.sourceReadErrors && st.lastHeartbeatAt !== beforeFailure.lastHeartbeatAt;
      },
      { timeout: 15000, intervals: [500, 1000] },
    )
    .toBe(true);

  const afterFailure = await ctrlGet<{ xObservedAt: string; lastHeartbeatAt: string; sourceReadErrors: number }>(
    '/ctrl/db/diagnostics',
  );
  expect(afterFailure.xObservedAt).toBe(beforeFailure.xObservedAt);
  expect(afterFailure.sourceReadErrors).toBeGreaterThan(beforeFailure.sourceReadErrors);
  await panel.getByTestId('rf01-diag-refresh').click();
  await expect(panel.getByTestId('rf01-diag-dimensions')).toContainText(`源采集错误 ${afterFailure.sourceReadErrors}`);

  // Restore source healthy so subsequent tests see clean source.
  await ctrlPost('/ctrl/source', { x: 28.75, y: 7.5, failStatus: 0 });

  // 3. Bounded scheduled diagnostic history exists without WATCH.
  const hist = await page.evaluate(async (assetId: string) => {
    const res = await fetch(`/api/v1/assets/${assetId}/diagnostics/history?signalCode=position.x&limit=10`);
    return { status: res.status, body: await res.json() };
  }, cfg.assetId);
  expect(hist.status).toBe(200);
  expect(hist.body.items.length).toBeGreaterThanOrEqual(2);

  // 4. V1 WATCH (live-sessions) compatibility on V1 runtime still works while V2 LIVE stays unavailable.
  const csrf = await getSessionCsrf(page);
  const v1Watch = await page.evaluate(
    async ({ devId, token }: { devId: string; token: string }) => {
      const res = await fetch(`/api/v1/devices/${devId}/live-sessions`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': token },
        body: JSON.stringify({}),
      });
      return res.status;
    },
    { devId: cfg.v1DeviceId, token: csrf },
  );
  expect([200, 201]).toContain(v1Watch);
});

test('E03 告警>100条服务端分页筛选、人工知悉确认回读与403/404/409/428契约', async ({ page, browser }) => {
  await oidcLogin(page, 'e2e-maintainer');
  await page.goto('/#/alarms');
  const section = page.getByTestId('rf01-alarm-instances');
  await expect(section).toBeVisible();

  // 1. Page 1 has 50 rows and Next Page button (since 115 alarms > 100!).
  await expect(section.getByTestId('rf01-alarm-instance')).toHaveCount(50);
  await expect(section.getByTestId('rf01-alarm-next-page')).toBeVisible();
  await section.getByTestId('rf01-alarm-next-page').click();
  await expect(section.locator(`[data-alarm-id="${cfg.targetAlarmId}"]`)).toBeVisible();

  // 2. Server-side filter (ACTIVE + CRITICAL) locates target alarm directly.
  await section.getByLabel('实例状态').selectOption('ACTIVE');
  await section.getByLabel('实例级别').selectOption('CRITICAL');
  const targetRow = section.locator(`[data-alarm-id="${cfg.targetAlarmId}"]`);
  await expect(targetRow).toBeVisible();
  await expect(targetRow).toContainText('活动中');
  await expect(targetRow).toContainText('未知悉');

  // 3. Simulate concurrent version update (bump row_version in PG) -> clicking ACK triggers 409 conflict & UI error (NO fake success!).
  await ctrlPost(`/ctrl/db/bump-alarm?id=${encodeURIComponent(cfg.targetAlarmId)}`);
  await targetRow.getByTestId('rf01-alarm-ack-btn').click();
  await expect(section.getByTestId('rf01-alarm-error')).toContainText('版本冲突');
  const dbAfter409 = await ctrlGet<{ ackState: string; state: string; rowVersion: number }>(
    `/ctrl/db/alarm?id=${encodeURIComponent(cfg.targetAlarmId)}`,
  );
  expect(dbAfter409.ackState).toBe('UNACKED');

  // 4. After auto-refresh with fresh rowVersion, clicking 知悉确认 succeeds & persists in PostgreSQL while fault stays ACTIVE.
  await expect(targetRow.getByTestId('rf01-alarm-ack-btn')).toBeVisible();
  await targetRow.getByTestId('rf01-alarm-ack-btn').click();
  await expect(section.getByTestId('rf01-alarm-notice')).toContainText('已记录人工知悉确认');
  await expect(targetRow).toContainText('已知悉');
  await expect(targetRow).toContainText('活动中');

  const dbAfterAck = await ctrlGet<{ ackState: string; ackedBy: string; state: string }>(
    `/ctrl/db/alarm?id=${encodeURIComponent(cfg.targetAlarmId)}`,
  );
  expect(dbAfterAck.ackState).toBe('ACKED');
  expect(dbAfterAck.ackedBy).toBeTruthy();
  expect(dbAfterAck.state).toBe('ACTIVE');

  // 5. Missing If-Match returns 428; cross-project alarm returns 404.
  const csrf = await getSessionCsrf(page);
  const statuses = await page.evaluate(
    async ({ targetId, p2Id, token }: { targetId: string; p2Id: string; token: string }) => {
      const noIfMatch = await fetch(`/api/v1/alarm-instances/${targetId}/ack`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': token },
        body: JSON.stringify({ note: 'missing if-match' }),
      });
      const crossProject = await fetch(`/api/v1/alarm-instances/${p2Id}/ack`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': token, 'If-Match': '"1"' },
        body: JSON.stringify({ note: 'cross-project' }),
      });
      return { noIfMatch: noIfMatch.status, crossProject: crossProject.status };
    },
    { targetId: cfg.targetAlarmId, p2Id: cfg.p002AlarmId, token: csrf },
  );
  expect(statuses.noIfMatch).toBe(428);
  expect(statuses.crossProject).toBe(404);

  // 6. Viewer gets 403 on ACK button and UI reports permission error without fake success.
  const viewerCtx = await browser.newContext({ ignoreHTTPSErrors: true });
  const viewerPage = await viewerCtx.newPage();
  await oidcLogin(viewerPage, 'e2e-viewer');
  await viewerPage.goto('/#/alarms');
  const vSection = viewerPage.getByTestId('rf01-alarm-instances');
  await expect(vSection.getByTestId('rf01-alarm-instance').first()).toBeVisible();
  await vSection.getByTestId('rf01-alarm-ack-btn').first().click();
  await expect(vSection.getByTestId('rf01-alarm-error')).toContainText('没有知悉确认权限');
  await viewerCtx.close();
});

test('E04 维护中心工单详情、2^53+1精确渲染、NOT_DONE不推进周期、DONE推进一次与未知换件基准非0', async ({ page }) => {
  await oidcLogin(page, 'e2e-maintainer');

  // 1. MaintenanceCenter -> click 工单详情 -> real GET /api/v1/work-orders/{id}.
  await page.goto('/#/maintenance');
  const mc = page.getByTestId('maintenance-center');
  await expect(mc).toBeVisible();
  await expect(mc.getByTestId('mc-rows')).toContainText('数据不足');
  await mc.getByTestId('mc-wo-detail-open').first().click();
  const woDetail = mc.getByTestId('mc-wo-detail');
  await expect(woDetail).toBeVisible();
  await expect(woDetail).toContainText(cfg.detailWorkOrderCo);
  await woDetail.getByRole('button', { name: '关闭' }).click();

  // 2. AssetDetail -> 运行监测: verify 9,007,199,254,740,993 (2^53+1) renders intact and unknown baseline is 数据不足 (not 0).
  await page.goto(`/#/assets/${cfg.assetId}`);
  const detail = page.getByTestId('asset-detail');
  await detail.getByTestId('tab-monitor').click();
  const hoistMeter = detail.locator('[data-meter="P002.cycles"][data-mode="REAL"]');
  await expect(hoistMeter).toContainText('9,007,199,254,740,993');
  await expect(hoistMeter).toContainText('数据不足');

  // 3. AssetDetail -> 寿命与维护: open PCT_100 alert for R-E2E-CONTACTOR -> create WO -> complete NOT_DONE.
  await detail.getByTestId('tab-maintenance').click();
  const ruleRow = detail.locator(`[data-rule="${cfg.ruleCode}"]`);
  await expect(ruleRow).toContainText('第 1 周期');

  const unknownRuleRow = detail.locator(`[data-rule="${cfg.unknownRuleCode}"]`);
  await expect(unknownRuleRow).toContainText('数据不足');

  const contactorAlert = detail.locator('[data-stage="PCT_100"][data-alert-status="OPEN"]', { hasText: '大车总接触器寿命保养' }).first();
  await expect(contactorAlert).toBeVisible();
  await contactorAlert.getByTestId('r9-create-wo').click();
  await expect(detail.getByTestId('r9-notice')).toContainText('已生成工单');

  // Open the newly generated work order on EQ-CONTACTOR-01 -> assign -> start -> NOT_DONE.
  const contactorWO = detail.locator('tr[data-wo-status="OPEN"]', { hasText: '大车总接触器寿命保养' }).first();
  await contactorWO.getByTestId('r9-wo-open').click();
  const dlg = page.getByTestId('r9-wo-dialog');
  await dlg.getByTestId('r9-wo-assignee').fill('维修班 E2E-1');
  await dlg.getByTestId('r9-wo-assign').click();
  await expect(dlg.getByTestId('r9-wo-start')).toBeVisible();
  await dlg.getByTestId('r9-wo-start').click();
  await dlg.getByTestId('r9-wo-result').selectOption('NOT_DONE');
  await dlg.getByTestId('r9-wo-basis').fill('备件未到货，本次未完成');
  await dlg.getByTestId('r9-wo-complete').click();
  await expect(detail.getByTestId('r9-notice')).toContainText('已完成');

  // Verify PostgreSQL: obligation STILL OPEN, cycle still 1, alert reopened for rework!
  const dbAfterNotDone = await ctrlGet<{
    openObligations: number;
    satisfiedObligations: number;
    cycleNo: number;
    workOrders: number;
  }>(`/ctrl/db/maintenance?assetId=${encodeURIComponent(cfg.assetId)}`);
  expect(dbAfterNotDone.openObligations).toBe(1);
  expect(dbAfterNotDone.satisfiedObligations).toBe(0);
  expect(dbAfterNotDone.cycleNo).toBe(1);
  expect(dbAfterNotDone.workOrders).toBe(1);
  await expect(ruleRow).toContainText('第 1 周期');

  // 4. Create 2nd work order attempt from reopened alert -> DONE with replacement (unknown initialUsage -> NULL, not 0).
  const reopenedAlert = detail.locator('[data-stage="PCT_100"][data-alert-status="OPEN"]', { hasText: '大车总接触器寿命保养' }).first();
  await expect(reopenedAlert).toBeVisible();
  await reopenedAlert.getByTestId('r9-create-wo').click();
  await expect(detail.getByTestId('r9-notice')).toContainText('已生成工单');

  const secondWO = detail.locator('tr[data-wo-status="OPEN"]', { hasText: '大车总接触器寿命保养' }).first();
  await secondWO.getByTestId('r9-wo-open').click();
  await dlg.getByTestId('r9-wo-assignee').fill('维修班 E2E-2');
  await dlg.getByTestId('r9-wo-assign').click();
  await expect(dlg.getByTestId('r9-wo-start')).toBeVisible();
  await dlg.getByTestId('r9-wo-start').click();
  await dlg.getByTestId('r9-wo-result').selectOption('DONE');
  await dlg.getByTestId('r9-wo-basis').fill('更换大车总接触器并复测通过');
  await dlg.getByTestId('r9-wo-replace').check();
  await dlg.getByTestId('r9-wo-reason').fill('达到额定寿命阈值');
  // Maintainer without CapAssetMasterWrite is refused (403) on REAL equipment replacement!
  await dlg.getByTestId('r9-wo-complete').click();
  await expect(dlg).toContainText('没有执行此操作的权限');
  await dlg.getByRole('button', { name: '关闭' }).click();

  // Platform admin (e2e-admin) completes the IN_PROGRESS work order with REAL replacement.
  await oidcLogout(page);
  await oidcLogin(page, 'e2e-admin');
  await page.goto(`/#/assets/${cfg.assetId}`);
  const adminDetail = page.getByTestId('asset-detail');
  await adminDetail.getByTestId('tab-maintenance').click();
  const inProgWO = adminDetail.locator('tr[data-wo-status="IN_PROGRESS"]', { hasText: '大车总接触器寿命保养' }).first();
  await inProgWO.getByTestId('r9-wo-open').click();
  await dlg.getByTestId('r9-wo-result').selectOption('DONE');
  await dlg.getByTestId('r9-wo-basis').fill('更换大车总接触器并复测通过');
  await dlg.getByTestId('r9-wo-replace').check();
  await dlg.getByTestId('r9-wo-reason').fill('达到额定寿命阈值');
  await dlg.getByTestId('r9-wo-complete').click();
  await expect(adminDetail.getByTestId('r9-notice')).toContainText('已完成');

  // Verify PostgreSQL: obligation SATISFIED, cycle advanced EXACTLY ONCE (cycle 2), replacement baseline initial_usage IS NULL!
  const dbAfterDone = await ctrlGet<{
    openObligations: number;
    satisfiedObligations: number;
    cycleNo: number;
    workOrders: number;
    replacements: number;
    latestInitialUsageNil: boolean;
  }>(`/ctrl/db/maintenance?assetId=${encodeURIComponent(cfg.assetId)}`);
  expect(dbAfterDone.openObligations).toBe(0);
  expect(dbAfterDone.satisfiedObligations).toBe(1);
  expect(dbAfterDone.cycleNo).toBe(2);
  expect(dbAfterDone.workOrders).toBe(2);
  expect(dbAfterDone.replacements).toBe(1);
  expect(dbAfterDone.latestInitialUsageNil).toBe(true);
  await expect(adminDetail.locator(`[data-rule="${cfg.ruleCode}"]`)).toContainText('第 2 周期');
});

test('E05 身份切换防串Scope缓存、权限即时撤销与运营摘要API兼容', async ({ page }) => {
  // 1. Login as P-SYN maintainer and read P-SYN asset & summary.
  await oidcLogin(page, 'e2e-maintainer');
  await page.goto(`/#/assets/${cfg.assetId}`);
  await expect(page.getByTestId('asset-detail')).toContainText('首台合成桥式起重机');
  const p1Summary = await page.evaluate(async () => (await fetch('/api/v1/operations/summary')).json());
  expect(p1Summary.scope.authorizedProjects).toBe(1);
  expect(p1Summary.metrics.assets.registered).toBe(1);

  // 2. Logout and login in the SAME browser as P-SYN2 user -> no P-SYN leakage!
  await oidcLogout(page);
  await oidcLogin(page, 'e2e-p002');
  const p2Checks = await page.evaluate(
    async ({ p1Asset, p2Asset }: { p1Asset: string; p2Asset: string }) => {
      const p1Diag = await fetch(`/api/v1/assets/${p1Asset}/diagnostics`);
      const p2AssetRes = await fetch(`/api/v1/assets/${p2Asset}`);
      const summary = await (await fetch('/api/v1/operations/summary')).json();
      return { p1DiagStatus: p1Diag.status, p2AssetStatus: p2AssetRes.status, summary };
    },
    { p1Asset: cfg.assetId, p2Asset: cfg.p002AssetId },
  );
  expect(p2Checks.p1DiagStatus).toBe(404);
  expect(p2Checks.p2AssetStatus).toBe(200);
  expect(p2Checks.summary.scope.authorizedProjects).toBe(1);
  expect(p2Checks.summary.metrics.assets.registered).toBe(1);

  // Navigate to P-SYN asset URL directly in browser -> must NOT display cached P-SYN details!
  await page.goto(`/#/assets/${cfg.assetId}`);
  await expect(page.getByTestId('asset-load-error')).toBeVisible();

  // 3. Revoke e2e-p002's P-SYN2 grant in PostgreSQL -> immediate enforcement on next request!
  await ctrlPost('/ctrl/db/revoke-user?userId=user-e2e-p002&projectId=P-SYN2');
  const afterRevoke = await page.evaluate(async (p2Asset: string) => {
    const assetRes = await fetch(`/api/v1/assets/${p2Asset}`);
    const summaryRes = await fetch('/api/v1/operations/summary');
    return { assetStatus: assetRes.status, summaryStatus: summaryRes.status, summary: await summaryRes.json() };
  }, cfg.p002AssetId);
  expect(afterRevoke.assetStatus).toBe(404);
  expect(afterRevoke.summaryStatus).toBe(200);
  expect(afterRevoke.summary.scope.authorizedProjects).toBe(0);
  expect(afterRevoke.summary.metrics.assets.registered).toBe(0);
});
