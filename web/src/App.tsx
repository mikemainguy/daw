import { MetronomeControls, TempoField } from "./Metronome";
import { MonitoringControls } from "./Monitoring";
import { useCallback, useEffect, useRef, useState, useSyncExternalStore } from "react";
import { AudioSettings } from "./AudioSettings";
import { Meters } from "./Meters";
import { Tracks, projectLength } from "./Tracks";
import { newGesture } from "./protocol";
import { session } from "./session";

type Stats = {
  deviceSampleRate: number;
  deviceBufferSize: number;
  roundTripLatencyMs: number;
  xrunsTotal: number;
  playingSeconds: number;
  xrunsWhilePlaying: number;
  underrunsPerHour: number;
  meterLatencyP50Ms: number;
  meterLatencyP95Ms: number;
  meterSamples: number;
};

const fmtTime = (s: number) => {
  const m = Math.floor(s / 60);
  return `${m}:${(s - m * 60).toFixed(2).padStart(5, "0")}`;
};

/** Text that follows the latest meter frame without re-rendering React at 60 fps. */
function LiveText({ read }: { read: () => string }) {
  const ref = useRef<HTMLSpanElement>(null);
  useEffect(() => {
    let raf = 0;
    let lastText = "";
    const tick = () => {
      raf = requestAnimationFrame(tick);
      const t = read();
      if (t !== lastText && ref.current) ref.current.textContent = lastText = t;
    };
    raf = requestAnimationFrame(tick);
    return () => cancelAnimationFrame(raf);
  }, [read]);
  return <span ref={ref} />;
}

const readPosition = () => fmtTime(session.frame?.positionSec ?? 0);
const readCpu = () => `${Math.round((session.frame?.cpu ?? 0) * 100)}%`;

function useStats() {
  const [stats, setStats] = useState<Stats | null>(null);
  useEffect(() => {
    const id = setInterval(() => {
      fetch("/api/stats")
        .then((r) => r.json())
        .then(setStats)
        .catch(() => {});
    }, 1000);
    return () => clearInterval(id);
  }, []);
  return stats;
}

