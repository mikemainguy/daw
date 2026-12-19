import { useEffect, useRef, useState } from "react";
import {
  fetchPeaks,
  type Clip,
  type Input,
  type Peaks,
  type Project,
  type Track,
} from "./protocol";
import { session } from "./session";
import { EffectsPanel, useEffectTypes } from "./Effects";

// Interim multitrack view: one row per track (header with mute/solo and a live
// meter, lane with clip waveforms on a shared timeline), playhead, click to seek.
// The full arrangement view (drag, trim, snap, zoom) is issue iss-c6dqb8x.

const WAVE = "#7aa2f7";
const CLIP_BG = "#26304d";
const CLIP_EDGE = "#7aa2f7";
const CLIP_LABEL = "#c0caf5";
const PLAYHEAD = "#f7768e";
const METER_LO = "#9ece6a";
const METER_HI = "#e0af68";
const METER_CLIP = "#f7768e";
const MIN_DB = -60;

export const projectLength = (p: Project) =>
  p.tracks.reduce(
    (end, t) => t.clips.reduce((e, c) => Math.max(e, c.start + c.length), end),
    0,
  );

export function Tracks({ project }: { project: Project }) {
  const lanesRef = useRef<HTMLDivElement>(null);
  const headRef = useRef<HTMLCanvasElement>(null);
  const meterRefs = useRef(new Map<number, HTMLCanvasElement>());
  const inputMeterRefs = useRef(new Map<number, HTMLCanvasElement>());
  const span = Math.max(10, projectLength(project) * 1.05);
  const [fxTrack, setFxTrack] = useState<number | null>(null);
  const [takesOpen, setTakesOpen] = useState<Set<number>>(new Set());
  const toggleTakes = (id: number) =>
    setTakesOpen((s) => {
      const n = new Set(s);
      if (!n.delete(id)) n.add(id);
      return n;
    });
  const fxTypes = useEffectTypes();
  const fxOpen = project.tracks.find((t) => t.id === fxTrack);

  // One rAF loop paints the playhead, every track meter and every input meter.
  useEffect(() => {
    let raf = 0;
    const shown = new Map<string, number>();
    const clippedAt = new Map<number, number>(); // input meters: when they last hit 0 dBFS
    let last = performance.now();
    const draw = (now: number) => {
      raf = requestAnimationFrame(draw);
      const dt = (now - last) / 1000;
      last = now;
      const f = session.frame;
      const dpr = window.devicePixelRatio || 1;

      const head = headRef.current;
      if (head) {
        const w = Math.round(head.clientWidth * dpr),
          h = Math.round(head.clientHeight * dpr);
        if (head.width !== w || head.height !== h) {
          head.width = w;
          head.height = h;
        }
        const g = head.getContext("2d")!;
        g.clearRect(0, 0, w, h);
        // Bar lines (and beats when there is room), so the music can be seen
        // against the tempo and the click.
        const p = session.project;
        if (p) {
          const beat = 60 / p.tempoBpm;
          const beatPx = (beat / span) * w;
          const per = p.timeSig.num;
          for (let k = 0; k * beat <= span; k++) {
            const isBar = k % per === 0;
            if (!isBar && beatPx < 12 * dpr) continue;
            g.fillStyle = isBar
              ? "rgba(192, 202, 245, 0.16)"
              : "rgba(192, 202, 245, 0.06)";
            g.fillRect(Math.round(((k * beat) / span) * w), 0, 1, h);
          }
        }
        if (f?.hasEdit) {
          const x = Math.round((f.positionSec / span) * w);
          g.fillStyle = PLAYHEAD;
          g.fillRect(x, 0, Math.max(1, Math.round(dpr)), h);
        }
      }

      const paint = (
        kind: string,
        refs: Map<number, HTMLCanvasElement>,
        meters: { trackId: number; peakDb: Float32Array }[],
      ) => {
        const peaks = new Map<number, number>();
        for (const tm of meters)
          peaks.set(tm.trackId, Math.max(-100, ...tm.peakDb));
        for (const [id, c] of refs) {
          const w = Math.round(c.clientWidth * dpr),
            h = Math.round(c.clientHeight * dpr);
          if (c.width !== w || c.height !== h) {
            c.width = w;
            c.height = h;
          }
          // Instant attack, 24 dB/s release.
          const target = peaks.get(id) ?? -100;
          const key = kind + id;
          const prev = shown.get(key) ?? -100;
          const db = target >= prev ? target : Math.max(target, prev - 24 * dt);
          shown.set(key, db);
          const t = Math.max(0, Math.min(1, (db - MIN_DB) / -MIN_DB));
          const g = c.getContext("2d")!;
          g.clearRect(0, 0, w, h);
          g.fillStyle = db > -0.1 ? METER_CLIP : db > -12 ? METER_HI : METER_LO;
          g.fillRect(0, 0, Math.round(t * w), h);
          if (kind === "i") {
            // An input that reached full scale clipped in the device: hold a red
            // mark for 2 s so it is seen.
            if (target > -0.5) clippedAt.set(id, now);
            if (now - (clippedAt.get(id) ?? -1e9) < 2000) {
              g.fillStyle = METER_CLIP;
              g.fillRect(w - Math.round(4 * dpr), 0, Math.round(4 * dpr), h);
            }
          }
        }
      };
      paint("t", meterRefs.current, f?.tracks ?? []);
      paint("i", inputMeterRefs.current, f?.inputs ?? []);
      if (f) session.notePainted(f);
    };
    raf = requestAnimationFrame(draw);
    return () => cancelAnimationFrame(raf);
  }, [span]);

  const seek = (e: React.MouseEvent) => {
    const r = lanesRef.current!.getBoundingClientRect();
    const frac = Math.min(1, Math.max(0, (e.clientX - r.left) / r.width));
    session.send({ type: "seek", sec: frac * span });
  };

  if (project.tracks.length === 0) {
    return (
      <div className="empty">Import an audio file or add a track to begin.</div>
    );
  }

  return (
    <div className="tracks">
      <div className="heads">
        {project.tracks.map((t) => (
          <div key={t.id}>
            <div className="head">
              <div className="row">
                <div className="name" title={t.name}>
                  {t.name}
                </div>
                <InputPicker track={t} />
              </div>
              <InputLevel
                track={t}
                meterRef={(el) => {
                  if (el) inputMeterRefs.current.set(t.id, el);
                  else inputMeterRefs.current.delete(t.id);
                }}
              />
              <div className="row">
                <button
                  className={`ms ${t.mute ? "on mute" : ""}`}
                  onClick={() =>
                    session.send({
                      type: "setTrack",
                      trackId: t.id,
                      mute: !t.mute,
                    })
                  }
                >
                  M
                </button>
                <button
                  className={`ms ${t.solo ? "on solo" : ""}`}
                  onClick={() =>
                    session.send({
                      type: "setTrack",
                      trackId: t.id,
                      solo: !t.solo,
                    })
                  }
                >
                  S
                </button>
                <ArmButton track={t} />
                {hasCovered(t.clips) && (
                  <button
                    className={`takesbtn ${takesOpen.has(t.id) ? "open" : ""}`}
                    title="Show every take on this track and choose which one plays"
                    onClick={() => toggleTakes(t.id)}
                  >
                    Takes {t.clips.filter((c) => !c.take).length}
                  </button>
                )}
                <button
                  className={`fxbtn ${t.effects?.length ? "has" : ""} ${fxTrack === t.id ? "open" : ""}`}
                  title={
                    t.effects?.length
                      ? t.effects
                          .map(
                            (e) =>
                              fxTypes.find((x) => x.type === e.type)?.name ??
                              "Missing plugin",
                          )
                          .join(" → ")
                      : "Effects"
                  }
                  onClick={() => setFxTrack(fxTrack === t.id ? null : t.id)}
                >
                  FX{t.effects?.length ? ` ${t.effects.length}` : ""}
                </button>
                <canvas
                  className="tmeter"
                  ref={(el) => {
                    if (el) meterRefs.current.set(t.id, el);
                    else meterRefs.current.delete(t.id);
                  }}
                />
                <button
                  className="x"
                  title="Remove track"
                  onClick={() =>
                    session.send({ type: "removeTrack", trackId: t.id })
                  }
                >
                  ×
                </button>
              </div>
            </div>
            {takesOpen.has(t.id) &&
              hasCovered(t.clips) &&
              takes(t.clips).map(({ clip, heard }) => (
                <div key={clip.id} className={`takehead ${heard}`}>
                  <span className="takename" title={clip.name}>
                    {clip.name}
                    <span className="when">
                      {clip.start.toFixed(1)}–
                      {(clip.start + clip.length).toFixed(1)} s
                    </span>
                  </span>
                  <span className="takestate">{HEARD[heard]}</span>
                  <button
                    className="x"
                    title="Delete this take (Undo brings it back)"
                    onClick={() =>
                      session.send({ type: "removeClip", clipId: clip.id })
                    }
                  >
                    ×
                  </button>
                </div>
              ))}
          </div>
        ))}
      </div>
      <div className="lanes" ref={lanesRef} onMouseDown={seek}>
        {project.tracks.map((t) => (
          <div key={t.id}>
            <div className="lane">
              {stacked(t.clips).map((c) => (
                <ClipView key={c.id} clip={c} span={span} />
              ))}
            </div>
            {takesOpen.has(t.id) &&
              hasCovered(t.clips) &&
              takes(t.clips).map(({ clip, heard, spans }) => (
                <TakeLane
                  key={clip.id}
                  clip={clip}
                  heard={heard}
                  spans={spans}
                  span={span}
                />
              ))}
          </div>
        ))}
        <canvas className="playhead" ref={headRef} />
      </div>
      {fxOpen && (
        <EffectsPanel track={fxOpen} onClose={() => setFxTrack(null)} />
      )}
    </div>
  );
}

