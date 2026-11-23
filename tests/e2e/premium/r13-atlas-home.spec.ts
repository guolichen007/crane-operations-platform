// R13 首页冰蓝数字沙盘（?view=atlas）。真实浏览器 + mock API（不写服务端）。断言可观察结果：
// 原画像素不被改色、34 省点击、聚合环来源、卡片单一、Esc 分层、URL/Back、仅看异常、KPI 不编数。
import { test, expect, type Page } from '@playwright/test';
import { cloudDevice, cloudAlarm } from '../../../apps/web-console/tests/cloud-fixtures';
import { summary } from '../../../apps/web-console/tests/summary-fixtures';
import { routeSummary } from '../summary-mock';

type Grant = { projectId: string; projectName: string; role: string };
const grants: Grant[] = [
  { projectId: 'P-HB', projectName: '老河口项目', role: 'viewer' },
  { projectId: 'P-ZJ', projectName: '海宁项目', role: 'viewer' },
  { projectId: 'P-NO', projectName: '未定位项目', role: 'viewer' },
];
const session = { userId: 'u1', displayName: 'u1', projects: grants, csrfToken: 'synthetic-csrf-test-only', expiresAt: '2099-01-01T00:00:00Z', idleExpiresAt: '2099-01-01T00:00:00Z' };
const project = (id: string, name: string, province: string, adminCode: number | null, n: number) => ({
  id, name, lifecycle: 'OPERATIONAL', province, city: '', county: '', locationLabel: province, adminCode, scheduleText: '', notes: '', simulatedCount: 0, runtimeDeviceCount: n, realConnectedCount: 0, assetDeviceCount: n,
});
const projects = [project('P-HB', '老河口项目', '湖北省', 420682, 2), project('P-ZJ', '海宁项目', '浙江省', 330481, 1), project('P-NO', '未定位项目', '', null, 1)];
const asset = (id: string, projectId: string, rt: string | null, src: 'REAL' | 'SIMULATION' | null) => ({
  assetDeviceId: id, projectId, displayName: id, craneModel: 'QZ10t', ratedCapacityT: 10, spanM: null, workClass: null, grabType: null, lifecycle: 'OPERATIONAL', runtimeSource: src, runtimeDeviceId: rt, connectivity: rt ? 'MQTT_CONNECTED' : null,
});
const assets = [asset('HB-1', 'P-HB', 'EDGE-HB1', 'REAL'), asset('HB-2', 'P-HB', 'SIM-HB2', 'SIMULATION'), asset('ZJ-1', 'P-ZJ', null, null), asset('NO-1', 'P-NO', null, null)];
function shadows() {
  const a = cloudDevice('EDGE-HB1');
  a.reported.alarmState = 'ACTIVE';
  a.reported.operatingState = 'LIVE';
  const b = cloudDevice('SIM-HB2');
  b.reported.operatingState = 'LIVE';
  return [a, b];
}
async function setup(page: Page, maintenance: 'ok' | 'fail' = 'ok') {
  await page.route('**/auth/session', (r) => r.fulfill({ json: session }));
  await page.route('**/api/v1/**', (r) => {
    const path = new URL(r.request().url()).pathname;
    if (path === '/api/v1/maintenance/center')
      return maintenance === 'ok'
        ? r.fulfill({ json: { rows: [], alerts: [], workOrders: [], attention: { maintenanceDue: 1, maintenanceDueSoon: 0, inspectionDue: 2, inspectionUnknown: 0, openWorkOrders: 3, insufficientData: 0, draftRules: 0, simulationDue: 0, simulationWorkOrders: 0 }, generatedAt: '2026-11-23T00:00:00Z' } })
        : r.fulfill({ status: 503, json: { error: 'x' } });
    return r.fulfill({
      json: path === '/api/v1/projects' ? projects : path === '/api/v1/assets/devices' ? assets : path === '/api/v1/devices' ? shadows() : path === '/api/v1/alarms' ? [cloudAlarm()] : {},
    });
  });
  await routeSummary(page, (c) =>
    summary({ region: c.region, registered: c.region === 420000 ? 2 : 4, realConnected: 1, alarmReal: 1, recordsTotal: 7, boundReal: 1, boundSim: 1, unlocated: 1, regions: c.region ? [] : [{ adcode: 420000, name: '湖北省', registered: 2, realConnected: 1, realAlarmDevices: 1 }, { adcode: 330000, name: '浙江省', registered: 1, realConnected: 0, realAlarmDevices: 0 }] })
  );
}
const ready = (page: Page) => page.waitForFunction(() => (window as unknown as { __atlas?: { ready(): boolean } }).__atlas?.ready());
const anchor = (page: Page, code: number) => page.evaluate((c) => (window as unknown as { __atlas: { anchorOf(c: number): [number, number] } }).__atlas.anchorOf(c), code);
const stage = (page: Page) => page.getByTestId('spatial-atlas');
const card = (page: Page) => page.getByTestId('atlas-card');
/** Click a province away from its cluster ring (the ring is a button on top of the map). */
async function provincePoint(page: Page, code: number): Promise<[number, number]> {
  return page.evaluate((c) => {
    const w = window as unknown as { __atlas: { anchorOf(c: number): [number, number] } };
    const [x, y] = w.__atlas.anchorOf(c);
    for (const [dx, dy] of [[0, 0], [0, 40], [0, -40], [40, 0], [-40, 0], [30, 30], [-30, 30], [30, -30]]) {
      const el = document.elementFromPoint(x + dx!, y + dy!);
      if (el?.getAttribute('data-code') === String(c)) return [x + dx!, y + dy!];
    }
    return [x, y];
  }, code) as Promise<[number, number]>;
}
async function clickProvince(page: Page, code: number) {
  const [x, y] = await provincePoint(page, code);
  await page.mouse.click(x, y);
}

