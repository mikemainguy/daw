import { useEffect, useRef, useState, useSyncExternalStore } from "react";
import { Meters } from "./Meters";
import { Waveform } from "./Waveform";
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
  const state = session.state;
  const stats = useStats();
  const [path, setPath] = useState("");
  const [playing, setPlaying] = useState(false);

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
    if (state?.path && !path) setPath(state.path);
  }, [state?.path, path]);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.code === "Space" && !(e.target instanceof HTMLInputElement)) {
        e.preventDefault();
        session.send({ type: session.frame?.playing ? "stop" : "play" });
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  const clip = state?.clip;

  return (
    <div className="app">
      <header>
        <div className="brand">daw</div>
        <form
          className="load"
          onSubmit={(e) => {
            e.preventDefault();
            if (path.trim()) session.send({ type: "load", path: path.trim() });
          }}
        >
          <input
            value={path}
            onChange={(e) => setPath(e.target.value)}
            placeholder="/path/to/audio.wav"
            spellCheck={false}
          />
          <button type="submit">Load</button>
        </form>
        <div className={`conn ${session.connected ? "on" : "off"}`}>
          {session.connected ? state?.device || "connected" : "disconnected"}
        </div>
      </header>

      {state?.error && <div className="error">{state.error}</div>}

      <section className="transport">
        <button
          className="play"
          disabled={!clip}
          onClick={() => session.send({ type: playing ? "stop" : "play" })}
        >
          {playing ? "■ Stop" : "▶ Play"}
        </button>
        <button disabled={!clip} onClick={() => session.send({ type: "seek", sec: 0 })}>
          ⏮
        </button>
        <label className="toggle">
          <input
            type="checkbox"
            checked={state?.looping ?? true}
            disabled={!clip}
            onChange={(e) => session.send({ type: "loop", on: e.target.checked })}
          />
          Loop
        </label>
        <div className="pos">
          <LiveText read={readPosition} />
          {clip && <span className="len"> / {fmtTime(clip.lengthSec)}</span>}
        </div>
        <label className="gain">
          Master
          <input
            type="range"
            min={-60}
            max={6}
            step={0.5}
            value={state?.gainDb ?? 0}
            disabled={!clip}
            onChange={(e) => session.send({ type: "gain", db: Number(e.target.value) })}
          />
          <span>{(state?.gainDb ?? 0).toFixed(1)} dB</span>
        </label>
      </section>

      <main>
        <div className="track">
          {clip ? (
            <Waveform clip={clip} />
          ) : (
            <div className="empty">Load an audio file to begin.</div>
          )}
        </div>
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
