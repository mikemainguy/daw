import { useEffect, useRef, useState } from "react";
import type { Monitoring, Project } from "./protocol";
import { session } from "./session";

const DEFAULT_LIMIT = 10;

/** Low-latency monitoring (iss-frach61): a toggle and its limit. While on and a
 *  track plays its live input, effects that delay by more than the limit are
 *  skipped, so nothing comes between the input and the headphones. Part of the
 *  project, like the click. */
export function MonitoringControls({ project }: { project: Project }) {
  const m = project.monitoring ?? {};
  const on = !m.keepSlowEffects;
  const limit = m.limitMs ?? DEFAULT_LIMIT;
  const [open, setOpen] = useState(false);
  const ref = useRef<HTMLDivElement>(null);
  const set = (patch: Partial<Monitoring>) =>
    session.send({ type: "setMonitoring", monitoring: { ...m, ...patch } });

  useEffect(() => {
    if (!open) return;
    const close = (e: MouseEvent) => {
      if (!ref.current?.contains(e.target as Node)) setOpen(false);
    };
    window.addEventListener("mousedown", close);
    return () => window.removeEventListener("mousedown", close);
  }, [open]);

  const info = session.info;
  const skipped = info?.skippedEffects?.length ?? 0;
  const recording = info?.recording ?? false;
  return (
    <div className="metro" ref={ref}>
      <button
        className={`lowlat ${on ? "on" : ""} ${on && info?.lowLatency ? "live" : ""}`}
        disabled={recording}
        title={
          on
            ? `Low-latency monitoring on: while a track plays its live input, effects that delay by more than ${limit} ms are skipped${
                skipped ? ` (${skipped} skipped now)` : ""
              }`
            : "Low-latency monitoring off: slow effects (pitch shifters) stay on while monitoring, and delay what you hear"
        }
        onClick={() => set({ keepSlowEffects: on })}
      >
        Low latency{on && skipped > 0 ? ` · ${skipped} skipped` : ""}
      </button>
      <button
        className="metro-more"
        title="Low-latency settings"
        disabled={recording}
        onClick={() => setOpen(!open)}
      >
        ▾
      </button>
      {open && (
        <div className="metro-pop">
          <label>
            Skip effects slower than
            <select
              value={limit}
              onChange={(e) => set({ limitMs: Number(e.target.value) })}
            >
              {[3, 5, 10, 20, 40].map((v) => (
                <option key={v} value={v}>
                  {v} ms
                </option>
              ))}
            </select>
          </label>
          <p className="hint">
            Applies while any track plays its live input (armed, or monitor on).
            Takes are recorded dry, so nothing skipped is lost; the effects come
            back when monitoring stops.
          </p>
        </div>
      )}
    </div>
  );
}
