<script setup lang="ts">
// R13 首页冰蓝数字沙盘（R12 已批准视觉）。图层：
//   L1 原画 PNG（字节未改，sha 9b619390…）  L2 两处局部修线贴图  L3 补线（推定省界）
//   L4 hover / selected（同一 path 命中与描边，线宽与辉光为屏幕像素恒定）  L5 省级设备聚合环（真实授权数据）
// 业务状态全部走 operations store（regionTarget / selectedId / selectedProjectId / status / focusRequest）；
// 本组件只持有视觉局部状态：camera / hovered / 图层开关 / 当前浮卡。
import { computed, onMounted, onUnmounted, ref, shallowRef, watch } from 'vue';
import { storeToRefs } from 'pinia';
import { Minus, Plus, Maximize2, Minimize2, RotateCcw, Layers, Map as MapIcon, Crosshair, AlertTriangle, X } from 'lucide-vue-next';
import { useOperations } from '../../../stores/operations';
import { sceneProvider } from '../../../scene/provider';
import { formatCloudTime } from '../../../cloud/format';
import { statusText, statusColor, type Device } from '../../../data/types';
import type { OperationsSummary } from '../../../../../../contracts/typescript/types.gen';
import type { HomeDataState } from '../../../scene/home-metrics';
import { VIEW_BOX, fitBox, scaleLimits, zoomAt, clampPan, toScreen, toArt, UPSCALE_HINT, type Camera, type Insets, type ViewName } from './AtlasCamera';
import { loadAtlas, provinceClusters, ringRadius, resolveCollisions, provinceOf, SMALL_UNITS, type AtlasData, type AtlasProvince } from './AtlasRegionAdapter';

const props = defineProps<{ demo: boolean; summary: OperationsSummary | null; state: HomeDataState }>();
const store = useOperations();
const { regionTarget, selectedId, selectedProjectId, status, visibleDevices } = storeToRefs(store);

// ---------- data ----------
const atlas = shallowRef<AtlasData | null>(null);
const loadError = ref('');
function load() {
  loadError.value = '';
  loadAtlas().then((a) => (atlas.value = a)).catch((e: Error) => (loadError.value = e.message));
}
const byCode = computed(() => new Map((atlas.value?.provinces ?? []).map((p) => [p.code, p])));
const hitOrder = computed(() => [...(atlas.value?.provinces ?? [])].sort((a, b) => b.areaPx - a.areaPx));
const smallUnits = computed(() => (atlas.value?.provinces ?? []).filter((p) => SMALL_UNITS.has(p.code)));

// ---------- camera (visual-only state) ----------
const stage = ref<HTMLElement | null>(null);
const size = ref({ w: 0, h: 0 });
const cam = ref<Camera>({ s: 1, tx: 0, ty: 0 });
const view = ref<ViewName | null>('full');
const flying = ref(false);
const reduced = typeof matchMedia === 'function' && matchMedia('(prefers-reduced-motion: reduce)').matches;
// Toolbar sits on top; on wide stages the alarm summary reserves the lower-right corner.
const insets = computed<Insets>(() => ({
  top: size.value.w < 769 ? 60 : 56,
  right: size.value.w >= 1100 ? 40 : 0,
  // ≤768：省份/设备卡为底部抽屉（≈52% 高度），取景避开它
  bottom: size.value.w < 769 && (regionTarget.value.length || selectedId.value || selectedProjectId.value) ? size.value.h * 0.5 : 8,
  left: 0,
}));
const lim = computed(() => scaleLimits(size.value, insets.value));
function setCam(c: Camera, animate = false) {
  if (animate && !reduced) {
    flying.value = true;
    window.setTimeout(() => (flying.value = false), 460);
  }
  cam.value = clampPan(c, size.value);
}
function setView(name: ViewName, animate = true) {
  view.value = name;
  setCam(fitBox(VIEW_BOX[name], size.value, name === 'full' ? 16 : 8, insets.value), animate);
}
function customCam() {
  view.value = null;
}
function zoomBy(k: number) {
  setCam(zoomAt(cam.value, size.value.w / 2, (size.value.h + insets.value.top) / 2, k, lim.value), true);
  customCam();
}
const CARD_W = 400;
function flyToProvince(p: AtlasProvince) {
  const side = size.value.w >= 900 ? CARD_W + 40 : 0;
  const pad = Math.max(36, Math.min(size.value.w, size.value.h) * 0.12);
  const fit = fitBox(p.bbox, size.value, pad, { ...insets.value, right: insets.value.right + side });
  // 不超过 2.2× 全国 fit：原画只有 1536 px，过度放大只会模糊，不伪造细节。
  const s = Math.min(lim.value.fit * 2.2, Math.max(lim.value.fit * 1.15, fit.s));
  const cx = (p.bbox[0] + p.bbox[2]) / 2, cy = (p.bbox[1] + p.bbox[3]) / 2;
  const sx = (size.value.w - side) / 2, sy = (size.value.h - insets.value.bottom + insets.value.top) / 2;
  setCam({ s, tx: sx - cx * s, ty: sy - cy * s }, true);
  customCam();
}
const upscaled = computed(() => cam.value.s > UPSCALE_HINT);
const sceneStyle = computed(() => ({ transform: `translate(${cam.value.tx}px,${cam.value.ty}px) scale(${cam.value.s})`, '--inv': String(1 / cam.value.s) }));