test.describe('R13 冰蓝沙盘首页', () => {
  test.use({ viewport: { width: 1672, height: 941 } });

  test('原画字节一致、未加任何滤镜；全国 fit 不裁切；冰蓝视图按钮与 ?view=atlas 深链', async ({ page }) => {
    await setup(page);
    await page.goto('/#/overview?view=atlas');
    await ready(page);
    const art = page.locator('.atlas-art');
    expect(await art.evaluate((e) => getComputedStyle(e).filter)).toBe('none');
    expect(await page.locator('.atlas-scene').evaluate((e) => getComputedStyle(e).filter)).toBe('none');
    expect(await page.evaluate(() => (window as unknown as { __atlas: { artSha(): string } }).__atlas.artSha())).toBe('9b619390bd9a9aae4bc365d6f4fda427f8928ca23c84758004addf9b075eb43a');
    const sb = (await stage(page).boundingBox())!;
    const ab = (await art.boundingBox())!;
    // 原图 1536×1024：全国镜头下整张图（含海南、台湾、西部）完全在舞台内
    expect(ab.x).toBeGreaterThanOrEqual(sb.x - 1);
    expect(ab.x + ab.width).toBeLessThanOrEqual(sb.x + sb.width + 1);
    expect(ab.width / ab.height).toBeCloseTo(1.5, 2);
    await expect(page.getByTestId('view-atlas')).toHaveAttribute('aria-pressed', 'true');
    await page.getByRole('button', { name: '轻量视图' }).click();
    await expect(page.getByTestId('spatial-2d')).toBeVisible();
    await page.getByTestId('view-atlas').click();
    await expect(stage(page)).toBeVisible();
    await expect(page).toHaveURL(/view=atlas/);
  });

  test('六卡 KPI：服务端字段或明确「未接入」，作业量/时长不编数；维护待办来自维护中心', async ({ page }) => {
    await setup(page);
    await page.goto('/#/overview?view=atlas');
    await expect(page.getByTestId('home-kpis')).toHaveAttribute('data-state', 'ready');
    await expect(page.locator('[data-kpi]')).toHaveCount(6);
    await expect(page.locator('[data-kpi=registered] .home-kpi-value')).toHaveText('4台');
    await expect(page.locator('[data-kpi=real-connected] .home-kpi-value')).toHaveText('1台');
    await expect(page.locator('[data-kpi=alarm-real] .home-kpi-value')).toHaveText('1台');
    await expect(page.locator('[data-kpi=today-ops] .home-kpi-value')).toHaveText('未接入');
    await expect(page.locator('[data-kpi=auto-hours] .home-kpi-value')).toHaveText('未接入');
    await expect(page.locator('[data-kpi=today-ops]')).toBeDisabled();
    await expect(page.locator('[data-kpi=maintenance] .home-kpi-value')).toHaveText('3项');
    await page.locator('[data-kpi=maintenance]').click();
    await expect(page).toHaveURL(/#\/maintenance/);
  });

  test('维护中心失败：维护待办显示「不可用」，不显示 0', async ({ page }) => {
    await setup(page, 'fail');
    await page.goto('/#/overview?view=atlas');
    await expect(page.locator('[data-kpi=maintenance] .home-kpi-value')).toHaveText('不可用');
  });

  test('聚合环按行政码省级聚合：湖北 2 台含 1 告警、浙江 1 台；未定位项目不上图', async ({ page }) => {
    await setup(page);
    await page.goto('/#/overview?view=atlas');
    await ready(page);
    await expect(page.locator('[data-cluster]')).toHaveCount(2);
    await expect(page.locator('[data-cluster="420000"]')).toHaveClass(/alarm/);
    await expect(page.locator('[data-cluster="420000"]')).toHaveAttribute('aria-label', /2 台设备，告警 1/);
    await expect(page.locator('.atlas-legend')).toContainText('未定位 1 台未上图');
  });

  test('点省 → 省卡（服务端分省数）→ 项目卡 → 设备卡；Esc 逐级退回；Back 恢复', async ({ page }) => {
    await setup(page);
    await page.goto('/#/overview?view=atlas');
    await ready(page);
    await clickProvince(page, 420000);
    await expect(page).toHaveURL(/region=420000/);
    await expect(card(page)).toHaveAttribute('data-card', 'region');
    await expect(card(page)).toContainText('湖北省');
    // 省卡数字 = 服务端该省范围的统计（选省后以 ?region=420000 请求），不是 0，也不是地图点数
    await expect(page.getByTestId('atlas-region-registered')).toHaveText('2 台');
    await expect(page.locator('.atlas-sel')).toHaveAttribute('data-selected', '420000');
    await card(page).locator('[data-project-id="P-HB"]').click();
    await expect(page).toHaveURL(/project=P-HB/);
    await expect(card(page)).toHaveAttribute('data-card', 'project');
    await card(page).locator('[data-device-id="HB-1"]').click();
    await expect(page).toHaveURL(/asset=HB-1/);
    await expect(card(page)).toHaveAttribute('data-card', 'device');
    await expect(page.getByTestId('atlas-device-id')).toHaveText('HB-1');
    await expect(card(page)).toContainText('REAL 真实现场');
    await expect(card(page)).toContainText('照片未接入');
    await expect(page.getByTestId('atlas-card')).toHaveCount(1);
    await page.keyboard.press('Escape');
    await expect(page).toHaveURL(/region=420000(?!.*asset)/);
    await expect(card(page)).toHaveAttribute('data-card', 'region');
    await page.keyboard.press('Escape');
    await expect(card(page)).toHaveCount(0);
    await expect(page).not.toHaveURL(/region=/);
    await expect(stage(page)).toHaveAttribute('data-view', 'full'); // 回到全国镜头
    await page.goBack();
    await expect(page).toHaveURL(/region=420000/);
    await expect(page.locator('.atlas-sel')).toHaveAttribute('data-selected', '420000');
  });

  test('同省再次点击取消；点空白取消；拖动不误选；滚轮以光标为锚', async ({ page }) => {
    await setup(page);
    await page.goto('/#/overview?view=atlas');
    await ready(page);
    await clickProvince(page, 330000);
    await expect(page).toHaveURL(/region=330000/);
    await page.waitForTimeout(500);
    await clickProvince(page, 330000);
    await expect(page).not.toHaveURL(/region=/);
    await clickProvince(page, 330000);
    await expect(page).toHaveURL(/region=330000/);
    const sb = (await stage(page).boundingBox())!;
    await page.mouse.click(sb.x + sb.width - 60, sb.y + 90); // 海面空白
    await expect(page).not.toHaveURL(/region=/);
    await page.getByTestId('atlas-country').click();
    await page.waitForTimeout(500);
    const a = await provincePoint(page, 510000);
    const cam0 = await page.evaluate(() => (window as unknown as { __atlas: { camera(): { tx: number } } }).__atlas.camera());
    await page.mouse.move(a[0], a[1]);
    await page.mouse.down();
    for (let i = 1; i <= 8; i++) await page.mouse.move(a[0] + i * 20, a[1] + i * 6);
    await page.mouse.up();
    await expect(page).not.toHaveURL(/region=/);
    const cam1 = await page.evaluate(() => (window as unknown as { __atlas: { camera(): { tx: number } } }).__atlas.camera());
    expect(cam1.tx - cam0.tx).toBeCloseTo(160, 0);
    const p = [sb.x + 700, sb.y + 400];
    const art0 = await page.evaluate(([x, y]) => { const c = (window as unknown as { __atlas: { camera(): { s: number; tx: number; ty: number } } }).__atlas.camera(); const r = document.querySelector('[data-testid=spatial-atlas]')!.getBoundingClientRect(); return [(x! - r.left - c.tx) / c.s, (y! - r.top - c.ty) / c.s]; }, p);
    await page.mouse.move(p[0]!, p[1]!);
    await page.mouse.wheel(0, -300);
    await page.waitForTimeout(100);
    const art1 = await page.evaluate(([x, y]) => { const c = (window as unknown as { __atlas: { camera(): { s: number; tx: number; ty: number } } }).__atlas.camera(); const r = document.querySelector('[data-testid=spatial-atlas]')!.getBoundingClientRect(); return [(x! - r.left - c.tx) / c.s, (y! - r.top - c.ty) / c.s]; }, p);
    expect(Math.hypot(art1[0]! - art0[0]!, art1[1]! - art0[1]!)).toBeLessThan(0.75);
  });

  test('34 省逐一点击命中正确省份（全国镜头）', async ({ page }) => {
    await setup(page);
    await page.goto('/#/overview?view=atlas');
    await ready(page);
    await page.getByTestId('atlas-clusters-toggle').click(); // 只测省界命中，避免环遮挡
    const codes = await page.locator('[data-testid=atlas-province] option[value]:not([value=""])').evaluateAll((o) => o.map((x) => Number((x as HTMLOptionElement).value)));
    expect(codes).toHaveLength(34);
    const miss: number[] = [];
    for (const c of codes) {
      const [x, y] = await anchor(page, c);
      const hit = await page.evaluate(([x, y]) => document.elementFromPoint(x!, y!)?.getAttribute('data-code'), [x, y]);
      if (hit !== String(c)) miss.push(c);
    }
    expect(miss).toEqual([]);
  });

  test('仅看异常：URL status=ALARM，聚合只剩告警省；异常摘要点选设备；查看全部走 /alarms', async ({ page }) => {
    await setup(page);
    await page.goto('/#/overview?view=atlas');
    await ready(page);
    // 条数 = 服务端 metrics.alarm.devicesAll（不是地图明细长度）
    await expect(page.getByTestId('atlas-alarm-total')).toHaveText('当前告警 1 台');
    await page.getByTestId('atlas-alarm-only').click();
    await expect(page).toHaveURL(/status=ALARM/);
    await expect(page.locator('[data-cluster]')).toHaveCount(1);
    await expect(page.locator('[data-cluster="420000"]')).toBeVisible();
    await page.getByTestId('atlas-alarms').locator('[data-device-id="HB-1"]').click();
    await expect(page).toHaveURL(/asset=HB-1/);
    await expect(card(page)).toHaveAttribute('data-card', 'device');
    await page.getByTestId('atlas-alarm-more').click();
    await expect(page).toHaveURL(/#\/alarms/);
  });

  test('工具栏：东部聚焦只改镜头不改统计范围；归位不清选中；连续切省 100 次无残影', async ({ page }) => {
    await setup(page);
    await page.goto('/#/overview?view=atlas');
    await ready(page);
    await page.getByTestId('atlas-east').click();
    await expect(stage(page)).toHaveAttribute('data-view', 'east');
    await expect(page).not.toHaveURL(/region=/);
    await page.getByTestId('atlas-province').selectOption('420000');
    await expect(page).toHaveURL(/region=420000/);
    await page.getByTestId('atlas-reset').click();
    await expect(page).toHaveURL(/region=420000/);
    await expect(stage(page)).toHaveAttribute('data-view', 'full');
    const codes = [420000, 330000, 510000, 370000, 440000, 230000];
    for (let i = 0; i < 100; i++) await page.getByTestId('atlas-province').selectOption(String(codes[i % codes.length]));
    await page.waitForTimeout(400);
    await expect(page.locator('.atlas-sel')).toHaveCount(1);
    await expect(page.getByTestId('atlas-card')).toHaveCount(1);
    await page.getByTestId('atlas-country').click();
    await expect(page.locator('.atlas-sel')).toHaveCount(0);
    await expect(page.getByTestId('atlas-card')).toHaveCount(0);
  });
});

test.describe('R13 移动端', () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true });
  test('点按选省、底部抽屉、工具栏按钮 ≥44px、无横向溢出', async ({ page }) => {
    await setup(page);
    await page.goto('/#/overview?view=atlas');
    await ready(page);
    await stage(page).scrollIntoViewIfNeeded();
    const [x, y] = await provincePoint(page, 510000);
    await page.touchscreen.tap(x, y);
    await expect(page).toHaveURL(/region=510000/);
    await expect(card(page)).toHaveClass(/sheet/);
    const h = await page.getByTestId('atlas-country').evaluate((e) => e.getBoundingClientRect().height);
    expect(h).toBeGreaterThanOrEqual(44);
    expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBeLessThanOrEqual(0);
  });
});
