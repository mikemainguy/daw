import { useEffect, useRef, useState } from "react";
import type { Metronome, Project } from "./protocol";
import { session } from "./session";
import { TempoDialog } from "./Tempo";

const DEFAULT_LEVEL = 0.6;

/** The transport's click: a toggle, and a popover for level, record-only and
 *  count-in (iss-0d1wgr6). The settings are part of the project. */
export function MetronomeControls({ project }: { project: Project }) {
  const m = project.metronome ?? {};
  const [open, setOpen] = useState(false);
  const ref = useRef<HTMLDivElement>(null);
  const gesture = useRef("");
  const set = (patch: Partial<Metronome>, g?: string) =>
    session.send({
      type: "setMetronome",
      metronome: { ...m, ...patch },
      gesture: g,
    });

  useEffect(() => {
    if (!open) return;
    const close = (e: MouseEvent) => {
      if (!ref.current?.contains(e.target as Node)) setOpen(false);
    };
    window.addEventListener("mousedown", close);
    return () => window.removeEventListener("mousedown", close);
  }, [open]);

  const bars = m.countInBars ?? 0;
  return (
    <div className="metro" ref={ref}>
      <button
        className={`click ${m.on ? "on" : ""}`}
        disabled={session.info?.recording}
        title={m.on ? "Metronome on (K)" : "Metronome off (K)"}
        onClick={() => set({ on: !m.on })}
      >
        ♩ Click
      </button>
      <button
        className="metro-more"
        title="Metronome settings"
        disabled={session.info?.recording}
        onClick={() => setOpen(!open)}
      >
        ▾
      </button>
      {open && (
        <div className="metro-pop">
          <label>
            Level
            <input
              type="range"
              min={0.2}
              max={1}
              step={0.05}
              value={m.level ?? DEFAULT_LEVEL}
              onPointerDown={() =>
                (gesture.current = `click-level-${Date.now()}`)
              }
              onChange={(e) =>
                set({ level: Number(e.target.value) }, gesture.current)
              }
            />
          </label>
          <label>
            <input
              type="checkbox"
              checked={!!m.recordOnly}
              onChange={(e) => set({ recordOnly: e.target.checked })}
            />
            Only while recording
          </label>
          <label>
            Count-in
            <select
              value={bars}
              onChange={(e) => set({ countInBars: Number(e.target.value) })}
            >
              <option value={0}>Off</option>
              <option value={1}>1 bar</option>
              <option value={2}>2 bars</option>
            </select>
          </label>
          <p className="hint">
            The count-in plays before every recording, even with the click off.
          </p>
        </div>
      )}
    </div>
  );
}

/** The tempo, editable: type a BPM and press Enter. */
export function TempoField({ project }: { project: Project }) {
  const [text, setText] = useState<string | null>(null);
  const [detecting, setDetecting] = useState(false);
  const commit = () => {
    if (text === null) return;
    const bpm = Number(text);
    setText(null);
    if (
      Number.isFinite(bpm) &&
      bpm >= 20 &&
      bpm <= 400 &&
      bpm !== project.tempoBpm
    )
      session.send({ type: "setTempo", bpm: Math.round(bpm * 100) / 100 });
  };
  return (
    <div className="tempo">
      <input
        className="bpm"
        value={text ?? String(project.tempoBpm)}
        title="Tempo (BPM): type and press Enter"
        onFocus={(e) => e.target.select()}
        onChange={(e) => setText(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === "Enter") (e.target as HTMLInputElement).blur();
          if (e.key === "Escape") {
            setText(null);
            (e.target as HTMLInputElement).blur();
          }
          e.stopPropagation(); // typing digits must not trigger shortcuts
        }}
        onBlur={commit}
      />
      bpm {project.timeSig.num}/{project.timeSig.den}
      <button
        className="detect"
        title="Find the tempo from a clip"
        disabled={session.info?.recording}
        onClick={() => setDetecting(true)}
      >
        Detect…
      </button>
      {detecting && (
        <TempoDialog project={project} onClose={() => setDetecting(false)} />
      )}
    </div>
  );
}
