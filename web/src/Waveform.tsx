import { useEffect, useRef, useState } from "react";
import { fetchPeaks, type ClipInfo, type Peaks } from "./protocol";
import { session } from "./session";

const WAVE = "#7aa2f7";
const WAVE_BG = "#1a1d26";
const MID = "#2a2f3d";
const PLAYHEAD = "#f7768e";

/** Waveform from the host's peak mipmaps, with a playhead painted per rAF. Click to seek. */
export function Waveform({ clip }: { clip: ClipInfo }) {
  const wrapRef = useRef<HTMLDivElement>(null);
  const waveRef = useRef<HTMLCanvasElement>(null);
  const headRef = useRef<HTMLCanvasElement>(null);
  const [size, setSize] = useState({ w: 0, h: 0 });
  const [peaks, setPeaks] = useState<Peaks | null>(null);

  // Track container size (in device pixels).
  useEffect(() => {
    const el = wrapRef.current!;
    const ro = new ResizeObserver(([e]) => {
      const dpr = window.devicePixelRatio || 1;
      setSize({ w: Math.round(e.contentRect.width * dpr), h: Math.round(e.contentRect.height * dpr) });
    });
    ro.observe(el);
    return () => ro.disconnect();
  }, []);

  // Ask for the mip level matching one bin per device pixel.
  useEffect(() => {
    if (size.w === 0) return;
    let cancelled = false;
    fetchPeaks(clip.clipId, clip.numFrames / size.w)
      .then((p) => !cancelled && setPeaks(p))
      .catch(console.error);
    return () => {
      cancelled = true;
    };
  }, [clip.clipId, clip.numFrames, size.w]);

  // Static waveform layer.
  useEffect(() => {
    const c = waveRef.current;
    if (!c || !peaks || size.w === 0) return;
    c.width = size.w;
    c.height = size.h;
    const g = c.getContext("2d")!;
    g.fillStyle = WAVE_BG;
    g.fillRect(0, 0, size.w, size.h);

    const nch = peaks.numChannels;
    const laneH = size.h / nch;
    const totalFrames = peaks.numBins * peaks.samplesPerBin;
    const framesPerPx = clip.numFrames / size.w;

    for (let ch = 0; ch < nch; ch++) {
      const mid = laneH * ch + laneH / 2;
      g.fillStyle = MID;
      g.fillRect(0, Math.round(mid), size.w, 1);
      g.fillStyle = WAVE;
      for (let x = 0; x < size.w; x++) {
        const b0 = Math.floor((x * framesPerPx) / peaks.samplesPerBin);
        const b1 = Math.max(b0 + 1, Math.floor(((x + 1) * framesPerPx) / peaks.samplesPerBin));
        if (b0 * peaks.samplesPerBin >= totalFrames) break;
        let lo = 1,
          hi = -1;
        for (let b = b0; b < b1 && b < peaks.numBins; b++) {
          const i = (b * nch + ch) * 2;
          lo = Math.min(lo, peaks.data[i]);
          hi = Math.max(hi, peaks.data[i + 1]);
        }
        if (hi < lo) continue;
        const y0 = mid - hi * (laneH / 2) * 0.95;
        const y1 = mid - lo * (laneH / 2) * 0.95;
        g.fillRect(x, y0, 1, Math.max(1, y1 - y0));
      }
    }
  }, [peaks, size, clip.numFrames]);

  // Playhead layer, repainted every animation frame from the latest meter frame.
  useEffect(() => {
    const c = headRef.current;
    if (!c || size.w === 0) return;
    c.width = size.w;
    c.height = size.h;
    const g = c.getContext("2d")!;
    const dpr = window.devicePixelRatio || 1;
    let raf = 0;
    const draw = () => {
      raf = requestAnimationFrame(draw);
      const f = session.frame;
      g.clearRect(0, 0, size.w, size.h);
      if (!f || !f.hasEdit) return;
      const x = Math.round((f.positionSec / clip.lengthSec) * size.w);
      g.fillStyle = PLAYHEAD;
      g.fillRect(x - Math.floor(dpr / 2), 0, Math.max(1, Math.round(dpr)), size.h);
    };
    raf = requestAnimationFrame(draw);
    return () => cancelAnimationFrame(raf);
  }, [size, clip.lengthSec]);

  const seek = (e: React.MouseEvent) => {
    const r = wrapRef.current!.getBoundingClientRect();
    const frac = Math.min(1, Math.max(0, (e.clientX - r.left) / r.width));
    session.send({ type: "seek", sec: frac * clip.lengthSec });
  };

  return (
    <div ref={wrapRef} className="waveform" onMouseDown={seek}>
      <canvas ref={waveRef} />
      <canvas ref={headRef} />
    </div>
  );
}
