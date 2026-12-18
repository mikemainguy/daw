import { useEffect, useRef } from "react";
import { session } from "./session";

const MIN_DB = -60;
const MAX_DB = 6;
const HOLD_MS = 1200;
const FALL_DB_PER_S = 24;

const dbToY = (db: number, h: number) => {
  const t = (Math.min(MAX_DB, Math.max(MIN_DB, db)) - MIN_DB) / (MAX_DB - MIN_DB);
  return h - t * h;
};

/** Master peak meters with ballistics and peak hold, painted per rAF. Also reports
 *  engine→screen latency for goal gol-bk4yj1g via session.notePainted. */
export function Meters() {
  const ref = useRef<HTMLCanvasElement>(null);

  useEffect(() => {
    const c = ref.current!;
    const g = c.getContext("2d")!;
    const dpr = window.devicePixelRatio || 1;
    const shown: number[] = [];
    const hold: { db: number; at: number }[] = [];
    let last = performance.now();
    let raf = 0;

    const draw = (now: number) => {
      raf = requestAnimationFrame(draw);
      const w = Math.round(c.clientWidth * dpr);
      const h = Math.round(c.clientHeight * dpr);
      if (c.width !== w || c.height !== h) {
        c.width = w;
        c.height = h;
      }
      const dt = (now - last) / 1000;
      last = now;

      const f = session.frame;
      const n = Math.max(2, f?.peakDb.length ?? 0);
      g.fillStyle = "#11131a";
      g.fillRect(0, 0, w, h);

      const scaleW = 26 * dpr;
      const barW = (w - scaleW) / n - 4 * dpr;

      for (let ch = 0; ch < n; ch++) {
        const target = f?.peakDb[ch] ?? MIN_DB;
        const prev = shown[ch] ?? MIN_DB;
        // Instant attack, linear release.
        const v = target >= prev ? target : Math.max(target, prev - FALL_DB_PER_S * dt);
        shown[ch] = v;
        if (!hold[ch] || v >= hold[ch].db || now - hold[ch].at > HOLD_MS) hold[ch] = { db: v, at: now };

        const x = scaleW + ch * (barW + 4 * dpr);
        const y = dbToY(v, h);
        const grad = g.createLinearGradient(0, h, 0, 0);
        grad.addColorStop(0, "#2ea043");
        grad.addColorStop((-12 - MIN_DB) / (MAX_DB - MIN_DB), "#2ea043");
        grad.addColorStop((-6 - MIN_DB) / (MAX_DB - MIN_DB), "#d29922");
        grad.addColorStop((0 - MIN_DB) / (MAX_DB - MIN_DB), "#f85149");
        g.fillStyle = "#1f2330";
        g.fillRect(x, 0, barW, h);
        g.fillStyle = grad;
        g.fillRect(x, y, barW, h - y);
        g.fillStyle = hold[ch].db > 0 ? "#f85149" : "#e6edf3";
        g.fillRect(x, dbToY(hold[ch].db, h), barW, Math.max(1, dpr));
      }

      g.fillStyle = "#8b949e";
      g.font = `${10 * dpr}px ui-monospace, monospace`;
      g.textAlign = "right";
      for (const db of [6, 0, -6, -12, -24, -36, -48, -60]) {
        const y = dbToY(db, h);
        g.fillText(String(db), scaleW - 4 * dpr, Math.min(h - 2 * dpr, Math.max(10 * dpr, y + 3 * dpr)));
      }

      if (f) session.notePainted(f);
    };
    raf = requestAnimationFrame(draw);
    return () => cancelAnimationFrame(raf);
  }, []);

  return <canvas ref={ref} className="meters" />;
}