/** Clips bottom to top, so the one that is heard is drawn over the others. */
// Take lanes (iss-33x376w): where clips overlap only the top one is heard, but
// the others are kept; these rows show each and let the user choose all or
// sections of one (comping).
const overlaps = (a: Clip, b: Clip) =>
  a.start < b.start + b.length && b.start < a.start + a.length;
const hasCovered = (clips: Clip[]) =>
  clips.some((c) => clips.some((o) => o !== c && overlaps(o, c)));
type Heard = "heard" | "partly" | "hidden";
const HEARD: Record<Heard, string> = {
  heard: "plays",
  partly: "partly heard",
  hidden: "hidden",
};
/** The heard parts of a track: who is on top where (as the engine stacks
 *  them), with sections credited to their take. */
const heardParts = (clips: Clip[]) => {
  const order = clips
    .slice()
    .sort((a, b) => (b.layer ?? 0) - (a.layer ?? 0) || b.id - a.id);
  let covered: [number, number][] = [];
  const parts: { take: number; start: number; end: number }[] = [];
  for (const c of order) {
    const end = c.start + c.length;
    let cur = c.start;
    for (const [s, e] of covered) {
      if (e <= cur) continue;
      if (s >= end) break;
      if (s > cur) parts.push({ take: c.take ?? c.id, start: cur, end: s });
      cur = Math.max(cur, e);
    }
    if (cur < end) parts.push({ take: c.take ?? c.id, start: cur, end });
    covered = [...covered, [c.start, end] as [number, number]]
      .sort((a, b) => a[0] - b[0])
      .reduce<[number, number][]>((m, r) => {
        const last = m[m.length - 1];
        if (last && r[0] <= last[1]) last[1] = Math.max(last[1], r[1]);
        else m.push([...r]);
        return m;
      }, []);
  }
  return parts;
};