// ---------- selection: business state from the store ----------
const regionCode = computed(() => provinceOf(regionTarget.value));
const hovered = ref<number | null>(null);
const selectedDevice = computed(() => (selectedId.value ? sceneProvider.devices.value.find((d) => d.deviceId === selectedId.value) ?? null : null));
const selectedProject = computed(() => (selectedProjectId.value ? sceneProvider.projects.value.find((p) => p.id === selectedProjectId.value) ?? null : null));
/** Province outlined: the selected region, else the province of the selected device/project (only the outline). */
const highlight = computed(() => regionCode.value ?? provinceOf(selectedDevice.value?.adminPath ?? selectedProject.value?.adminPath ?? []));
const ripple = ref<{ x: number; y: number; k: number } | null>(null);
let rippleSeq = 0;
function selectProvince(code: number | null, at?: [number, number]) {
  if (code !== null && code === regionCode.value) code = null; // 同省再次点击 = 取消
  store.select(null);
  store.navigateRegion(code === null ? [] : [code]);
  if (code !== null && at && !reduced) {
    const k = ++rippleSeq;
    ripple.value = { x: at[0], y: at[1], k };
    window.setTimeout(() => ripple.value?.k === k && (ripple.value = null), 650);
  }
}
watch(regionCode, (c, old) => {
  if (c !== null && byCode.value.get(c) && c !== old) flyToProvince(byCode.value.get(c)!);
  // 取消省份（再次点击 / 空白 / Esc / Back）→ 回到全国镜头，不停留在放大的省份
  else if (c === null && old !== null) setView('full');
});
// Deep links / list clicks (requestFocus): select and outline the province; never invent a point.
watch(
  () => store.focusRequest?.seq,
  () => {
    const req = store.focusRequest;
    if (!req) return;
    store.focusRequest = null;
    if (req.kind === 'device') {
      const d = sceneProvider.devices.value.find((x) => x.deviceId === req.id);
      if (d) store.select(d.deviceId);
    } else if (sceneProvider.projects.value.some((p) => p.id === req.id)) store.selectProject(req.id);
  },
  { immediate: true }
);
// The atlas is a country-level art map: it reports the province level only. Deeper URL regions keep the
// province highlighted and the numbers follow the requested region (regionPath = target).
watch(
  () => regionTarget.value.join(','),
  () => {
    const t = [...regionTarget.value];
    store.regionPath = t;
    const p = t.length ? byCode.value.get(t[0]!) : null;
    store.regionStack = p ? [store.regionStack[0]!, { adcode: p.code, name: p.name, level: 'province' }] : [store.regionStack[0]!];
    store.sceneState = t.length ? 'REGION_IDLE' : 'COUNTRY_IDLE';
  },
  { immediate: true }
);
watch(atlas, () => {
  // names for a deep-linked region once the data arrives
  const t = regionTarget.value;
  if (t.length && byCode.value.get(t[0]!)) store.regionStack = [store.regionStack[0]!, { adcode: t[0]!, name: byCode.value.get(t[0]!)!.name, level: 'province' }];
});

// ---------- clusters (L5) ----------
const layers = ref({ clusters: true, labels: true, glow: true });
const layerMenu = ref(false);
const clusterData = computed(() => provinceClusters(visibleDevices.value));
const regionCounts = computed(() => {
  const s = props.summary;
  if (props.demo || !s || s.scope.region !== null) return null;
  return new Map(s.regions.map((r) => [r.adcode, r]));
});
const placed = computed(() => {
  if (!layers.value.clusters || !atlas.value || !size.value.w) return [];
  const items = clusterData.value.clusters.flatMap((c) => {
    const p = byCode.value.get(c.code);
    if (!p) return [];
    const [x, y] = toScreen(cam.value, p.anchor[0], p.anchor[1]);
    return [{ code: c.code, x, y, r: ringRadius(c.devices), weight: c.code === highlight.value ? 1e9 : c.devices }];
  });
  // 全国镜头下山体优先：屏幕上约每 150×150 px 只放一个完整聚合环，其余折叠成小点（放大后自动展开）。
  const budget = Math.max(6, Math.floor((size.value.w * size.value.h) / 22500 / 4.5));
  return resolveCollisions(items, 30, budget);
});
const clusterOf = computed(() => new Map(clusterData.value.clusters.map((c) => [c.code, c])));
function ringArcs(code: number) {
  const c = clusterOf.value.get(code)!;
  const C = 2 * Math.PI * 0.82 * 50; // ring in a 100×100 viewBox, r=41
  const alarm = c.alarm / c.devices, att = c.attention / c.devices;
  return { C, alarm: alarm * C, att: att * C, ok: (1 - alarm - att) * C };
}

