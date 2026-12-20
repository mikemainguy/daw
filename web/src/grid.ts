// Snapping to the tempo grid (iss-jtqjhdp): edits land on bars, beats or finer
// steps, the finest the zoom shows at least MIN_PX apart. Hold ⌥ to move freely.

const MIN_PX = 12;
const KEY = "daw.snap";

/** The grid step in seconds at this zoom: whole bars (or several) when zoomed
 *  out, then beats, then halves down to 1/16 of a beat. */
export function gridStep(pps: number, bpm: number, beatsPerBar: number) {
  const beat = 60 / bpm;
  const bar = beat * beatsPerBar;
  if (bar * pps < MIN_PX) {
    let n = 1;
    while (n * bar * pps < MIN_PX) n *= 2;
    return n * bar;
  }
  if (beat * pps < MIN_PX) return bar;
  let step = beat;
  while (step / 2 >= 1 / 64 && (step / 2) * pps >= MIN_PX && step > beat / 16)
    step /= 2;
  return step;
}

export const snapTo = (sec: number, step: number) =>
  Math.max(0, Math.round(sec / step) * step);

export const loadSnap = () => localStorage.getItem(KEY) !== "off";
export const saveSnap = (on: boolean) =>
  localStorage.setItem(KEY, on ? "on" : "off");
