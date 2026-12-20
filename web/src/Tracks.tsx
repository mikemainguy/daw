import { useEffect, useLayoutEffect, useRef, useState } from "react";
import {
  fetchPeaks,
  fetchPeaksRange,
  type Clip,
  type Input,
  type Peaks,
  type Project,
  type Track,
} from "./protocol";
import { session } from "./session";
import { EffectsPanel, useEffectTypes } from "./Effects";
import {
  FIT,
  barStep,
  effectivePps,
  loadZoom,
  saveZoom,
  zoomOrFit,
  type ZoomView,
} from "./zoom";

// Interim multitrack view: one row per track (header with mute/solo and a live
// meter, lane with clip waveforms on a shared timeline), playhead, click to
// seek, zoom (iss-qy8c43m). The full arrangement view (drag, trim, snap) is
// issue iss-c6dqb8x.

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
  const scrollRef = useRef<HTMLDivElement>(null); // the lanes' horizontal scroller
  const headRef = useRef<HTMLCanvasElement>(null);
  const stripRef = useRef<HTMLCanvasElement>(null);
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

  // Zoom (iss-qy8c43m): pixels per second and the scroll position; everything
  // on the timeline is placed at sec * pps.
  const path = session.info?.path;
  const [view, setView] = useState<ZoomView>(() => loadZoom(path));
  const [width, setWidth] = useState(0);
  const [scrollLeft, setScrollLeft] = useState(0);
  const pps = width > 0 ? effectivePps(view, width, span) : 0;
  const innerW = pps > 0 ? Math.max(width, Math.ceil(span * pps)) : 0;
  const live = useRef({ pps, width, span, view });
  live.current = { pps, width, span, view };
  // Scroll to apply after the next render (in seconds at the left edge).
  const pendingStart = useRef<number | null>(view.startSec);
  // The scroll position this code last set: any other is the user's.
  const expectScroll = useRef(0);
  const userScrolled = useRef(false); // pauses following until the next play
  const stripSel = useRef<[number, number] | null>(null);

  useEffect(() => {
    const v = loadZoom(path);
    setView(v);
    pendingStart.current = v.startSec;
  }, [path]);

  useEffect(() => {
    const el = scrollRef.current;
    if (!el) return;
    const ro = new ResizeObserver(() => setWidth(el.clientWidth));
    ro.observe(el);
    setWidth(el.clientWidth);
    return () => ro.disconnect();
  }, [project.tracks.length > 0]);

  const setScroll = (px: number) => {
    const el = scrollRef.current;
    if (!el) return;
    el.scrollLeft = Math.max(0, px);
    expectScroll.current = el.scrollLeft;
    setScrollLeft(el.scrollLeft);
  };

  useLayoutEffect(() => {
    if (pendingStart.current === null || pps <= 0) return;
    setScroll(view.pps === null ? 0 : pendingStart.current * pps);
    pendingStart.current = null;
  });

  // Remember the view in this browser, a moment after it settles.
  useEffect(() => {
    if (pps <= 0) return;
    const t = setTimeout(
      () => saveZoom(path, { pps: view.pps, startSec: scrollLeft / pps }),
      300,
    );
    return () => clearTimeout(t);
  }, [path, view.pps, scrollLeft, pps]);

  /** Zooms to `want` pixels a second, keeping anchorSec at anchorX (pixels from
   *  the lanes' left edge). */
  const zoomTo = (want: number, anchorSec: number, anchorX: number) => {
    const { width, span } = live.current;
    if (width <= 0) return;
    const next = zoomOrFit(want, width, span);
    const eff = effectivePps({ pps: next, startSec: 0 }, width, span);
    pendingStart.current = Math.max(0, anchorSec - anchorX / eff);
    setView({ pps: next, startSec: pendingStart.current });
  };
  const zoomBy = (factor: number, anchorSec: number, anchorX: number) =>
    zoomTo(live.current.pps * factor, anchorSec, anchorX);
  const zoomRange = (from: number, to: number) => {
    const { width } = live.current;
    if (to - from <= 0 || width <= 0) return;
    zoomTo(width / (to - from), from, 0);
  };
  const fit = () => {
    pendingStart.current = 0;
    setView(FIT);
  };
  const secAt = (clientX: number) => {
    const el = scrollRef.current!;
    const r = el.getBoundingClientRect();
    return Math.max(0, (clientX - r.left + el.scrollLeft) / live.current.pps);
  };

  // Pinch / ⌘+wheel zoom around the pointer (dec-vvkbkdt). Plain wheel and
  // two-finger swipes scroll as usual. Not passive: it must stop page zoom.
  useEffect(() => {
    const targets: (HTMLElement | null)[] = [
      scrollRef.current,
      stripRef.current,
    ];
    const wheel = (e: WheelEvent) => {
      if (!e.ctrlKey && !e.metaKey) return;
      e.preventDefault();
      const el = scrollRef.current;
      if (!el || live.current.pps <= 0) return;
      // Pinches arrive as small ctrl+wheel steps; a mouse notch is ~100.
      const d = Math.max(-40, Math.min(40, e.deltaY));
      const k = e.ctrlKey && !e.metaKey ? 0.01 : 0.005;
      zoomBy(
        Math.exp(-d * k),
        secAt(e.clientX),
        e.clientX - el.getBoundingClientRect().left,
      );
    };
    for (const t of targets)
      t?.addEventListener("wheel", wheel, { passive: false });
    return () => {
      for (const t of targets) t?.removeEventListener("wheel", wheel);
    };
  }, [project.tracks.length > 0]);

  // = and − zoom around the playhead (centring it if it is off screen); Z fits.
  useEffect(() => {
    const key = (e: KeyboardEvent) => {
      if (e.metaKey || e.ctrlKey || e.altKey) return;
      const t = e.target;
      if (
        t instanceof HTMLTextAreaElement ||
        t instanceof HTMLSelectElement ||
        (t instanceof HTMLInputElement &&
          t.type !== "range" &&
          t.type !== "checkbox")
      )
        return;
      const zoomIn = e.code === "Equal" || e.code === "NumpadAdd";
      const zoomOut = e.code === "Minus" || e.code === "NumpadSubtract";
      if (e.code === "KeyZ") {
        e.preventDefault();
        fit();
        return;
      }
      if (!zoomIn && !zoomOut) return;
      e.preventDefault();
      const el = scrollRef.current;
      const { pps, width } = live.current;
      if (!el || pps <= 0) return;
      const at = session.frame?.positionSec ?? 0;
      let x = at * pps - el.scrollLeft;
      if (x < 0 || x > width) x = width / 2;
      zoomBy(zoomIn ? 1.5 : 1 / 1.5, at, x);
    };
    window.addEventListener("keydown", key);
    return () => window.removeEventListener("keydown", key);
  }, []);

  // One rAF loop paints the playhead and bar lines, the time strip, every track
  // meter and every input meter, and pages the view along during playback.
  useEffect(() => {
    let raf = 0;
    const shown = new Map<string, number>();
    const clippedAt = new Map<number, number>(); // input meters: when they last hit 0 dBFS
    let last = performance.now();
    let wasPlaying = false;
    const sizeTo = (c: HTMLCanvasElement, dpr: number) => {
      const w = Math.round(c.clientWidth * dpr),
        h = Math.round(c.clientHeight * dpr);
      if (c.width !== w || c.height !== h) {
        c.width = w;
        c.height = h;
      }
      return [w, h];
    };
    const draw = (now: number) => {
      raf = requestAnimationFrame(draw);
      const dt = (now - last) / 1000;
      last = now;
      const f = session.frame;
      const dpr = window.devicePixelRatio || 1;
      const { pps, width, view } = live.current;
      const el = scrollRef.current;

      // Page along: when the playhead leaves the view during playback, jump a
      // page (unless the user scrolled since play started).
      const playing = !!f?.playing;
      if (playing && !wasPlaying) userScrolled.current = false;
      wasPlaying = playing;
      if (
        el &&
        f?.hasEdit &&
        playing &&
        view.pps !== null &&
        !userScrolled.current
      ) {
        const x = f.positionSec * pps - el.scrollLeft;
        if (x > width - 2 || x < 0)
          setScroll(f.positionSec * pps - width * 0.02);
      }
      const sl = el?.scrollLeft ?? 0;
      const p = session.project;
      const beat = p ? 60 / p.tempoBpm : 0;
      const from = sl / pps,
        to = (sl + width) / pps;

      const head = headRef.current;
      if (head && pps > 0) {
        const [w, h] = sizeTo(head, dpr);
        const g = head.getContext("2d")!;
        g.clearRect(0, 0, w, h);
        // Bar lines (and beats when there is room), so the music can be seen
        // against the tempo and the click.
        if (p) {
          const beatPx = beat * pps * dpr;
          const per = p.timeSig.num;
          for (
            let k = Math.max(0, Math.floor(from / beat));
            k * beat <= to;
            k++
          ) {
            const isBar = k % per === 0;
            if (!isBar && beatPx < 12 * dpr) continue;
            g.fillStyle = isBar
              ? "rgba(192, 202, 245, 0.16)"
              : "rgba(192, 202, 245, 0.06)";
            g.fillRect(Math.round((k * beat * pps - sl) * dpr), 0, 1, h);
          }
        }
        if (f?.hasEdit) {
          const x = Math.round((f.positionSec * pps - sl) * dpr);
          g.fillStyle = PLAYHEAD;
          g.fillRect(x, 0, Math.max(1, Math.round(dpr)), h);
        }
      }

      // The time strip: bar numbers, the playhead, and a range being dragged.
      const strip = stripRef.current;
      if (strip && pps > 0) {
        const [w, h] = sizeTo(strip, dpr);
        const g = strip.getContext("2d")!;
        g.clearRect(0, 0, w, h);
        const sel = stripSel.current;
        if (sel) {
          g.fillStyle = "rgba(122, 162, 247, 0.3)";
          g.fillRect(
            (sel[0] * pps - sl) * dpr,
            0,
            (sel[1] - sel[0]) * pps * dpr,
            h,
          );
        }
        if (p) {
          const per = p.timeSig.num;
          const barSec = beat * per;
          const step = barStep(barSec * pps);
          g.font = `${10 * dpr}px system-ui, sans-serif`;
          g.textBaseline = "middle";
          for (
            let b = Math.max(0, Math.floor(from / barSec));
            b * barSec <= to;
            b++
          ) {
            const x = Math.round((b * barSec * pps - sl) * dpr);
            const numbered = b % step === 0;
            g.fillStyle = numbered
              ? "rgba(192, 202, 245, 0.5)"
              : "rgba(192, 202, 245, 0.2)";
            g.fillRect(x, numbered ? h * 0.4 : h * 0.7, 1, h);
            if (numbered) {
              g.fillStyle = "rgba(192, 202, 245, 0.75)";
              g.fillText(String(b + 1), x + 3 * dpr, h * 0.45);
            }
          }
        }
        if (f?.hasEdit) {
          const x = (f.positionSec * pps - sl) * dpr;
          g.fillStyle = PLAYHEAD;
          g.beginPath();
          g.moveTo(x - 5 * dpr, 0);
          g.lineTo(x + 5 * dpr, 0);
          g.lineTo(x, 7 * dpr);
          g.fill();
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
          const [w, h] = sizeTo(c, dpr);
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
  }, []);

  const seek = (e: React.MouseEvent) => {
    if (e.button !== 0) return;
    session.send({ type: "seek", sec: Math.min(span, secAt(e.clientX)) });
  };

  // The strip: drag across it to zoom to that range, click to seek.
  const stripDown = (e: React.MouseEvent) => {
    if (e.button !== 0) return;
    e.preventDefault();
    const x0 = e.clientX;
    const s0 = secAt(x0);
    const move = (ev: MouseEvent) => {
      if (Math.abs(ev.clientX - x0) >= 4) {
        const s1 = secAt(ev.clientX);
        stripSel.current = [Math.min(s0, s1), Math.max(s0, s1)];
      }
    };
    const up = (ev: MouseEvent) => {
      window.removeEventListener("mousemove", move);
      window.removeEventListener("mouseup", up);
      const sel = stripSel.current;
      stripSel.current = null;
      if (Math.abs(ev.clientX - x0) < 4 || !sel) {
        session.send({ type: "seek", sec: Math.min(span, s0) });
        return;
      }
      zoomRange(sel[0], sel[1]);
    };
    window.addEventListener("mousemove", move);
    window.addEventListener("mouseup", up);
  };

  const onScroll = () => {
    const el = scrollRef.current!;
    if (Math.abs(el.scrollLeft - expectScroll.current) >= 1) {
      userScrolled.current = true;
      expectScroll.current = el.scrollLeft;
    }
    setScrollLeft(el.scrollLeft);
  };

  if (project.tracks.length === 0) {
    return (
      <div className="empty">Import an audio file or add a track to begin.</div>
    );
  }

  // What clips draw: the visible stretch with a margin each side, moved in
  // half-window steps so scrolling rarely redraws.
  const chunk = Math.max(1, width / 2);
  const q = Math.floor(scrollLeft / chunk);
  const win: [number, number] =
    pps > 0
      ? [Math.max(0, ((q - 1) * chunk) / pps), ((q + 3) * chunk + width) / pps]
      : [0, 0];

  return (
    <div className="tracks">
      <div className="tl-top">
        <div
          className="tl-corner"
          title="Zoom: pinch or ⌘+scroll on the timeline, = and − (around the playhead), Z to fit; drag across the strip to zoom to a range"
        >
          {view.pps === null ? "Fit" : `${zoomLabel(pps, width)}`}
        </div>
        <canvas
          className="strip"
          ref={stripRef}
          onMouseDown={stripDown}
          title="Click to move the playhead; drag across to zoom to that range"
        />
      </div>
      <div className="tl-body">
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
                  {hasTakes(t.clips) && (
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
                hasTakes(t.clips) &&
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
        <div className="lanewrap">
          <div className="lanes" ref={scrollRef} onScroll={onScroll}>
            <div
              className="lanes-inner"
              style={{ width: innerW }}
              onMouseDown={seek}
            >
              {pps > 0 &&
                project.tracks.map((t) => (
                  <div key={t.id}>
                    <div className="lane">
                      {stacked(t.clips).map((c) => (
                        <ClipView key={c.id} clip={c} pps={pps} win={win} />
                      ))}
                    </div>
                    {takesOpen.has(t.id) &&
                      hasTakes(t.clips) &&
                      takes(t.clips).map(({ clip, heard, spans }) => (
                        <TakeLane
                          key={clip.id}
                          clip={clip}
                          heard={heard}
                          spans={spans}
                          pps={pps}
                          win={win}
                        />
                      ))}
                  </div>
                ))}
            </div>
          </div>
          <canvas className="playhead" ref={headRef} />
        </div>
      </div>
      {fxOpen && (
        <EffectsPanel track={fxOpen} onClose={() => setFxTrack(null)} />
      )}
    </div>
  );
}

/** How much of the timeline the window shows, e.g. "12 s" or "350 ms". */
const zoomLabel = (pps: number, width: number) => {
  const sec = width / pps;
  return sec >= 10
    ? `${Math.round(sec)} s`
    : sec >= 1
      ? `${sec.toFixed(1)} s`
      : `${Math.round(sec * 1000)} ms`;
};

/** Clips bottom to top, so the one that is heard is drawn over the others. */
// Take lanes (iss-33x376w): where clips overlap only the top one is heard, but
// the others are kept; these rows show each and let the user choose all or
// sections of one (comping).
/** The Takes rows are the only way to delete a take, so they are there while
 *  any take is, not only while takes overlap. */
const hasTakes = (clips: Clip[]) => clips.some((c) => !c.take);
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
  pps,
  win,
}: {
  clip: Clip;
  heard: Heard;
  spans: [number, number][];
  pps: number;
  win: [number, number];
}) {
  const [sel, setSel] = useState<[number, number] | null>(null);
  const px = (sec: number) => sec * pps;
  const down = (e: React.MouseEvent<HTMLDivElement>) => {
    if (e.button !== 0) return;
    e.stopPropagation();
    e.preventDefault();
    const r = e.currentTarget.getBoundingClientRect();
    const at = (x: number) =>
      Math.min(
        clip.start + clip.length,
        Math.max(clip.start, (x - r.left) / pps),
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
      <ClipView clip={clip} pps={pps} win={win} />
      {spans.map(([s, e]) => (
        <div
          key={s}
          className="heardspan"
          style={{ left: px(s), width: px(e - s) }}
        />
      ))}
      {sel && (
        <div
          className="compsel"
          style={{ left: px(sel[0]), width: px(sel[1] - sel[0]) }}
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

/** A clip on the timeline. Only the part within `win` (the visible stretch
 *  and a margin) is drawn, so a zoomed-in clip never needs a canvas wider than
 *  a few windows. Its waveform comes from the whole-file levels, or, zoomed in
 *  past their finest (256 frames a bin), from a detailed read of just that
 *  stretch (iss-qy8c43m). */
function ClipView({
  clip,
  pps,
  win,
}: {
  clip: Clip;
  pps: number;
  win: [number, number];
}) {
  const ref = useRef<HTMLCanvasElement>(null);
  const [coarse, setCoarse] = useState<Peaks | null>(null);
  const [fine, setFine] = useState<Peaks | null>(null);
  const [px, setPx] = useState({ w: 0, h: 0 });
  const end = clip.start + clip.length;
  const vis0 = Math.max(clip.start, win[0]);
  const vis1 = Math.min(end, win[1]);
  const shown = vis1 > vis0;

  useEffect(() => {
    const el = ref.current;
    if (!el) return;
    const ro = new ResizeObserver(([e]) => {
      const dpr = window.devicePixelRatio || 1;
      setPx({
        w: Math.round(e.contentRect.width * dpr),
        h: Math.round(e.contentRect.height * dpr),
      });
    });
    ro.observe(el);
    return () => ro.disconnect();
  }, [shown]);

  // Frames per device pixel (sample rate assumed 48k until a reply says otherwise).
  const dpr = window.devicePixelRatio || 1;
  const sr = coarse?.sampleRate ?? 48000;
  const fpp = sr / (pps * dpr);
  const level = Math.round(Math.log2(Math.max(256, fpp)));
  useEffect(() => {
    let cancelled = false;
    fetchPeaks(clip.source, 2 ** level)
      .then((p) => !cancelled && setCoarse(p))
      .catch(console.error);
    return () => {
      cancelled = true;
    };
  }, [clip.source, level]); // refetch only when the level changes

  // Finer than the whole-file levels: this stretch, in bins of a power of two.
  const fineSpp =
    fpp < 256 ? 2 ** Math.max(0, Math.floor(Math.log2(Math.max(1, fpp)))) : 0;
  const grid = fineSpp * 1024;
  const f0 = fineSpp
    ? Math.max(
        0,
        Math.floor(((vis0 - clip.start + clip.offset) * sr) / grid) * grid,
      )
    : 0;
  const f1 = (vis1 - clip.start + clip.offset) * sr;
  const fineBins = fineSpp
    ? Math.min(65536, Math.ceil((f1 - f0) / fineSpp) + 1)
    : 0;
  useEffect(() => {
    if (!fineSpp || !shown) return;
    let cancelled = false;
    fetchPeaksRange(clip.source, f0, fineSpp, fineBins)
      .then((p) => !cancelled && setFine(p))
      .catch(console.error);
    return () => {
      cancelled = true;
    };
  }, [clip.source, fineSpp, f0, fineBins, shown]);

  useEffect(() => {
    const c = ref.current;
    if (!c || px.w === 0) return;
    c.width = px.w;
    c.height = px.h;
    const g = c.getContext("2d")!;
    g.fillStyle = CLIP_BG;
    g.fillRect(0, 0, px.w, px.h);
    g.strokeStyle = CLIP_EDGE;
    g.lineWidth = Math.max(1, dpr);
    g.beginPath();
    g.moveTo(0, 0.5);
    g.lineTo(px.w, 0.5);
    g.moveTo(0, px.h - 0.5);
    g.lineTo(px.w, px.h - 0.5);
    if (vis0 <= clip.start) {
      g.moveTo(0.5, 0);
      g.lineTo(0.5, px.h);
    }
    if (vis1 >= end) {
      g.moveTo(px.w - 0.5, 0);
      g.lineTo(px.w - 0.5, px.h);
    }
    g.stroke();
    // The detailed stretch if it is for this zoom and covers what is drawn.
    const useFine =
      fine &&
      fineSpp &&
      fine.samplesPerBin === fineSpp &&
      fine.startFrame === f0 &&
      fine.numBins > 0;
    const peaks = useFine ? fine : coarse;
    if (!peaks) return;
    const nch = peaks.numChannels;
    const laneH = px.h / nch;
    const framesPerPx = peaks.sampleRate / (pps * dpr);
    const off =
      (vis0 - clip.start + clip.offset) * peaks.sampleRate - peaks.startFrame;
    g.fillStyle = WAVE;
    for (let ch = 0; ch < nch; ch++) {
      const mid = laneH * ch + laneH / 2;
      let prevTop = NaN,
        prevBottom = NaN;
      for (let x = 0; x < px.w; x++) {
        const b0 = Math.floor((off + x * framesPerPx) / peaks.samplesPerBin);
        const b1 = Math.max(
          b0 + 1,
          Math.floor((off + (x + 1) * framesPerPx) / peaks.samplesPerBin),
        );
        let lo = 1,
          hi = -1;
        for (let b = Math.max(0, b0); b < b1 && b < peaks.numBins; b++) {
          const i = (b * nch + ch) * 2;
          lo = Math.min(lo, peaks.data[i]);
          hi = Math.max(hi, peaks.data[i + 1]);
        }
        if (hi < lo) {
          prevTop = prevBottom = NaN;
          continue;
        }
        let y0 = mid - hi * (laneH / 2) * 0.9;
        let y1 = mid - lo * (laneH / 2) * 0.9;
        // Zoomed in to single samples, join each to the last so the wave is
        // a line, not dots.
        if (y0 > prevBottom) y0 = prevBottom;
        if (y1 < prevTop) y1 = prevTop;
        g.fillRect(x, y0, 1, Math.max(1, y1 - y0));
        prevTop = y0;
        prevBottom = y1;
      }
    }
  }, [coarse, fine, px, clip.offset, clip.start, vis0, vis1, pps]);

  if (!shown) return null;
  return (
    <div
      className="clip"
      title={clip.name}
      style={{ left: vis0 * pps, width: (vis1 - vis0) * pps }}
    >
      <canvas ref={ref} />
      <span className="cliplabel" style={{ color: CLIP_LABEL }}>
        {clip.name}
      </span>
    </div>
  );
}