// ---------- cards (one primary card at a time) ----------
type Card = { kind: 'region'; code: number } | { kind: 'project'; id: string } | { kind: 'device'; id: string } | null;
const card = computed<Card>(() => {
  if (selectedId.value) return { kind: 'device', id: selectedId.value };
  if (selectedProjectId.value) return { kind: 'project', id: selectedProjectId.value };
  if (regionCode.value !== null) return { kind: 'region', code: regionCode.value };
  return null;
});
const cardProvince = computed(() => {
  const c = card.value;
  if (!c) return null;
  const code = c.kind === 'region' ? c.code : provinceOf((c.kind === 'device' ? selectedDevice.value?.adminPath : selectedProject.value?.adminPath) ?? []);
  return code !== null ? byCode.value.get(code) ?? null : null;
});
const regionDevices = computed(() => (cardProvince.value ? visibleDevices.value.filter((d) => provinceOf(d.adminPath) === cardProvince.value!.code) : []));
const regionProjects = computed(() => {
  const m = new Map<string, { id: string; name: string; label: string; total: number; alarm: number; latest: string }>();
  for (const d of regionDevices.value) {
    const e = m.get(d.id) ?? { id: d.id, name: d.projectName, label: d.locationLabel, total: 0, alarm: 0, latest: '' };
    e.total++;
    if (d.status === 'ALARM') e.alarm++;
    if (d.heartbeat > e.latest) e.latest = d.heartbeat;
    m.set(d.id, e);
  }
  return [...m.values()].sort((a, b) => b.alarm - a.alarm || b.total - a.total);
});
/**
 * 省份服务端统计：当前统计范围就是该省（选省后 summary 以 ?region= 请求）→ 直接取 metrics；
 * 统计范围是全国 → 取 regions[] 中该省；都不是（尚未返回 / 范围不同）→ null，显示「—」，绝不写 0。
 */
const regionServer = computed(() => {
  const p = cardProvince.value, s = props.summary;
  if (!p || props.demo || !s) return null;
  if (s.scope.region === p.code)
    return { registered: s.metrics.assets.registered, realConnected: s.metrics.real.connected, realAlarmDevices: s.metrics.alarm.devices.REAL };
  if (s.scope.region === null) return regionCounts.value?.get(p.code) ?? { registered: 0, realConnected: 0, realAlarmDevices: 0 };
  return null;
});
const projectDevices = computed(() => (selectedProject.value ? sceneProvider.devices.value.filter((d) => d.id === selectedProject.value!.id) : []));
/** Card anchored next to the province anchor, flipped/clamped inside the stage, away from the toolbar. */
const cardPos = computed(() => {
  const p = cardProvince.value;
  const W = Math.min(CARD_W, size.value.w - 24);
  if (!p || size.value.w < 769) return { mode: 'sheet' as const, x: 0, y: 0, w: W };
  const [x0, y0] = toScreen(cam.value, p.bbox[0], p.bbox[1]);
  const [x1, y1] = toScreen(cam.value, p.bbox[2], p.bbox[3]);
  const gap = 28;
  let x = x1 + gap;
  if (x + W > size.value.w - 12) x = x0 - gap - W; // 右侧放不下 → 左侧
  if (x < 12) x = size.value.w - W - 12; // 两侧都放不下（省份很大）→ 贴右
  const y = Math.max(insets.value.top + 8, Math.min((y0 + y1) / 2 - 150, size.value.h - 360));
  return { mode: 'float' as const, x, y, w: W };
});
function closeCard() {
  if (selectedId.value || selectedProjectId.value) store.select(null);
  else selectProvince(null);
}
function openProject(id: string) {
  store.selectProject(id);
}
function openDevice(id: string) {
  store.select(id);
}

