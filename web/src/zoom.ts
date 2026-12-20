// Timeline zoom (iss-qy8c43m, dec-vvkbkdt): the view is pixels per second, or
// "fit" (the whole project in the window), and a horizontal scroll position.
// Kept per project in this browser; not part of the project, not undoable.

/** Deepest zoom: about one sample per CSS pixel at 48 kHz. */
export const MAX_PPS = 40000;
/** Widest scrollable timeline in CSS pixels (browsers cap element sizes). */
const MAX_WIDTH = 3e7;

export type ZoomView = {
  /** pixels per second, or null: fit the whole project in the window */
  pps: number | null;
  /** seconds at the left edge (ignored when fitting) */
  startSec: number;
};

export const FIT: ZoomView = { pps: null, startSec: 0 };

/** The zoom to draw at: fit, or the chosen zoom within [fit, deepest]. */
export function effectivePps(
  view: ZoomView,
  width: number,
  span: number,
): number {
  const fit = width / span;
  if (view.pps === null) return fit;
  const max = Math.max(fit, Math.min(MAX_PPS, MAX_WIDTH / span));
  return Math.min(max, Math.max(fit, view.pps));
}

/** A zoom to keep: null when it is (about) fit. */
export function zoomOrFit(pps: number, width: number, span: number) {
  return pps <= (width / span) * 1.001 ? null : pps;
}

const key = (path: string) => `daw.zoom:${path}`;

export function loadZoom(path: string | undefined): ZoomView {
  if (!path) return FIT;
  try {
    const v = JSON.parse(localStorage.getItem(key(path)) ?? "null");
    if (
      v &&
      (v.pps === null || (typeof v.pps === "number" && v.pps > 0)) &&
      typeof v.startSec === "number" &&
      v.startSec >= 0
    )
      return { pps: v.pps, startSec: v.startSec };
  } catch {
    // unreadable: start fitted
  }
  return FIT;
}

export function saveZoom(path: string | undefined, v: ZoomView) {
  if (!path) return;
  try {
    if (v.pps === null) localStorage.removeItem(key(path));
    else localStorage.setItem(key(path), JSON.stringify(v));
  } catch {
    // storage full or off: the view is just not remembered
  }
}

/** Bar marks: how many bars between numbered marks so labels don't collide. */
export function barStep(barPx: number, minPx = 48) {
  let step = 1;
  while (barPx * step < minPx) step *= 2;
  return step;
}