/** Each take (not its sections), newest first, with the parts of it that are
 *  heard and whether that is all, some or none of it. */
const takes = (clips: Clip[]) => {
  const parts = heardParts(clips);
  return clips
    .filter((c) => !c.take)
    .sort((a, b) => b.id - a.id)
    .map((clip) => {
      const spans = parts
        .filter((p) => p.take === clip.id)
        .sort((a, b) => a.start - b.start)
        .reduce<[number, number][]>((m, p) => {
          const last = m[m.length - 1];
          if (last && Math.abs(last[1] - p.start) < 1e-6) last[1] = p.end;
          else m.push([p.start, p.end]);
          return m;
        }, []);
      const total = spans.reduce((n, [s, e]) => n + e - s, 0);
      const heard: Heard =
        total >= clip.length - 1e-6
          ? "heard"
          : total <= 1e-6
            ? "hidden"
            : "partly";
      return { clip, heard, spans };
    });
};

/** One take's row: its waveform, the parts of it that play (highlighted), and
 *  comping: drag across it to play that section of this take, click to play all
 *  of it. */
function TakeLane({
  clip,
  heard,
  spans,
  span,
}: {
  clip: Clip;
  heard: Heard;
  spans: [number, number][];
  span: number;
}) {
  const [sel, setSel] = useState<[number, number] | null>(null);
  const pct = (sec: number) => `${(sec / span) * 100}%`;
  const down = (e: React.MouseEvent<HTMLDivElement>) => {
    if (e.button !== 0) return;
    e.stopPropagation();
    e.preventDefault();
    const r = e.currentTarget.getBoundingClientRect();
    const at = (x: number) =>
      Math.min(
        clip.start + clip.length,
        Math.max(clip.start, ((x - r.left) / r.width) * span),
      );
    const x0 = e.clientX;
    const s0 = at(x0);
    const move = (ev: MouseEvent) => {
      if (Math.abs(ev.clientX - x0) >= 4)
        setSel([Math.min(s0, at(ev.clientX)), Math.max(s0, at(ev.clientX))]);
    };
    const up = (ev: MouseEvent) => {
      window.removeEventListener("mousemove", move);
      window.removeEventListener("mouseup", up);
      setSel(null);
      if (Math.abs(ev.clientX - x0) < 4) {
        if (heard !== "heard")
          session.send({ type: "chooseTake", clipId: clip.id });
        return;
      }
      const [from, to] = [
        Math.min(s0, at(ev.clientX)),
        Math.max(s0, at(ev.clientX)),
      ];
      if (to - from >= 0.01)
        session.send({ type: "chooseTake", clipId: clip.id, from, to });
    };
    window.addEventListener("mousemove", move);
    window.addEventListener("mouseup", up);
  };
  return (
    <div
      className={`takelane ${heard}`}
      title={`Drag across ${clip.name} to play that section of it; click to play all of it (the other takes stay underneath)`}
      onMouseDown={down}
    >
      <ClipView clip={clip} span={span} />
      {spans.map(([s, e]) => (
        <div
          key={s}
          className="heardspan"
          style={{ left: pct(s), width: pct(e - s) }}
        />
      ))}
      {sel && (
        <div
          className="compsel"
          style={{ left: pct(sel[0]), width: pct(sel[1] - sel[0]) }}
        />
      )}
    </div>
  );
}