// ---------- pointer handling ----------
const drag = { on: false, moved: false, x: 0, y: 0, cam: cam.value, id: -1 };
const pointers = new Map<number, [number, number]>();
let pinch: { d: number; cx: number; cy: number } | null = null;
function local(e: { clientX: number; clientY: number }): [number, number] {
  const r = stage.value!.getBoundingClientRect();
  return [e.clientX - r.left, e.clientY - r.top];
}
function codeAt(e: PointerEvent): number | null {
  const t = document.elementFromPoint(e.clientX, e.clientY) as Element | null;
  const v = t?.getAttribute?.('data-code');
  return v ? Number(v) : null;
}
function onDown(e: PointerEvent) {
  if ((e.target as Element).closest('.atlas-ui')) return;
  stage.value!.setPointerCapture?.(e.pointerId);
  pointers.set(e.pointerId, local(e));
  if (pointers.size === 2) {
    const [a, b] = [...pointers.values()] as [[number, number], [number, number]];
    pinch = { d: Math.hypot(a[0] - b[0], a[1] - b[1]), cx: (a[0] + b[0]) / 2, cy: (a[1] + b[1]) / 2 };
    drag.on = false;
    drag.moved = true;
    return;
  }
  Object.assign(drag, { on: true, moved: false, x: e.clientX, y: e.clientY, cam: cam.value, id: e.pointerId });
}
function onMove(e: PointerEvent) {
  if (pointers.has(e.pointerId)) pointers.set(e.pointerId, local(e));
  if (pinch && pointers.size === 2) {
    const [a, b] = [...pointers.values()] as [[number, number], [number, number]];
    const d = Math.hypot(a[0] - b[0], a[1] - b[1]);
    const cx = (a[0] + b[0]) / 2, cy = (a[1] + b[1]) / 2;
    const moved = { ...cam.value, tx: cam.value.tx + cx - pinch.cx, ty: cam.value.ty + cy - pinch.cy };
    setCam(zoomAt(moved, cx, cy, d / pinch.d, lim.value));
    pinch = { d, cx, cy };
    customCam();
    return;
  }
  if (drag.on) {
    const dx = e.clientX - drag.x, dy = e.clientY - drag.y;
    if (!drag.moved && Math.hypot(dx, dy) > 5) {
      drag.moved = true;
      hovered.value = null;
      customCam();
    }
    if (drag.moved) setCam({ s: drag.cam.s, tx: drag.cam.tx + dx, ty: drag.cam.ty + dy });
    return;
  }
  if (e.pointerType === 'mouse') hovered.value = codeAt(e);
}
function onUp(e: PointerEvent) {
  pointers.delete(e.pointerId);
  if (pointers.size < 2) pinch = null;
  if (drag.on && !drag.moved && e.type === 'pointerup') {
    const target = document.elementFromPoint(e.clientX, e.clientY) as Element | null;
    if (!target?.closest('.atlas-ui')) {
      const code = codeAt(e);
      const [lx, ly] = local(e);
      selectProvince(code, code !== null ? toArt(cam.value, lx, ly) : undefined);
    }
  }
  if (pointers.size === 0) drag.on = false;
}
function onWheel(e: WheelEvent) {
  e.preventDefault();
  const [x, y] = local(e);
  setCam(zoomAt(cam.value, x, y, Math.exp(-e.deltaY * (e.deltaMode === 1 ? 0.05 : 0.0016)), lim.value));
  customCam();
}

// ---------- keyboard / fullscreen ----------
const full = ref(false);
async function toggleFull() {
  if (document.fullscreenElement) await document.exitFullscreen().catch(() => undefined);
  else await stage.value?.requestFullscreen?.().catch(() => undefined);
}
function onFs() {
  full.value = document.fullscreenElement === stage.value;
}
function onKey(e: KeyboardEvent) {
  if (e.key !== 'Escape') return;
  // While in fullscreen the browser consumes Esc to exit it — that press must not also clear a selection.
  if (document.fullscreenElement) return;
  if (layerMenu.value) layerMenu.value = false;
  else if (selectedId.value || selectedProjectId.value) store.select(null);
  else if (regionTarget.value.length) store.navigateRegion(regionTarget.value.slice(0, -1));
}

// ---------- toolbar actions ----------
function toCountry() {
  if (regionTarget.value.length || selectedId.value || selectedProjectId.value) {
    store.select(null);
    store.navigateRegion([]);
  }
  setView('full');
}
function toggleAlarmOnly() {
  status.value = status.value === 'ALARM' ? 'all' : 'ALARM';
}
const pickProvince = (e: Event) => {
  const v = Number((e.target as HTMLSelectElement).value);
  selectProvince(v || null);
};
const provinceOptions = computed(() => [...(atlas.value?.provinces ?? [])].sort((a, b) => a.code - b.code));