export function App() {
  useSyncExternalStore(session.subscribe, session.getSnapshot);
  const { project, info, status } = session;
  const stats = useStats();
  const [path, setPath] = useState("");
  const [dismissed, setDismissed] = useState<string | undefined>();
  const [playing, setPlaying] = useState(false);
  const masterGesture = useRef<string | undefined>(undefined);
  const [showAudio, setShowAudio] = useState(false);
  const closeAudio = useCallback(() => setShowAudio(false), []);

  // Mirror the engine's transport state for the button label (cheap: only on change).
  useEffect(() => {
    let raf = 0;
    const tick = () => {
      raf = requestAnimationFrame(tick);
      const p = !!session.frame?.playing;
      setPlaying((prev) => (prev === p ? prev : p));
    };
    raf = requestAnimationFrame(tick);
    return () => cancelAnimationFrame(raf);
  }, []);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const t = e.target;
      if (t instanceof HTMLSelectElement && e.code === "Space") return;
      if (t instanceof HTMLInputElement && t.type !== "range" && t.type !== "checkbox") return; // typing
      if (t instanceof HTMLInputElement && e.code === "Space") return; // let a focused control have Space
      if (e.code === "KeyR" && !e.metaKey && !e.ctrlKey) {
        e.preventDefault();
        if (!session.info?.recording) session.send({ type: "record" });
      } else if (e.code === "KeyK" && !e.metaKey && !e.ctrlKey) {
        e.preventDefault();
        const p = session.project;
        if (p && !session.info?.recording)
          session.send({ type: "setMetronome", metronome: { ...p.metronome, on: !p.metronome?.on } });
      } else if (e.code === "Space") {
        e.preventDefault();
        session.send({ type: session.frame?.playing ? "stop" : "play" });
      } else if (e.code === "KeyZ" && (e.metaKey || e.ctrlKey)) {
        e.preventDefault();
        session.send({ type: e.shiftKey ? "redo" : "undo" });
      } else if (e.code === "KeyS" && (e.metaKey || e.ctrlKey)) {
        e.preventDefault();
        if (session.info?.untitled) session.error = "Untitled project: type a path and use Save As";
        else session.send({ type: "saveProject" });
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  const p = path.trim();
  const length = project ? projectLength(project) : 0;
  const hasAudio = length > 0;

  return (
    <div className="app">
      <header>
        <div className="brand">daw</div>
        <div className="title" title={info?.path}>
          {project?.name ?? "…"}
          {info?.dirty && <span className="dirty"> •</span>}
          {info?.untitled && <span className="muted"> (unsaved)</span>}
        </div>
        <form className="load" onSubmit={(e) => e.preventDefault()}>
          <input
            value={path}
            onChange={(e) => setPath(e.target.value)}
            placeholder="/path/to/audio.wav or /path/to/Song.dawproj"
            spellCheck={false}
          />
          <button disabled={!p} onClick={() => session.send({ type: "importAudio", path: p })}>
            Import
          </button>
          <button disabled={!p} onClick={() => session.send({ type: "openProject", path: p })}>
            Open
          </button>
          <button disabled={!p} onClick={() => session.send({ type: "saveProjectAs", path: p })}>
            Save As
          </button>
        </form>
        <button disabled={!info || info.untitled || !info.dirty} onClick={() => session.send({ type: "saveProject" })}>
          Save
        </button>
        <button onClick={() => session.send({ type: "newProject" })}>New</button>
        <button
          disabled={!info?.canUndo}
          title={info?.undoLabel ? `Undo ${info.undoLabel} (⌘Z)` : "Undo (⌘Z)"}
          onClick={() => session.send({ type: "undo" })}
        >
          ↶
        </button>
        <button
          disabled={!info?.canRedo}
          title={info?.redoLabel ? `Redo ${info.redoLabel} (⇧⌘Z)` : "Redo (⇧⌘Z)"}
          onClick={() => session.send({ type: "redo" })}
        >
          ↷
        </button>
        <button
          className={`conn ${session.connected ? "on" : "off"}`}
          title="Audio devices"
          disabled={!status?.audio}
          onClick={() => setShowAudio(true)}
        >
          {session.connected ? status?.device || "connected" : "disconnected"}
        </button>
      </header>

      {session.error && <div className="error">{session.error}</div>}
      {info?.recordError && <div className="error">{info.recordError}</div>}
      {info?.notice && info.notice !== dismissed && (
        <div className="notice">
          <span>{info.notice} Undo removes what was recovered.</span>
          <button className="link" onClick={() => setDismissed(info.notice)}>
            Dismiss
          </button>
        </div>
      )}
      {showAudio && status?.audio && (
        <AudioSettings state={status.audio} project={project?.audio ?? null} onClose={closeAudio} />
      )}

      <section className="transport">
        <button className="play" disabled={!hasAudio} onClick={() => session.send({ type: playing ? "stop" : "play" })}>
          {playing ? "■ Stop" : "▶ Play"}
        </button>
        <button
          className={`rec ${info?.recording ? "on" : ""}`}
          title={info?.armed.length ? "Record armed tracks (R)" : "Record (R): arms the track with an input if there is only one"}
          onClick={() => session.send({ type: info?.recording ? "stop" : "record" })}
        >
          ● Rec
        </button>
        <button disabled={!hasAudio || info?.recording} onClick={() => session.send({ type: "seek", sec: 0 })}>
          ⏮
        </button>
        <label className="toggle">
          <input
            type="checkbox"
            checked={info?.looping ?? true}
            onChange={(e) => session.send({ type: "loop", on: e.target.checked })}
          />
          Loop
        </label>
        <div className="pos">
          <LiveText read={readPosition} />
          {hasAudio && <span className="len"> / {fmtTime(length)}</span>}
        </div>
        {project && <TempoField project={project} />}
        {project && <MetronomeControls project={project} />}
        {project && <MonitoringControls project={project} />}
        <button onClick={() => session.send({ type: "addTrack" })}>+ Track</button>
        <label className="gain">
          Master
          <input
            type="range"
            min={-60}
            max={6}
            step={0.5}
            value={project?.master.gainDb ?? 0}
            onPointerDown={() => (masterGesture.current = newGesture())}
            onKeyDown={() => (masterGesture.current = newGesture())}
            onChange={(e) =>
              session.send({ type: "setMaster", gainDb: Number(e.target.value), gesture: masterGesture.current })
            }
          />
          <span>{(project?.master.gainDb ?? 0).toFixed(1)} dB</span>
        </label>
      </section>

      <main>
        <div className="track">{project ? <Tracks project={project} /> : <div className="empty">Connecting…</div>}</div>
        <Meters />
      </main>

      <footer>
        <Stat label="CPU">
          <LiveText read={readCpu} />
        </Stat>
        <Stat label="Buffer">
          {stats ? `${stats.deviceBufferSize} @ ${(stats.deviceSampleRate / 1000).toFixed(1)}k` : "–"}
        </Stat>
        <Stat label="Round trip" goal="< 10 ms" ok={stats ? stats.roundTripLatencyMs < 10 : undefined}>
          {stats ? `${stats.roundTripLatencyMs.toFixed(1)} ms` : "–"}
        </Stat>
        <Stat label="Underruns/h" goal="0" ok={stats && stats.playingSeconds > 0 ? stats.underrunsPerHour === 0 : undefined}>
          {stats ? `${stats.underrunsPerHour.toFixed(1)} (${stats.xrunsWhilePlaying} in ${stats.playingSeconds.toFixed(0)}s)` : "–"}
        </Stat>
        <Stat
          label="Meter p95"
          goal="≤ 33 ms"
          ok={stats && stats.meterSamples > 0 ? stats.meterLatencyP95Ms <= 33 : undefined}
        >
          {stats && stats.meterSamples > 0 ? `${stats.meterLatencyP95Ms.toFixed(1)} ms` : "–"}
        </Stat>
      </footer>
    </div>
  );
}

function Stat(props: { label: string; goal?: string; ok?: boolean; children: React.ReactNode }) {
  const cls = props.ok === undefined ? "" : props.ok ? "ok" : "bad";
  return (
    <div className={`stat ${cls}`} title={props.goal ? `goal ${props.goal}` : undefined}>
      <div className="label">
        {props.label}
        {props.goal && <span className="goal"> goal {props.goal}</span>}
      </div>
      <div className="value">{props.children}</div>
    </div>
  );
}