const stacked = (clips: Clip[]) =>
  clips.slice().sort((a, b) => (a.layer ?? 0) - (b.layer ?? 0) || a.id - b.id);

const inputKey = (i?: Input) =>
  !i
    ? ""
    : i.kind === "midi"
      ? `m:${i.device}`
      : `a:${i.device}:${i.channel ?? 0}:${i.channels ?? 1}`;

type Opt = { key: string; label: string; input: Input };

/** Chooses what the track records from: any connected input device's channels
 *  (the server opens every device the tracks use, together) or a MIDI input. */
function InputPicker({ track }: { track: Track }) {
  const inputs = session.status?.inputs;
  const groups: { label: string; opts: Opt[] }[] = [];
  for (const a of inputs?.audio ?? []) {
    const chans = a.channels ?? [];
    const dev = a.device;
    const opts: Opt[] = [];
    const add = (channel: number, channels: number, label: string) => {
      const input: Input = { kind: "audio", device: dev, channel, channels };
      opts.push({ key: inputKey(input), label, input });
    };
    chans.forEach((name, i) => add(i, 1, `${i + 1}: ${name}`));
    for (let i = 0; i + 1 < chans.length; i += 2)
      add(i, 2, `${i + 1}+${i + 2} stereo`);
    groups.push({ label: dev, opts });
  }
  const midi = (inputs?.midi ?? []).map((m): Opt => ({
    key: `m:${m}`,
    label: m,
    input: { kind: "midi", device: m },
  }));
  if (midi.length) groups.push({ label: "MIDI", opts: midi });
  const opts = groups.flatMap((g) => g.opts);

  const cur = track.input;
  const key = inputKey(cur);
  // An input on a device that is not connected stays listed so it is not silently changed.
  const foreign = cur && !opts.some((o) => o.key === key);
  return (
    <select
      className="input"
      value={foreign ? "x" : key}
      disabled={session.info?.recording}
      onChange={(e) => {
        if (e.target.value === "x") return;
        const o = opts.find((o) => o.key === e.target.value);
        const input = o ? { ...o.input, monitor: cur?.monitor } : undefined;
        session.send({ type: "setTrackInput", trackId: track.id, input });
      }}
    >
      <option value="">No input</option>
      {foreign && (
        <option value="x">
          {cur.kind === "midi"
            ? `MIDI: ${cur.device}`
            : `${cur.device} (not connected)`}
        </option>
      )}
      {groups.map((g) => (
        <optgroup key={g.label} label={g.label}>
          {g.opts.map((o) => (
            <option key={o.key} value={o.key}>
              {o.label}
            </option>
          ))}
        </optgroup>
      ))}
    </select>
  );
}

