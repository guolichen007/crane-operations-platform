// R13 atlas homepage: camera math, province clustering (art pixels, never lng/lat), collision folding,
// ?view=atlas URL contract and the six-card KPI contract (no fabricated numbers).
import { describe, it, expect } from 'vitest';
import { readFileSync } from 'node:fs';
import { createHash } from 'node:crypto';
import { fitBox, zoomAt, toScreen, toArt, clampPan, scaleLimits, VIEW_BOX } from '../src/views/overview/atlas/AtlasCamera';
import { provinceClusters, provinceOf, resolveCollisions, ringRadius } from '../src/views/overview/atlas/AtlasRegionAdapter';
import { parseHomeQuery, homeQueryFor } from '../src/scene/home-url';
import { parseViewParam } from '../src/scene/home-metrics';
import { atlasKpis } from '../src/scene/home-summary';
import { summary } from './summary-fixtures';
import type { Device } from '../src/data/types';

const dev = (o: Partial<Device>): Device => ({ deviceId: 'D', id: 'P', adminPath: [], status: 'RUNNING', runtimeSource: null, heartbeat: '', ...o }) as Device;

describe('atlas camera', () => {
  const size = { w: 1414, h: 713 };
  it('fits the whole country inside the stage (no crop of Hainan / Taiwan / western peaks)', () => {
    const c = fitBox(VIEW_BOX.full, size, 16, { top: 56, right: 40, bottom: 8, left: 0 });
    const [x0, y0] = toScreen(c, VIEW_BOX.full[0], VIEW_BOX.full[1]);
    const [x1, y1] = toScreen(c, VIEW_BOX.full[2], VIEW_BOX.full[3]);
    expect(x0).toBeGreaterThanOrEqual(0);
    expect(y0).toBeGreaterThanOrEqual(56);
    expect(x1).toBeLessThanOrEqual(size.w - 40);
    expect(y1).toBeLessThanOrEqual(size.h);
  });
  it('wheel zoom keeps the art point under the cursor fixed', () => {
    const c = fitBox(VIEW_BOX.full, size);
    const lim = scaleLimits(size);
    const before = toArt(c, 900, 400);
    const z = zoomAt(c, 900, 400, 1.7, lim);
    const after = toArt(z, 900, 400);
    expect(after[0]).toBeCloseTo(before[0], 6);
    expect(after[1]).toBeCloseTo(before[1], 6);
  });
  it('zoom is clamped to the comfort range (0.8× … 6× of the country fit)', () => {
    const c = fitBox(VIEW_BOX.full, size);
    const lim = scaleLimits(size);
    expect(zoomAt(c, 0, 0, 100, lim).s).toBeCloseTo(lim.max);
    expect(zoomAt(c, 0, 0, 0.01, lim).s).toBeCloseTo(lim.min);
  });
  it('pan cannot drag the country out of the stage', () => {
    const c = clampPan({ s: 0.5, tx: -5000, ty: -5000 }, size);
    const [x1, y1] = toScreen(c, VIEW_BOX.full[2], VIEW_BOX.full[3]);
    expect(x1).toBeGreaterThan(0);
    expect(y1).toBeGreaterThan(0);
  });
});

describe('province clusters', () => {
  it('province from administrative path; non-province codes and missing paths are not placed', () => {
    expect(provinceOf([420000, 420100])).toBe(420000);
    expect(provinceOf([])).toBeNull();
    expect(provinceOf([420100])).toBeNull();
  });
  it('de-duplicates devices, counts projects, alarm and attention only from real states', () => {
    const { clusters, unlocated } = provinceClusters([
      dev({ deviceId: 'A', id: 'P1', adminPath: [420000, 420100], status: 'ALARM', runtimeSource: 'REAL', heartbeat: '2026-11-01T00:00:00Z' }),
      dev({ deviceId: 'A', id: 'P1', adminPath: [420000, 420100], status: 'ALARM' }),
      dev({ deviceId: 'B', id: 'P2', adminPath: [420000], status: 'OFFLINE', runtimeSource: 'SIMULATION', heartbeat: '2026-11-02T00:00:00Z' }),
      dev({ deviceId: 'C', id: 'P3', adminPath: [], status: 'RUNNING' }),
    ]);
    expect(unlocated).toBe(1);
    expect(clusters).toEqual([{ code: 420000, devices: 2, projects: 2, alarm: 1, attention: 1, real: 1, sim: 1, test: 0, latest: '2026-11-02T00:00:00Z' }]);
  });
  it('ring diameter stays in 56–74 px', () => {
    expect(ringRadius(1) * 2).toBe(56);
    expect(ringRadius(100000) * 2).toBeLessThanOrEqual(74);
  });
  it('overlapping rings are separated or folded, the heaviest keeps its anchor; ring budget is honoured', () => {
    const out = resolveCollisions([
      { code: 1, x: 100, y: 100, r: 30, weight: 10 },
      { code: 2, x: 105, y: 102, r: 30, weight: 2 },
      { code: 3, x: 400, y: 400, r: 30, weight: 1 },
    ], 30, 2);
    const a = out.find((p) => p.code === 1)!;
    expect([a.x, a.y, a.folded]).toEqual([100, 100, false]);
    expect(out.find((p) => p.code === 2)!.folded).toBe(true);
    expect(out.find((p) => p.code === 3)!.folded).toBe(false);
  });
});