// ---------- lifecycle ----------
let ro: ResizeObserver | null = null;
onMounted(() => {
  load();
  ro = new ResizeObserver(([entry]) => {
    const r = entry!.contentRect;
    const first = !size.value.w;
    size.value = { w: r.width, h: r.height };
    if (first || view.value) {
      if (regionCode.value !== null && byCode.value.get(regionCode.value)) flyToProvince(byCode.value.get(regionCode.value)!);
      else setView(view.value ?? 'full', false);
    } else setCam(cam.value);
  });
  ro.observe(stage.value!);
  window.addEventListener('keydown', onKey);
  document.addEventListener('fullscreenchange', onFs);
  const w = window as unknown as Record<string, unknown>;
  w.__atlas = {
    camera: () => ({ ...cam.value, view: view.value, w: size.value.w, h: size.value.h }),
    anchorOf: (code: number) => {
      const p = byCode.value.get(code);
      if (!p || !stage.value) return null;
      const r = stage.value.getBoundingClientRect();
      const [x, y] = toScreen(cam.value, p.anchor[0], p.anchor[1]);
      return [x + r.left, y + r.top];
    },
    clusters: () => placed.value.map((p) => ({ ...p, ...clusterOf.value.get(p.code) })),
    artSha: () => atlas.value?.artSha256 ?? null,
    ready: () => !!atlas.value && !!size.value.w,
  };
});
watch(atlas, (a) => {
  if (a && regionCode.value !== null && byCode.value.get(regionCode.value)) flyToProvince(byCode.value.get(regionCode.value)!);
});
onUnmounted(() => {
  ro?.disconnect();
  window.removeEventListener('keydown', onKey);
  document.removeEventListener('fullscreenchange', onFs);
  delete (window as unknown as Record<string, unknown>).__atlas;
});

const sourceText = (d: Device) => (d.runtimeSource === 'REAL' ? 'REAL 真实现场' : d.runtimeSource === 'SIMULATION' ? 'SIM 模拟' : d.runtimeSource === 'TEST' ? 'TEST 测试' : '无运行身份');
const time = (s: string) => (s ? formatCloudTime(s) : '—');
const dash = (v: number) => (Number.isFinite(v) ? String(v) : '—');
</script>