/** Arms the track for recording; amber when its input is not ready. */
/** The input meter (straight from the device, before anything else) and the
 *  device's own gain (dec-n5ev2dd), for a track with an audio input. */
function InputLevel({
  track,
  meterRef,
}: {
  track: Track;
  meterRef: (el: HTMLCanvasElement | null) => void;
}) {
  const [dragging, setDragging] = useState<number | null>(null);
  if (track.input?.kind !== "audio") return <div className="row inrow" />;
  const st = session.status?.inputStatus.find((s) => s.trackId === track.id);
  const gain = dragging ?? st?.gain;
  const set = (v: number) => {
    setDragging(v);
    session.send({ type: "setInputGain", trackId: track.id, inputGain: v });
  };
  return (
    <div className="row inrow">
      <span className="inlabel" title="Input level, straight from the device">
        In
      </span>
      <canvas
        className="tmeter imeter"
        ref={meterRef}
        title="Input level (red mark: the input clipped; turn the gain down)"
      />
      {gain === undefined ? (
        <span
          className="nogain"
          title={`${track.input.device} has no input gain the daw can set; use the device's own knob`}
        >
          no gain
        </span>
      ) : (
        <input
          type="range"
          className="ingain"
          min={0}
          max={1}
          step={0.01}
          value={gain}
          title={`${track.input.device} input gain ${Math.round(gain * 100)}% (the device's own; shared by tracks on the same input)`}
          onChange={(e) => set(Number(e.target.value))}
          onPointerUp={() => setDragging(null)}
          onKeyUp={() => setDragging(null)}
          onBlur={() => setDragging(null)}
        />
      )}
    </div>
  );
}

