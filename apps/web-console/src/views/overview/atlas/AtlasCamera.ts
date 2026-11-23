// R13 Atlas camera: pure math for the 1536×1024 R12 art plane inside a stage container.
// screen = art * scale + translate, always relative to the STAGE box (never window size).
// No Vue / DOM imports — unit tested (tests/atlas.test.ts).

export const ART_W = 1536;
export const ART_H = 1024;
/** Art-pixel boxes [x0, y0, x1, y1] of the two named camera views. */
export const VIEW_BOX = {
  full: [40, 14, 1500, 1010],
  east: [880, 200, 1500, 960],
} as const;
export type ViewName = keyof typeof VIEW_BOX;
export type Box = readonly [number, number, number, number];
export type Camera = { s: number; tx: number; ty: number };
export type Size = { w: number; h: number };
/** Reserved screen margins (toolbar on top, cards on the side) the fit keeps clear. */
export type Insets = { top: number; right: number; bottom: number; left: number };
export const NO_INSETS: Insets = { top: 0, right: 0, bottom: 0, left: 0 };

/** Camera that shows `box` centered in the stage minus insets, with `pad` px of air. */
export function fitBox(box: Box, size: Size, pad = 16, inset: Insets = NO_INSETS): Camera {
  const aw = Math.max(1, size.w - inset.left - inset.right - pad * 2);
  const ah = Math.max(1, size.h - inset.top - inset.bottom - pad * 2);
  const bw = box[2] - box[0];
  const bh = box[3] - box[1];
  const s = Math.min(aw / bw, ah / bh);
  const cx = inset.left + pad + aw / 2;
  const cy = inset.top + pad + ah / 2;
  return { s, tx: cx - ((box[0] + box[2]) / 2) * s, ty: cy - ((box[1] + box[3]) / 2) * s };
}

/** Zoom comfort range relative to the full-country fit (task: ~0.8×–3×; provinces may go to 6×). */
export function scaleLimits(size: Size, inset: Insets = NO_INSETS): { min: number; max: number; fit: number } {
  const fit = fitBox(VIEW_BOX.full, size, 16, inset).s;
  return { min: fit * 0.8, max: fit * 6, fit };
}

export const toScreen = (c: Camera, x: number, y: number): [number, number] => [x * c.s + c.tx, y * c.s + c.ty];
export const toArt = (c: Camera, x: number, y: number): [number, number] => [(x - c.tx) / c.s, (y - c.ty) / c.s];

/** Zoom by factor k keeping the art point under (cx, cy) fixed on screen, clamped to [min, max]. */
export function zoomAt(c: Camera, cx: number, cy: number, k: number, lim: { min: number; max: number }): Camera {
  const s = Math.min(lim.max, Math.max(lim.min, c.s * k));
  const r = s / c.s;
  return { s, tx: cx - (cx - c.tx) * r, ty: cy - (cy - c.ty) * r };
}

/** Keep at least `margin` px of the country box inside the stage (the map cannot be dragged away). */
export function clampPan(c: Camera, size: Size, margin = 120): Camera {
  const b = VIEW_BOX.full;
  let { tx, ty } = c;
  const m = Math.min(margin, size.w / 3, size.h / 3);
  const x0 = b[0] * c.s + tx, x1 = b[2] * c.s + tx, y0 = b[1] * c.s + ty, y1 = b[3] * c.s + ty;
  if (x1 < m) tx += m - x1;
  if (x0 > size.w - m) tx -= x0 - (size.w - m);
  if (y1 < m) ty += m - y1;
  if (y0 > size.h - m) ty -= y0 - (size.h - m);
  return { s: c.s, tx, ty };
}

/** Screen px per art px above which the 1536-px original is only upscaled (UI shows a hint). */
export const UPSCALE_HINT = 1.6;