<template>
  <div
    ref="stage"
    class="atlas-stage"
    :class="{ flying, full }"
    data-testid="spatial-atlas"
    :data-region="regionCode ?? 100000"
    :data-view="view ?? 'custom'"
    aria-label="冰蓝数字沙盘：拖动平移、滚轮缩放、点击省份"
    @pointerdown="onDown"
    @pointermove="onMove"
    @pointerup="onUp"
    @pointercancel="onUp"
    @pointerleave="hovered = null"
    @wheel="onWheel"
  >
    <p v-if="loadError" class="atlas-state" role="alert">沙盘底图加载失败：{{ loadError }} <button type="button" class="atlas-ui atlas-btn" @click="load">重试</button></p>
    <p v-else-if="!atlas" class="atlas-state" aria-busy="true">正在加载冰蓝沙盘底图…</p>
    <div v-if="atlas" class="atlas-scene" :style="sceneStyle">
      <img class="atlas-art" :src="atlas.base + 'china-ice-relief-reference.png'" width="1536" height="1024" alt="中国冰蓝浮雕原画（像素未修改）" draggable="false" decoding="async" />
      <img v-for="p in atlas.patches" :key="p.file" class="atlas-patch" :src="atlas.base + p.file" :style="{ left: p.x + 'px', top: p.y + 'px', width: p.w + 'px', height: p.h + 'px' }" alt="" draggable="false" />
      <svg class="atlas-svg" viewBox="0 0 1536 1024" width="1536" height="1024">
        <defs>
          <filter id="atlas-glow" x="-30%" y="-30%" width="160%" height="160%"><feGaussianBlur :stdDeviation="(4 / cam.s).toFixed(3)" /></filter>
          <filter id="atlas-line-soft" x="-5%" y="-5%" width="110%" height="110%"><feGaussianBlur stdDeviation=".45" /></filter>
        </defs>
        <g class="atlas-supp"><path v-for="(d, i) in atlas.supplementary" :key="i" :d="d" /></g>
        <g v-if="hovered !== null && hovered !== highlight && byCode.get(hovered)" class="atlas-hover">
          <path :d="byCode.get(hovered)!.d" fill-rule="evenodd" />
        </g>
        <g v-if="highlight !== null && byCode.get(highlight)" :key="highlight" class="atlas-sel" :class="{ outline: regionCode === null, noglow: !layers.glow }" :data-selected="highlight">
          <path class="glow" :d="byCode.get(highlight)!.d" fill-rule="evenodd" />
          <path class="fill" :d="byCode.get(highlight)!.d" fill-rule="evenodd" />
          <path class="edge" :d="byCode.get(highlight)!.d" fill-rule="evenodd" />
          <path class="liner" :d="byCode.get(highlight)!.d" fill-rule="evenodd" />
        </g>
        <circle v-if="ripple" :key="ripple.k" class="atlas-ripple" :cx="ripple.x" :cy="ripple.y" :r="46 / cam.s" :style="{ transformOrigin: ripple.x + 'px ' + ripple.y + 'px' }" />
        <g class="atlas-hit">
          <path v-for="p in hitOrder" :key="p.code" :d="p.d" fill-rule="evenodd" :data-code="p.code"><title>{{ p.name }}</title></path>
          <circle v-for="p in smallUnits" :key="'h' + p.code" :cx="p.anchor[0]" :cy="p.anchor[1]" :r="11 / cam.s" :data-code="p.code" />
        </g>
      </svg>
    </div>

    <!-- L5 province clusters (screen space: constant size, DOM count ≤ 34) -->
    <div v-if="atlas" class="atlas-clusters">
      <template v-for="p in placed" :key="p.code">
        <svg v-if="!p.folded && (p.x !== p.ax || p.y !== p.ay)" class="atlas-leader" :style="{ left: Math.min(p.x, p.ax) + 'px', top: Math.min(p.y, p.ay) + 'px' }" :width="Math.abs(p.x - p.ax) + 2" :height="Math.abs(p.y - p.ay) + 2">
          <line :x1="p.x < p.ax ? Math.abs(p.x - p.ax) : 0" :y1="p.y < p.ay ? Math.abs(p.y - p.ay) : 0" :x2="p.x < p.ax ? 0 : Math.abs(p.x - p.ax)" :y2="p.y < p.ay ? 0 : Math.abs(p.y - p.ay)" />
        </svg>
        <button
          type="button"
          class="atlas-ui atlas-ring"
          :class="{ folded: p.folded, alarm: clusterOf.get(p.code)!.alarm > 0, active: highlight === p.code }"
          :style="{ left: p.x + 'px', top: p.y + 'px', width: p.r * 2 + 'px', height: p.r * 2 + 'px' }"
          :data-cluster="p.code"
          :aria-label="`${byCode.get(p.code)?.name} ${clusterOf.get(p.code)!.devices} 台设备${clusterOf.get(p.code)!.alarm ? '，告警 ' + clusterOf.get(p.code)!.alarm : ''}`"
          @click.stop="selectProvince(p.code === regionCode ? null : p.code)"
        >
          <svg v-if="!p.folded" viewBox="0 0 100 100" aria-hidden="true">
            <circle class="track" cx="50" cy="50" r="41" />
            <circle class="ok" cx="50" cy="50" r="41" :stroke-dasharray="`${ringArcs(p.code).ok} ${ringArcs(p.code).C}`" />
            <circle v-if="ringArcs(p.code).att" class="att" cx="50" cy="50" r="41" :stroke-dasharray="`${ringArcs(p.code).att} ${ringArcs(p.code).C}`" :stroke-dashoffset="-ringArcs(p.code).ok" />
            <circle v-if="ringArcs(p.code).alarm" class="bad" cx="50" cy="50" r="41" :stroke-dasharray="`${ringArcs(p.code).alarm} ${ringArcs(p.code).C}`" :stroke-dashoffset="-(ringArcs(p.code).ok + ringArcs(p.code).att)" />
          </svg>
          <b v-if="!p.folded">{{ clusterOf.get(p.code)!.devices }}</b>
          <small v-if="!p.folded && layers.labels">{{ byCode.get(p.code)?.name.replace(/(省|市|自治区|壮族|回族|维吾尔|特别行政区)+$/g, '') }}</small>
        </button>
      </template>
    </div>

    <!-- Toolbar -->
    <div class="atlas-ui atlas-toolbar" role="toolbar" aria-label="沙盘工具栏">
      <button type="button" class="atlas-btn" :class="{ on: view === 'full' && regionCode === null }" data-testid="atlas-country" @click="toCountry"><MapIcon :size="14" />全国</button>
      <button type="button" class="atlas-btn" :class="{ on: view === 'east' }" data-testid="atlas-east" title="只切换镜头，不改变统计范围" @click="setView('east')">东部聚焦</button>
      <label class="atlas-select"><span class="sr-only">行政区</span>
        <select data-testid="atlas-province" aria-label="行政区" :value="regionCode ?? ''" @change="pickProvince">
          <option value="">行政区（34）</option>
          <option v-for="p in provinceOptions" :key="p.code" :value="p.code">{{ p.name }}</option>
        </select>
      </label>
      <span class="atlas-sep"></span>
      <button type="button" class="atlas-btn" :class="{ on: layers.clusters }" :aria-pressed="layers.clusters" data-testid="atlas-clusters-toggle" title="只改变地图显示，不改变指标" @click="layers.clusters = !layers.clusters"><Crosshair :size="14" />设备聚合</button>
      <button type="button" class="atlas-btn" :class="{ on: status === 'ALARM' }" :aria-pressed="status === 'ALARM'" data-testid="atlas-alarm-only" @click="toggleAlarmOnly"><AlertTriangle :size="14" />仅看异常</button>
      <div class="atlas-layer-wrap">
        <button type="button" class="atlas-btn" :class="{ on: layerMenu }" :aria-expanded="layerMenu" data-testid="atlas-layers" @click="layerMenu = !layerMenu"><Layers :size="14" />图层</button>
        <div v-if="layerMenu" class="atlas-layer-menu" role="menu" data-testid="atlas-layer-menu">
          <label><input v-model="layers.clusters" type="checkbox" />省级设备聚合</label>
          <label><input v-model="layers.labels" type="checkbox" />聚合标签</label>
          <label><input v-model="layers.glow" type="checkbox" />选中光效</label>
          <p>冰蓝原画为锁定底图，不可关闭</p>
        </div>
      </div>
      <span class="atlas-sep"></span>
      <button type="button" class="atlas-btn icon" aria-label="放大" data-testid="atlas-zoom-in" @click="zoomBy(1.35)"><Plus :size="14" /></button>
      <button type="button" class="atlas-btn icon" aria-label="缩小" data-testid="atlas-zoom-out" @click="zoomBy(1 / 1.35)"><Minus :size="14" /></button>
      <button type="button" class="atlas-btn icon" aria-label="归位" title="归位：只重置镜头，不清除筛选与选中" data-testid="atlas-reset" @click="setView(regionCode !== null ? 'full' : 'full')"><RotateCcw :size="14" /></button>
      <button type="button" class="atlas-btn icon" :aria-label="full ? '退出全屏' : '全屏'" data-testid="atlas-fullscreen" @click="toggleFull"><Minimize2 v-if="full" :size="14" /><Maximize2 v-else :size="14" /></button>
    </div>

    <!-- Primary card (one at a time): device > project > region -->
    <section
      v-if="card && atlas"
      class="atlas-ui atlas-card"
      :class="cardPos.mode"
      :style="cardPos.mode === 'float' ? { left: cardPos.x + 'px', top: cardPos.y + 'px', width: cardPos.w + 'px' } : {}"
      :data-card="card.kind"
      data-testid="atlas-card"
      role="dialog"
      :aria-label="card.kind === 'device' ? '设备详情' : card.kind === 'project' ? '项目详情' : '省份摘要'"
    >
      <button type="button" class="atlas-card-close" aria-label="关闭" @click="closeCard"><X :size="14" /></button>

      <template v-if="card.kind === 'device'">
        <template v-if="selectedDevice">
          <div class="atlas-device-head">
            <div class="atlas-photo" aria-label="设备照片未接入">
              <svg viewBox="0 0 64 48" aria-hidden="true"><path d="M4 10h56M10 10v34M54 10v34M22 10v12m0 0h20m-20 0v6l10 8 10-8v-6" /></svg>
              <span>照片未接入</span>
            </div>
            <div>
              <h3>{{ selectedDevice.deviceName || selectedDevice.deviceId }}</h3>
              <p class="muted">{{ selectedDevice.projectName }} · {{ cardProvince?.name ?? '无空间位置' }}</p>
              <span class="atlas-status" :style="{ '--c': statusColor[selectedDevice.status] }">{{ statusText[selectedDevice.status] }}</span>
              <span class="atlas-source" :data-source="selectedDevice.runtimeSource ?? 'NONE'">{{ sourceText(selectedDevice) }}</span>
            </div>
          </div>
          <dl class="atlas-dl">
            <dt>设备编号</dt><dd data-testid="atlas-device-id">{{ selectedDevice.deviceId }}</dd>
            <dt>型号</dt><dd>{{ selectedDevice.craneModel || '—' }}</dd>
            <dt>额定起重量</dt><dd>{{ dash(selectedDevice.ratedCapacityT) }}{{ Number.isFinite(selectedDevice.ratedCapacityT) ? ' t' : '' }}</dd>
            <dt>最后通信</dt><dd>{{ time(selectedDevice.heartbeat) }}</dd>
            <dt>位置精度</dt><dd>省级行政区定位，非设备精确坐标</dd>
          </dl>
          <div class="atlas-actions">
            <RouterLink v-if="!demo" class="atlas-btn primary" :to="'/assets/' + encodeURIComponent(selectedDevice.deviceId)" data-testid="atlas-view-device">查看设备</RouterLink>
            <button type="button" class="atlas-btn" @click="openProject(selectedDevice.id)">所属项目</button>
            <RouterLink v-if="!demo && selectedDevice.status === 'ALARM'" class="atlas-btn" to="/alarms">告警中心</RouterLink>
          </div>
        </template>
        <p v-else class="muted">设备不在当前授权数据中。</p>
      </template>

      <template v-else-if="card.kind === 'project'">
        <h3>{{ selectedProject?.projectName ?? card.id }}</h3>
        <p class="muted">{{ selectedProject ? [selectedProject.province, selectedProject.city, selectedProject.county].filter(Boolean).join(' ') || '无行政区（未定位）' : '暂无 Inventory 空间数据' }}</p>
        <dl v-if="selectedProject" class="atlas-dl">
          <dt>设备总数</dt><dd>{{ projectDevices.length }} 台</dd>
          <dt>告警</dt><dd>{{ projectDevices.filter((d) => d.status === 'ALARM').length }} 台</dd>
          <dt>最新数据</dt><dd>{{ time(projectDevices.map((d) => d.heartbeat).sort().at(-1) ?? '') }}</dd>
        </dl>
        <div class="atlas-list">
          <button v-for="d in projectDevices.slice(0, 6)" :key="d.deviceId" type="button" class="atlas-row" :data-device-id="d.deviceId" @click="openDevice(d.deviceId)">
            <i :style="{ background: statusColor[d.status] }"></i><span>{{ d.deviceName || d.deviceId }}</span><em>{{ statusText[d.status] }}</em>
          </button>
          <p v-if="selectedProject && !projectDevices.length" class="muted">该项目暂无登记设备。</p>
        </div>
        <div class="atlas-actions">
          <RouterLink v-if="!demo" class="atlas-btn" :to="{ path: '/devices', query: { project: card.id } }">设备列表</RouterLink>
          <RouterLink v-if="!demo" class="atlas-btn" to="/projects">项目中心</RouterLink>
        </div>
      </template>

      <template v-else-if="cardProvince">
        <h3>{{ cardProvince.name }}<small v-if="cardProvince.inferred" class="atlas-tag warn" title="部分省界为 R12 补线推定（原画无白线）">含推定边界</small></h3>
        <p class="muted">{{ demo ? '本地演示数据 · 非遥测' : props.state === 'ready' || props.state === 'refreshing' ? '服务端运营统计 + 授权设备清单' : props.state === 'stale' ? '统计已过期' : '统计不可用' }}</p>
        <dl class="atlas-dl">
          <template v-if="!demo">
            <dt>登记设备</dt><dd data-testid="atlas-region-registered">{{ regionServer ? regionServer.registered + ' 台' : '—' }}</dd>
            <dt>真实在线</dt><dd data-testid="atlas-region-real">{{ regionServer ? regionServer.realConnected + ' 台' : '—' }}</dd>
            <dt>真实告警</dt><dd data-testid="atlas-region-alarm">{{ regionServer ? regionServer.realAlarmDevices + ' 台' : '—' }}</dd>
          </template>
          <dt>地图设备</dt><dd>{{ regionDevices.length }} 台 · {{ regionProjects.length }} 个项目{{ status !== 'all' ? '（已按状态过滤）' : '' }}</dd>
        </dl>
        <div class="atlas-list">
          <button v-for="p in regionProjects.slice(0, 5)" :key="p.id" type="button" class="atlas-row" :data-project-id="p.id" @click="openProject(p.id)">
            <i :class="{ bad: p.alarm }"></i><span>{{ p.name }}</span><em>{{ p.total }} 台{{ p.alarm ? ` · 告警 ${p.alarm}` : '' }}</em>
          </button>
          <p v-if="!regionProjects.length" class="muted" data-testid="atlas-region-empty">该省当前没有{{ status !== 'all' ? '符合过滤条件的' : '已授权的' }}设备。</p>
        </div>
      </template>
    </section>

    <div class="atlas-ui atlas-legend" aria-label="图例">
      <span><i class="ok"></i>正常</span><span><i class="att"></i>关注（离线/维护）</span><span><i class="bad"></i>告警</span>
      <em>{{ demo ? 'DEMO 演示数据' : 'API 授权数据' }} · 省级聚合 · 位置为行政区级{{ clusterData.unlocated ? ` · 未定位 ${clusterData.unlocated} 台未上图` : '' }}</em>
      <em v-if="upscaled" class="atlas-upscale">已超过原画分辨率，细节为放大显示</em>
    </div>
  </div>
</template>