function ArmButton({ track }: { track: Track }) {
  const armed = session.info?.armed.includes(track.id) ?? false;
  const st = session.status?.inputStatus.find((s) => s.trackId === track.id);
  const notReady = track.input && st && st.state !== "ready";
  const title = !track.input
    ? "Choose an input to arm"
    : notReady
      ? `Input ${st.state}`
      : armed
        ? "Disarm"
        : "Arm for recording";
  return (
    <button
      className={`arm ${armed ? "on" : ""} ${notReady ? "warn" : ""}`}
      disabled={!track.input || session.info?.recording}
      title={title}
      onClick={() =>
        session.send({ type: "armTrack", trackId: track.id, on: !armed })
      }
    >
      ● Arm
    </button>
  );
}

function ClipView({ clip, span }: { clip: Clip; span: number }) {
  const ref = useRef<HTMLCanvasElement>(null);
  const [peaks, setPeaks] = useState<Peaks | null>(null);
  const [px, setPx] = useState({ w: 0, h: 0 });

  useEffect(() => {
    const el = ref.current!;
    const ro = new ResizeObserver(([e]) => {
      const dpr = window.devicePixelRatio || 1;
      setPx({
        w: Math.round(e.contentRect.width * dpr),
        h: Math.round(e.contentRect.height * dpr),
      });
    });
    ro.observe(el);
    return () => ro.disconnect();
  }, []);

  // One bin per device pixel (sample rate assumed 48k until the first response says otherwise).
  const sr = peaks?.sampleRate ?? 48000;
  const wantSpp = px.w > 0 ? (clip.length * sr) / px.w : 0;
  useEffect(() => {
    if (wantSpp <= 0) return;
    let cancelled = false;
    fetchPeaks(clip.source, wantSpp)
      .then((p) => !cancelled && setPeaks(p))
      .catch(console.error);
    return () => {
      cancelled = true;
    };
  }, [clip.source, Math.round(Math.log2(Math.max(1, wantSpp)))]); // refetch only when the mip level changes

  useEffect(() => {
    const c = ref.current;
    if (!c || px.w === 0) return;
    c.width = px.w;
    c.height = px.h;
    const g = c.getContext("2d")!;
    const dpr = window.devicePixelRatio || 1;
    g.fillStyle = CLIP_BG;
    g.fillRect(0, 0, px.w, px.h);
    g.strokeStyle = CLIP_EDGE;
    g.lineWidth = Math.max(1, dpr);
    g.strokeRect(0.5, 0.5, px.w - 1, px.h - 1);
    g.fillStyle = CLIP_LABEL;
    g.font = `${11 * dpr}px system-ui, sans-serif`;
    g.fillText(clip.name, 4 * dpr, 12 * dpr, Math.max(0, px.w - 8 * dpr));
    if (!peaks) return;
    const nch = peaks.numChannels;
    const laneH = px.h / nch;
    const framesPerPx = (clip.length * peaks.sampleRate) / px.w;
    const off = clip.offset * peaks.sampleRate;
    g.fillStyle = WAVE;
    for (let ch = 0; ch < nch; ch++) {
      const mid = laneH * ch + laneH / 2;
      for (let x = 0; x < px.w; x++) {
        const b0 = Math.floor((off + x * framesPerPx) / peaks.samplesPerBin);
        const b1 = Math.max(
          b0 + 1,
          Math.floor((off + (x + 1) * framesPerPx) / peaks.samplesPerBin),
        );
        let lo = 1,
          hi = -1;
        for (let b = b0; b < b1 && b < peaks.numBins; b++) {
          const i = (b * nch + ch) * 2;
          lo = Math.min(lo, peaks.data[i]);
          hi = Math.max(hi, peaks.data[i + 1]);
        }
        if (hi < lo) continue;
        const y0 = mid - hi * (laneH / 2) * 0.9;
        const y1 = mid - lo * (laneH / 2) * 0.9;
        g.fillRect(x, y0, 1, Math.max(1, y1 - y0));
      }
    }
  }, [peaks, px, clip.offset, clip.length, clip.name]);

  return (
    <canvas
      ref={ref}
      className="clip"
      title={clip.name}
      style={{
        left: `${(clip.start / span) * 100}%`,
        width: `${(clip.length / span) * 100}%`,
      }}
    />
  );
}
