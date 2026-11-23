// adcode → R12 art-pixel province (shape, label anchor). R12 data is ART PIXELS of the approved
// illustration, not longitude/latitude: business items are placed by their administrative code only
// (province level), never by projecting coordinates into the picture.
import type { Device } from '../../../data/types';

export type AtlasProvince = {
  code: number;
  name: string;
  /** SVG path in art pixels (even-odd), shared by hit-test, hover and selection — one geometry. */
  d: string;
  bbox: [number, number, number, number];
  /** Pole of inaccessibility in art pixels — label / cluster anchor. */
  anchor: [number, number];
  areaPx: number;
  /** Part of the outline is an R12 supplement (the original art has no white line there). */
  inferred: boolean;
};
export type AtlasData = {
  provinces: AtlasProvince[];
  supplementary: string[];
  patches: { file: string; x: number; y: number; w: number; h: number }[];
  artSha256: string;
  base: string;
};

/** Units too small to click reliably at country scale: extra transparent hit circle (highlight unchanged). */
export const SMALL_UNITS = new Set([110000, 120000, 310000, 810000, 820000]);

/** Province adcode of an administrative path / code (first level below the country). */
export function provinceOf(adminPath: readonly number[]): number | null {
  const c = adminPath[0];
  return typeof c === 'number' && c >= 110000 && c % 10000 === 0 ? c : null;
}

export type ProvinceCluster = {
  code: number;
  /** Distinct devices of the province in the current authorized + filtered set. */
  devices: number;
  /** Distinct projects. */
  projects: number;
  alarm: number;
  attention: number;
  real: number;
  sim: number;
  test: number;
  /** Latest presence time among the devices ('' = none). */
  latest: string;
};

/**
 * Province clusters from the map device list (authorized Inventory + Shadow, already filtered by the
 * store). Devices are de-duplicated by deviceId; a device without a province code is NOT placed.
 * Colors follow real states only: alarm = status ALARM, attention = OFFLINE / MAINTENANCE.
 */
export function provinceClusters(devices: readonly Device[]): { clusters: ProvinceCluster[]; unlocated: number } {
  const map = new Map<number, ProvinceCluster & { ids: Set<string>; pids: Set<string> }>();
  const seen = new Set<string>();
  let unlocated = 0;
  for (const d of devices) {
    if (seen.has(d.deviceId)) continue;
    seen.add(d.deviceId);
    const code = provinceOf(d.adminPath);
    if (code === null) {
      unlocated++;
      continue;
    }
    let c = map.get(code);
    if (!c) {
      c = { code, devices: 0, projects: 0, alarm: 0, attention: 0, real: 0, sim: 0, test: 0, latest: '', ids: new Set(), pids: new Set() };
      map.set(code, c);
    }
    c.ids.add(d.deviceId);
    c.pids.add(d.id);
    if (d.status === 'ALARM') c.alarm++;
    else if (d.status === 'OFFLINE' || d.status === 'MAINTENANCE') c.attention++;
    if (d.runtimeSource === 'REAL') c.real++;
    else if (d.runtimeSource === 'SIMULATION') c.sim++;
    else if (d.runtimeSource === 'TEST') c.test++;
    if (d.heartbeat && d.heartbeat > c.latest) c.latest = d.heartbeat;
  }
  const clusters = [...map.values()].map(({ ids, pids, ...c }) => ({ ...c, devices: ids.size, projects: pids.size }));
  clusters.sort((a, b) => a.code - b.code);
  return { clusters, unlocated };
}

/** Ring radius (screen px) for a count: 28–37 px → 56–74 px diameter (task §4.1). */
export function ringRadius(n: number): number {
  return Math.round(28 + Math.min(9, Math.log2(Math.max(1, n)) * 1.6));
}

/**
 * Greedy collision resolution on screen: when two rings overlap, the smaller one is nudged away along
 * the line between centers (at most `maxShift` px); if it still overlaps it is folded into a compact
 * dot. The anchor stays visible through a leader line so the province is never ambiguous.
 */
export type Placed = { code: number; ax: number; ay: number; x: number; y: number; r: number; folded: boolean };
export function resolveCollisions(items: { code: number; x: number; y: number; r: number; weight: number }[], maxShift = 46, maxRings = Infinity): Placed[] {
  const order = [...items].sort((a, b) => b.weight - a.weight);
  const out: Placed[] = [];
  for (const it of order) {
    let x = it.x, y = it.y, folded = false;
    for (let pass = 0; pass < 4; pass++) {
      let moved = false;
      for (const p of out) {
        if (p.folded) continue;
        const dx = x - p.x, dy = y - p.y, dist = Math.hypot(dx, dy) || 0.01, need = p.r + it.r + 4;
        if (dist < need) {
          const k = (need - dist) / dist;
          x += dx * k;
          y += dy * k;
          moved = true;
        }
      }
      if (!moved) break;
    }
    const rings = out.filter((p) => !p.folded).length;
    if (rings >= maxRings || Math.hypot(x - it.x, y - it.y) > maxShift) {
      x = it.x;
      y = it.y;
      folded = true;
    }
    out.push({ code: it.code, ax: it.x, ay: it.y, x, y, r: folded ? 6 : it.r, folded });
  }
  return out;
}

let cache: Promise<AtlasData> | undefined;
/** Loads the static R12 layer files once (public/atlas/r12, cacheable, never bundled into JS). */
export function loadAtlas(): Promise<AtlasData> {
  if (!cache) {
    const base = `${import.meta.env.BASE_URL}atlas/r12/`;
    cache = Promise.all([
      fetch(base + 'atlas-manifest.json').then((r) => (r.ok ? r.json() : Promise.reject(new Error('沙盘资源清单缺失')))),
      fetch(base + 'provinces-artpx.json').then((r) => (r.ok ? r.json() : Promise.reject(new Error('省界数据缺失')))),
      fetch(base + 'supplementary-white-lines.json').then((r) => (r.ok ? r.json() : Promise.reject(new Error('补线数据缺失')))),
    ])
      .then(([m, p, s]) => ({
        provinces: (p as { provinces: AtlasProvince[] }).provinces,
        supplementary: s as string[],
        patches: (m as { patches: AtlasData['patches'] }).patches,
        artSha256: (m as { artSha256: string }).artSha256,
        base,
      }))
      .catch((e) => {
        cache = undefined;
        throw e;
      });
  }
  return cache;
}