describe('?view=atlas URL contract', () => {
  it('parses atlas, keeps 2d/3d, falls back to the build default', () => {
    expect(parseViewParam('atlas')).toBe('atlas');
    expect(parseViewParam('2d')).toBe('2d');
    expect(parseViewParam('3d', 'atlas')).toBe('3d');
    expect(parseViewParam(undefined, 'atlas')).toBe('atlas');
    expect(parseViewParam('x')).toBe('3d');
    expect(parseHomeQuery({ view: 'atlas', region: '420000' }).view).toBe('atlas');
  });
  it('omits ?view= for the default view and writes it otherwise', () => {
    const base = { regionPath: [], regionTarget: [420000], selectedId: null, selectedProjectId: null, status: 'all' };
    expect(homeQueryFor({ ...base, view: 'atlas', defaultView: 'atlas' }, {})!.query).toEqual({ region: '420000' });
    expect(homeQueryFor({ ...base, view: '3d', defaultView: 'atlas' }, {})!.query).toEqual({ region: '420000', view: '3d' });
    expect(homeQueryFor({ ...base, view: 'atlas' }, {})!.query).toEqual({ region: '420000', view: 'atlas' });
    expect(homeQueryFor({ ...base, view: '3d' }, {})!.query).toEqual({ region: '420000' });
  });
});

describe('atlas KPI cards', () => {
  it('six cards in design order; each a server field or explicit 未接入', () => {
    const k = atlasKpis(summary({ registered: 37, realConnected: 5, alarmReal: 2 }), { openWorkOrders: 4, maintenanceDue: 1, inspectionDue: 2 }, false);
    expect(k.map((x) => x.label)).toEqual(['在管行车', '在线', '运行异常', '今日自动作业量', '自动作业时长', '维护待办']);
    expect(k.map((x) => x.value)).toEqual([37, 5, 2, null, null, 4]);
    expect(k.filter((x) => x.na === '未接入').map((x) => x.id)).toEqual(['today-ops', 'auto-hours']);
    expect(k.find((x) => x.id === 'maintenance')!.to).toBe('/maintenance');
  });
  it('without data nothing becomes 0', () => {
    const k = atlasKpis(null, null, true);
    expect(k.every((x) => x.value === null)).toBe(true);
    expect(k.find((x) => x.id === 'maintenance')!.na).toBe('不可用');
  });
});

describe('R12 static assets', () => {
  const dir = new URL('../public/atlas/r12/', import.meta.url);
  it('the original art is byte-identical to the approved R12 image', () => {
    const sha = createHash('sha256').update(readFileSync(new URL('china-ice-relief-reference.png', dir))).digest('hex');
    expect(sha).toBe('9b619390bd9a9aae4bc365d6f4fda427f8928ca23c84758004addf9b075eb43a');
  });
  it('manifest hashes match every layer file; 34 provinces with unique codes', () => {
    const m = JSON.parse(readFileSync(new URL('atlas-manifest.json', dir), 'utf8')) as { files: Record<string, string> };
    for (const [f, h] of Object.entries(m.files)) expect(createHash('sha256').update(readFileSync(new URL(f, dir))).digest('hex')).toBe(h);
    const p = JSON.parse(readFileSync(new URL('provinces-artpx.json', dir), 'utf8')) as { provinces: { code: number }[] };
    expect(p.provinces).toHaveLength(34);
    expect(new Set(p.provinces.map((x) => x.code)).size).toBe(34);
  });
});
