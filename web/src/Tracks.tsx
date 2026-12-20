import { useEffect, useLayoutEffect, useRef, useState } from "react";
import {
  fetchPeaks,
  fetchPeaksRange,
  type Clip,
  type Input,
  type Peaks,
  type Project,
  type Track,
  type TrackLoop,
  newGesture,
} from "./protocol";
import { gridStep, loadSnap, saveSnap, snapTo } from "./grid";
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
    (end, t) =>
      (t.loops ?? []).reduce(
        (e, l) => Math.max(e, l.until),
        t.clips.reduce((e, c) => Math.max(e, c.start + c.length), end),
      ),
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
  // The selected comp section (iss-4h3ks5r): Delete removes it, S splits it
  // at the playhead, Escape lets go.
  const [section, setSection] = useState<Section | null>(null);
  const sectionRef = useRef(section);
  sectionRef.current = section;
  // Track edits (iss-jtqjhdp): the selected track (S splits it at the playhead,
  // ⌘V pastes into it), a selected range on it (Delete, ⌘C, ⌘D), what ⌘C
  // copied, and a region being dragged (drawn as an outline).
  const [selTrack, setSelTrack] = useState<number | null>(null);
  const [range, setRange] = useState<TrackRange | null>(null);
  const [ghost, setGhost] = useState<TrackRange | null>(null);
  const clipboard = useRef<TrackRange | null>(null);
  const selRef = useRef({ selTrack, range });
  selRef.current = { selTrack, range };
  // A stretch selected on a take row (iss-qwftyyv).
  const [takeSel, setTakeSel] = useState<{
    key: string;
    pieces: Clip[];
    from: number;
    to: number;
  } | null>(null);
  const takeSelRef = useRef(takeSel);
  takeSelRef.current = takeSel;
  const selectSection = (sec: Section | null) => {
    setSection(sec);
    if (sec) {
      setRange(null);
      setTakeSel(null);
    }
  };
  // A seek just asked for wins over the position the daw last reported, so a
  // key pressed right after a click acts at the click.
  const lastSeek = useRef<{ sec: number; at: number } | null>(null);
  const seekTo = (sec: number) => {
    lastSeek.current = { sec, at: performance.now() };
    session.send({ type: "seek", sec });
  };
  const playheadSec = () => {
    const ls = lastSeek.current;
    if (ls && performance.now() - ls.at < 1000) return ls.sec;
    return session.frame?.positionSec ?? 0;
  };
  // Loops (iss-npb5s0v): the project loop being dragged on the loop bar, and a
  // track loop's end being dragged.
  const [loopDrag, setLoopDrag] = useState<[number, number] | null>(null);
  // A track loop's repeat count being typed (its label clicked).
  const [countEdit, setCountEdit] = useState<{
    id: number;
    text: string;
  } | null>(null);
  const [untilDrag, setUntilDrag] = useState<{
    id: number;
    until: number;
  } | null>(null);
  // Snap to the tempo grid (iss-jtqjhdp); ⌥ while dragging moves freely.
  const [snapOn, setSnapOn] = useState(loadSnap);
  const snap = (sec: number, e?: { altKey: boolean }) => {
    const p = session.project;
    if (!snapOn || e?.altKey || !p || pps <= 0) return Math.max(0, sec);
    return snapTo(sec, gridStep(pps, p.tempoBpm, p.timeSig.num));
  };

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
      const t = e.target;
      if (
        t instanceof HTMLTextAreaElement ||
        t instanceof HTMLSelectElement ||
        (t instanceof HTMLInputElement &&
          t.type !== "range" &&
          t.type !== "checkbox")
      )
        return;
      const { selTrack, range: rg } = selRef.current;
      const playhead = playheadSec();
      if ((e.metaKey || e.ctrlKey) && !e.altKey && !e.shiftKey) {
        if (e.code === "KeyC" && rg) {
          e.preventDefault();
          clipboard.current = rg;
        } else if (
          e.code === "KeyV" &&
          clipboard.current &&
          selTrack !== null
        ) {
          e.preventDefault();
          const cb = clipboard.current;
          session.send({
            type: "pasteRange",
            trackId: cb.track,
            from: cb.from,
            to: cb.to,
            at: playhead,
            toTrackId: selTrack,
          });
        } else if (e.code === "KeyD" && rg) {
          e.preventDefault();
          session.send({
            type: "pasteRange",
            trackId: rg.track,
            from: rg.from,
            to: rg.to,
            at: rg.to,
          });
          // Select the copy, so ⌘D again repeats it.
          setRange({ ...rg, from: rg.to, to: 2 * rg.to - rg.from });
        }
        return;
      }
      if (e.metaKey || e.ctrlKey || e.altKey) return;
      const ts = takeSelRef.current;
      if (ts) {
        if (e.code === "Delete" || e.code === "Backspace") {
          e.preventDefault();
          eraseIn(ts.pieces, ts.from, ts.to);
          setTakeSel(null);
          return;
        }
        if (e.code === "Enter") {
          e.preventDefault();
          chooseIn(ts.pieces, ts.from, ts.to);
          setTakeSel(null);
          return;
        }
        if (e.code === "Escape") {
          setTakeSel(null);
          return;
        }
      }
      // L: the selection becomes the project loop; ⇧L: the selected range of a
      // track repeats (a track loop).
      if (e.code === "KeyL" && (rg || ts)) {
        e.preventDefault();
        const sel = rg ?? ts!;
        if (e.shiftKey && rg)
          session.send({
            type: "addTrackLoop",
            trackId: rg.track,
            from: rg.from,
            to: rg.to,
          });
        else if (!e.shiftKey)
          session.send({ type: "setLoop", from: sel.from, to: sel.to });
        return;
      }
      if (rg && (e.code === "Delete" || e.code === "Backspace")) {
        e.preventDefault();
        session.send({
          type: "deleteRange",
          trackId: rg.track,
          from: rg.from,
          to: rg.to,
        });
        setRange(null);
        return;
      }
      if (
        !sectionRef.current &&
        e.code === "KeyS" &&
        (rg || selTrack !== null)
      ) {
        e.preventDefault();
        session.send({
          type: "splitTrack",
          trackId: rg?.track ?? selTrack!,
          at: playhead,
        });
        return;
      }
      if (
        !sectionRef.current &&
        e.code === "Escape" &&
        (rg || selTrack !== null)
      ) {
        setRange(null);
        setSelTrack(null);
        return;
      }
      const sec = sectionRef.current;
      if (sec && (e.code === "Delete" || e.code === "Backspace")) {
        e.preventDefault();
        session.send({
          type: "deleteSection",
          clipId: sec.clip,
          from: sec.from,
          to: sec.to,
        });
        setSection(null);
        return;
      }
      if (sec && e.code === "KeyS") {
        e.preventDefault();
        const at = playheadSec();
        if (at > sec.from && at < sec.to) {
          session.send({ type: "splitSection", clipId: sec.clip, at });
          setSection(null);
        } else
          session.error =
            "Move the playhead into the selected section to split it there";
        return;
      }
      if (sec && e.code === "Escape") {
        setSection(null);
        return;
      }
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
      const at = playheadSec();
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
          // Finer than a beat: the steps edits snap to (iss-jtqjhdp), fainter.
          const step = gridStep(pps, p.tempoBpm, p.timeSig.num);
          if (step < beat - 1e-9) {
            g.fillStyle = "rgba(192, 202, 245, 0.03)";
            for (
              let k = Math.max(0, Math.floor(from / step));
              k * step <= to;
              k++
            )
              g.fillRect(Math.round((k * step * pps - sl) * dpr), 0, 1, h);
          }
        }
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
        // The project loop's ends (iss-npb5s0v).
        const lp = p?.loop;
        if (lp && lp.end > lp.start) {
          g.fillStyle = session.info?.looping
            ? "rgba(224, 175, 104, 0.6)"
            : "rgba(224, 175, 104, 0.25)";
          for (const x of [lp.start, lp.end])
            g.fillRect(
              Math.round((x * pps - sl) * dpr),
              0,
              Math.max(1, Math.round(dpr)),
              h,
            );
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
    seekTo(Math.min(span, secAt(e.clientX)));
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
        seekTo(Math.min(span, s0));
        return;
      }
      zoomRange(sel[0], sel[1]);
    };
    window.addEventListener("mousemove", move);
    window.addEventListener("mouseup", up);
  };

  // Main lanes (iss-jtqjhdp). Drag on a lane to select a range of that track; click
  // to move the playhead there and select the track.
  const laneDown = (t: Track) => (e: React.MouseEvent<HTMLDivElement>) => {
    if (e.button !== 0) return;
    e.preventDefault();
    e.stopPropagation();
    const r = e.currentTarget.getBoundingClientRect();
    const x0 = e.clientX;
    const at = (x: number) => Math.max(0, (x - r.left) / pps);
    setSection(null);
    setTakeSel(null);
    setSelTrack(t.id);
    const s0 = snap(at(x0), e);
    const move = (ev: MouseEvent) => {
      if (Math.abs(ev.clientX - x0) < 4) return;
      const s1 = snap(at(ev.clientX), ev);
      setRange({ track: t.id, from: Math.min(s0, s1), to: Math.max(s0, s1) });
    };
    const up = (ev: MouseEvent) => {
      window.removeEventListener("mousemove", move);
      window.removeEventListener("mouseup", up);
      if (Math.abs(ev.clientX - x0) < 4) {
        setRange(null);
        seekTo(Math.min(span, snap(at(x0), ev)));
        return;
      }
      const s1 = snap(at(ev.clientX), ev);
      if (Math.abs(s1 - s0) < 0.01) setRange(null);
    };
    window.addEventListener("mousemove", move);
    window.addEventListener("mouseup", up);
  };

  // A region's bar: drag to move it (its start snaps to the grid). Its edges:
  // drag to trim (or grow back) that end.
  const regionDown =
    (t: Track, rg: Region, part: "move" | "start" | "end") =>
    (e: React.MouseEvent<HTMLDivElement>) => {
      if (e.button !== 0) return;
      e.preventDefault();
      e.stopPropagation();
      setSection(null);
      setSelTrack(t.id);
      setRange(null);
      setTakeSel(null);
      const x0 = e.clientX;
      const place = (ev: {
        clientX: number;
        altKey: boolean;
      }): [number, number] => {
        const d = (ev.clientX - x0) / pps;
        if (part === "move") {
          const f = snap(rg.from + d, ev);
          return [f, f + rg.to - rg.from];
        }
        if (part === "start")
          return [Math.min(rg.to - 0.01, snap(rg.from + d, ev)), rg.to];
        return [rg.from, Math.max(rg.from + 0.01, snap(rg.to + d, ev))];
      };
      const move = (ev: MouseEvent) => {
        if (Math.abs(ev.clientX - x0) < 4) return;
        const [from, to] = place(ev);
        setGhost({ track: t.id, from, to });
      };
      const up = (ev: MouseEvent) => {
        window.removeEventListener("mousemove", move);
        window.removeEventListener("mouseup", up);
        setGhost(null);
        if (Math.abs(ev.clientX - x0) < 4) return;
        const [from, to] = place(ev);
        if (Math.abs(from - rg.from) < 1e-6 && Math.abs(to - rg.to) < 1e-6)
          return;
        if (part === "move")
          session.send({
            type: "moveRegion",
            trackId: t.id,
            from: rg.from,
            to: rg.to,
            by: from - rg.from,
          });
        else
          session.send({
            type: "trimRegion",
            trackId: t.id,
            from: rg.from,
            to: rg.to,
            newFrom: from,
            newTo: to,
          });
      };
      window.addEventListener("mousemove", move);
      window.addEventListener("mouseup", up);
    };

  // The loop bar (iss-npb5s0v): drag across it to set the project loop, drag the
  // loop to move it or its ends to change them; double-click it to loop the
  // whole project again.
  const loopDown = (e: React.MouseEvent<HTMLDivElement>) => {
    if (e.button !== 0) return;
    e.preventDefault();
    const part = (e.target as HTMLElement).dataset.part;
    const lp =
      project.loop && project.loop.end > project.loop.start
        ? project.loop
        : null;
    const x0 = e.clientX;
    const s0 = secAt(x0);
    const place = (ev: {
      clientX: number;
      altKey: boolean;
    }): [number, number] => {
      const s1 = secAt(ev.clientX);
      if (lp && part === "start")
        return [Math.min(lp.end - 0.05, snap(s1, ev)), lp.end];
      if (lp && part === "end")
        return [lp.start, Math.max(lp.start + 0.05, snap(s1, ev))];
      if (lp && part === "body") {
        const f = snap(lp.start + s1 - s0, ev);
        return [f, f + lp.end - lp.start];
      }
      const a = snap(s0, ev),
        b = snap(s1, ev);
      return [Math.min(a, b), Math.max(a, b)];
    };
    const move = (ev: MouseEvent) => {
      if (Math.abs(ev.clientX - x0) >= 4) setLoopDrag(place(ev));
    };
    const up = (ev: MouseEvent) => {
      window.removeEventListener("mousemove", move);
      window.removeEventListener("mouseup", up);
      setLoopDrag(null);
      if (Math.abs(ev.clientX - x0) < 4) return;
      const [from, to] = place(ev);
      if (to - from >= 0.05) session.send({ type: "setLoop", from, to });
    };
    window.addEventListener("mousemove", move);
    window.addEventListener("mouseup", up);
  };

  // A track loop's end: drag to set how long it repeats.
  const untilDown =
    (t: Track, l: TrackLoop) => (e: React.MouseEvent<HTMLDivElement>) => {
      if (e.button !== 0) return;
      e.preventDefault();
      e.stopPropagation();
      const x0 = e.clientX;
      // Whole repeats; ⌥ lets it stop partway (on the grid if Snap is on).
      const n = l.end - l.start;
      const place = (ev: { clientX: number; altKey: boolean }) => {
        const raw = l.until + (ev.clientX - x0) / pps;
        if (ev.altKey) return Math.max(l.end, snap(raw, { altKey: !snapOn }));
        const k = Math.min(1000, Math.max(0, Math.round((raw - l.end) / n)));
        return l.end + k * n;
      };
      const move = (ev: MouseEvent) => {
        if (Math.abs(ev.clientX - x0) >= 2)
          setUntilDrag({ id: l.id, until: place(ev) });
      };
      const up = (ev: MouseEvent) => {
        window.removeEventListener("mousemove", move);
        window.removeEventListener("mouseup", up);
        setUntilDrag(null);
        if (Math.abs(ev.clientX - x0) < 2) return;
        session.send({
          type: "setTrackLoop",
          trackId: t.id,
          loopId: l.id,
          until: place(ev),
        });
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
          style={{ gridRow: "span 2" }}
          title="Zoom: pinch or ⌘+scroll on the timeline, = and − (around the playhead), Z to fit; drag across the strip to zoom to a range"
        >
          <button
            className={`snapbtn ${snapOn ? "on" : ""}`}
            title="Snap edits to the tempo grid (bars, beats or finer, as the zoom shows); hold ⌥ while dragging to move freely"
            onClick={(e) => {
              e.stopPropagation();
              setSnapOn(!snapOn);
              saveSnap(!snapOn);
            }}
          >
            Snap
          </button>
          <span className="zoomlabel">
            {view.pps === null ? "Fit" : `${zoomLabel(pps, width)}`}
          </span>
        </div>
        <div
          className="loopbar"
          onMouseDown={loopDown}
          title="Loop: drag across to set the project loop (or select a range and press L); drag it to move it, its ends to change them; double-click it to loop the whole project. The Loop switch turns looping on and off."
        >
          {(() => {
            const lp = loopDrag
              ? { start: loopDrag[0], end: loopDrag[1] }
              : project.loop && project.loop.end > project.loop.start
                ? project.loop
                : null;
            if (!lp || pps <= 0) return null;
            return (
              <div
                className={`loopspan ${session.info?.looping ? "on" : ""} ${loopDrag ? "dragging" : ""}`}
                data-part="body"
                style={{
                  left: lp.start * pps - scrollLeft,
                  width: (lp.end - lp.start) * pps,
                }}
                onDoubleClick={() => session.send({ type: "setLoop" })}
              >
                <div className="loopedge start" data-part="start" />
                <div className="loopedge end" data-part="end" />
              </div>
            );
          })()}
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
              <div className={`head ${selTrack === t.id ? "sel" : ""}`}>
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
                      Takes {takes(t.clips).length}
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
                takes(t.clips).map(({ key, pieces, heard }) => (
                  <div key={key} className={`takehead ${heard}`}>
                    <span className="takename" title={pieces[0].name}>
                      {pieces[0].name}
                      <span className="when">
                        {Math.min(...pieces.map((c) => c.start)).toFixed(1)}–
                        {Math.max(
                          ...pieces.map((c) => c.start + c.length),
                        ).toFixed(1)}{" "}
                        s
                      </span>
                    </span>
                    <span className="takestate">{HEARD[heard]}</span>
                    <button
                      className="x"
                      title="Delete this take (Undo brings it back)"
                      onClick={() => {
                        const gesture = newGesture();
                        for (const c of pieces)
                          session.send({
                            type: "removeClip",
                            clipId: c.id,
                            gesture,
                          });
                      }}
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
                    <div
                      className={`lane ${selTrack === t.id ? "sel" : ""}`}
                      onMouseDown={laneDown(t)}
                      title="Drag across to select a range (Delete, ⌘C, ⌘D); click to move the playhead and select the track (S splits it there, ⌘V pastes there). L makes the range the project loop; ⇧L repeats it on this track. Drag a part's bar to move it, its ends to trim."
                    >
                      {stacked(t.clips).map((c) => (
                        <ClipView key={c.id} clip={c} pps={pps} win={win} />
                      ))}
                      {(t.loops ?? []).map((l0) => {
                        const l =
                          untilDrag?.id === l0.id
                            ? { ...l0, until: untilDrag.until }
                            : l0;
                        const n = l.end - l.start;
                        const times = (l.until - l.end) / n;
                        return (
                          <div key={l.id}>
                            {repeats(t.clips, l, win).map((c) => (
                              <div key={c.id} className="repeat">
                                <ClipView clip={c} pps={pps} win={win} />
                              </div>
                            ))}
                            {times < 200 &&
                              Array.from(
                                { length: Math.ceil(times - 1e-9) },
                                (_, k) => (
                                  <div
                                    key={k}
                                    className="repeatcut"
                                    style={{ left: (l.end + k * n) * pps }}
                                  />
                                ),
                              )}
                            <div
                              className="tloop"
                              style={{
                                left: l.start * pps,
                                width: (l.until - l.start) * pps,
                              }}
                            >
                              <div
                                className="tloopsrc"
                                style={{ width: n * pps }}
                                title={`Repeats ${l.start.toFixed(2)}–${l.end.toFixed(2)} s until ${l.until.toFixed(2)} s; edit the stretch and the repeats follow`}
                              >
                                {countEdit?.id === l.id ? (
                                  <input
                                    className="loopcount"
                                    type="number"
                                    min={0}
                                    max={1000}
                                    step={1}
                                    autoFocus
                                    value={countEdit.text}
                                    onMouseDown={(e) => e.stopPropagation()}
                                    onChange={(e) =>
                                      setCountEdit({
                                        id: l.id,
                                        text: e.target.value,
                                      })
                                    }
                                    onKeyDown={(e) => {
                                      if (e.key === "Escape")
                                        setCountEdit(null);
                                      if (e.key !== "Enter") return;
                                      const k = Number(countEdit.text);
                                      setCountEdit(null);
                                      if (!(k >= 0 && k <= 1000)) {
                                        session.error =
                                          "Repeats: a number from 0 to 1000";
                                        return;
                                      }
                                      session.send({
                                        type: "setTrackLoop",
                                        trackId: t.id,
                                        loopId: l.id,
                                        until: l.end + k * n,
                                      });
                                    }}
                                    onBlur={() => setCountEdit(null)}
                                  />
                                ) : (
                                  <span
                                    className="loopcountlabel"
                                    title="Click to type how many times it repeats"
                                    onMouseDown={(e) => e.stopPropagation()}
                                    onClick={() =>
                                      setCountEdit({
                                        id: l.id,
                                        text: String(
                                          Math.round(times * 100) / 100,
                                        ),
                                      })
                                    }
                                  >
                                    ↻ {Math.round(times * 100) / 100}×
                                  </span>
                                )}
                                <button
                                  className="x"
                                  title="Stop repeating (the stretch stays)"
                                  onMouseDown={(e) => e.stopPropagation()}
                                  onClick={() =>
                                    session.send({
                                      type: "removeTrackLoop",
                                      trackId: t.id,
                                      loopId: l.id,
                                    })
                                  }
                                >
                                  ×
                                </button>
                              </div>
                              <div
                                className="tloopend"
                                onMouseDown={untilDown(t, l0)}
                                title="Drag to set how many times it repeats (whole repeats; hold ⌥ to stop partway)"
                              />
                            </div>
                          </div>
                        );
                      })}
                      {regions(t.clips).map((rg) => (
                        <div
                          key={`${rg.from}`}
                          className="region"
                          style={{
                            left: rg.from * pps,
                            width: (rg.to - rg.from) * pps,
                          }}
                        >
                          <div
                            className="regionbar"
                            onMouseDown={regionDown(t, rg, "move")}
                            title="Drag to move this part of the track (every take with it)"
                          />
                          <div
                            className="regionedge start"
                            onMouseDown={regionDown(t, rg, "start")}
                            title="Drag to trim (or grow back) the start"
                          />
                          <div
                            className="regionedge end"
                            onMouseDown={regionDown(t, rg, "end")}
                            title="Drag to trim (or grow back) the end"
                          />
                        </div>
                      ))}
                      {range?.track === t.id && (
                        <div
                          className="rangesel"
                          style={{
                            left: range.from * pps,
                            width: (range.to - range.from) * pps,
                          }}
                        />
                      )}
                      {ghost?.track === t.id && (
                        <div
                          className="region ghost"
                          style={{
                            left: ghost.from * pps,
                            width: (ghost.to - ghost.from) * pps,
                          }}
                        />
                      )}
                    </div>
                    {takesOpen.has(t.id) &&
                      hasTakes(t.clips) &&
                      takes(t.clips).map(({ key, pieces, heard, spans }) => (
                        <TakeLane
                          key={key}
                          pieces={pieces}
                          heard={heard}
                          spans={spans}
                          pps={pps}
                          win={win}
                          selected={section}
                          onSelect={selectSection}
                          snap={snap}
                          range={
                            takeSel?.key === key
                              ? [takeSel.from, takeSel.to]
                              : null
                          }
                          onRange={(r) => {
                            setTakeSel(
                              r ? { key, pieces, from: r[0], to: r[1] } : null,
                            );
                            if (r) {
                              setSection(null);
                              setRange(null);
                            }
                          }}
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
  const parts: { take: number; clip: number; start: number; end: number }[] =
    [];
  for (const c of order) {
    const end = c.start + c.length;
    let cur = c.start;
    for (const [s, e] of covered) {
      if (e <= cur) continue;
      if (s >= end) break;
      if (s > cur)
        parts.push({ take: c.take ?? c.id, clip: c.id, start: cur, end: s });
      cur = Math.max(cur, e);
    }
    if (cur < end)
      parts.push({ take: c.take ?? c.id, clip: c.id, start: cur, end });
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

/** A heard stretch of a take: one of its sections, or a stretch where the take
 *  itself is on top (clip is then the take). What section editing acts on. */
export type Section = { take: number; clip: number; from: number; to: number };

/** A stretch of one track: a selected range, or a region being dragged. */
type TrackRange = { track: number; from: number; to: number };
/** A track loop's repeats as clips to draw (iss-npb5s0v), only those in win; the
 *  server makes the same for the engine. */
const repeats = (clips: Clip[], l: TrackLoop, win: [number, number]) => {
  const out: Clip[] = [];
  const n = l.end - l.start;
  const k0 = Math.max(1, Math.floor((win[0] - l.end) / n));
  for (let k = k0; (k - 1) * n < l.until - l.end - 1e-9 && k <= 1000; k++) {
    const d = k * n;
    if (l.start + d > win[1]) break;
    for (const c of stacked(clips)) {
      const from = Math.max(c.start, l.start);
      const to = Math.min(Math.min(c.start + c.length, l.end) + d, l.until) - d;
      if (to - from < 1e-6) continue;
      out.push({
        ...c,
        id: -(c.id * 1024 + k),
        start: from + d,
        offset: c.offset + (from - c.start),
        length: to - from,
      });
    }
  }
  return out;
};

/** A region: a stretch of a track with no gap or cut in it (iss-jtqjhdp). */
type Region = { from: number; to: number };
const regions = (clips: Clip[]): Region[] => {
  const out: Region[] = [];
  for (const c of clips.slice().sort((a, b) => a.start - b.start)) {
    const last = out[out.length - 1];
    if (last && c.start < last.to - 1e-6)
      last.to = Math.max(last.to, c.start + c.length);
    else out.push({ from: c.start, to: c.start + c.length });
  }
  return out;
};

/** The take rows, newest recording first: one per recording, in as many pieces
 *  as cutting the track (iss-jtqjhdp) left it, with its heard sections and whether
 *  all, some or none of it is heard. Sections are kept apart (not joined) so a
 *  split shows and each piece can be edited. */
const takes = (clips: Clip[]) => {
  const parts = heardParts(clips);
  // Pieces of one recording share its source and never overlap (a cut part
  // may have moved); the same file placed twice over the same time is two.
  const rows = new Map<string, Clip[]>();
  for (const c of clips.filter((c) => !c.take).sort((a, b) => a.id - b.id)) {
    const base = c.source;
    let n = 0;
    while (
      (rows.get(`${base}#${n}`) ?? []).some(
        (o) =>
          o.start < c.start + c.length - 1e-6 &&
          c.start < o.start + o.length - 1e-6,
      )
    )
      n++;
    const key = `${base}#${n}`;
    rows.set(key, [...(rows.get(key) ?? []), c]);
  }
  return [...rows.entries()]
    .map(([key, pieces]) => {
      pieces.sort((a, b) => a.start - b.start);
      const ids = new Set(pieces.map((c) => c.id));
      const spans = parts
        .filter((p) => ids.has(p.take))
        .sort((a, b) => a.start - b.start)
        .reduce<Section[]>((m, p) => {
          const last = m[m.length - 1];
          if (
            last &&
            last.clip === p.clip &&
            Math.abs(last.to - p.start) < 1e-6
          )
            last.to = p.end;
          else m.push({ take: p.take, clip: p.clip, from: p.start, to: p.end });
          return m;
        }, []);
      const total = spans.reduce((n, x) => n + x.to - x.from, 0);
      const length = pieces.reduce((n, c) => n + c.length, 0);
      const heard: Heard =
        total >= length - 1e-6 ? "heard" : total <= 1e-6 ? "hidden" : "partly";
      const first = Math.min(...pieces.map((c) => c.id));
      return { key, pieces, heard, spans, first };
    })
    .sort((a, b) => b.first - a.first);
};

/** Chooses a take (all its pieces) for from..to, or all of it: one undo step. */
const chooseIn = (pieces: Clip[], from?: number, to?: number) => {
  const gesture = newGesture();
  for (const c of pieces) {
    if (from === undefined || to === undefined) {
      session.send({ type: "chooseTake", clipId: c.id, gesture });
      continue;
    }
    const f = Math.max(from, c.start),
      t = Math.min(to, c.start + c.length);
    if (t - f >= 0.01)
      session.send({
        type: "chooseTake",
        clipId: c.id,
        from: f,
        to: t,
        gesture,
      });
  }
};
/** Erases from..to of a take (iss-qwftyyv), every piece in it: one undo step. */
const eraseIn = (pieces: Clip[], from: number, to: number) => {
  const gesture = newGesture();
  for (const c of pieces) {
    const f = Math.max(from, c.start),
      t = Math.min(to, c.start + c.length);
    if (t - f >= 0.01)
      session.send({
        type: "eraseTake",
        clipId: c.id,
        from: f,
        to: t,
        gesture,
      });
  }
};

/** One take's row: its waveform and its heard sections (highlighted).
 *  - Off a section: drag across to play that stretch of this take; click to
 *    play all of it (comping).
 *  - On a section (iss-4h3ks5r): click selects it (Delete removes it, S
 *    splits it at the playhead); drag its body to slide the choice along the
 *    take, or an edge to move that cut; ⌘+click splits it there. */
function TakeLane({
  pieces,
  heard,
  spans,
  pps,
  win,
  selected,
  onSelect,
  snap,
  range,
  onRange,
}: {
  pieces: Clip[];
  heard: Heard;
  spans: Section[];
  pps: number;
  win: [number, number];
  selected: Section | null;
  onSelect: (s: Section | null) => void;
  snap: (sec: number, e?: { altKey: boolean }) => number;
  /** The stretch selected on this row (iss-qwftyyv): Delete erases it from the
   *  take, Enter or a click in it chooses it. */
  range: [number, number] | null;
  onRange: (r: [number, number] | null) => void;
}) {
  const clip = pieces[0];
  const [sel, setSel] = useState<[number, number] | null>(null);
  // A section being dragged: which, and where it would go.
  const [moving, setMoving] = useState<{
    s: Section;
    to: [number, number];
  } | null>(null);
  const px = (sec: number) => sec * pps;
  const rowStart = clip.start;
  const rowEnd = Math.max(...pieces.map((c) => c.start + c.length));
  // A section moves only inside its own piece of the take.
  const pieceOf = (sp: Section) => pieces.find((c) => c.id === sp.take) ?? clip;
  const EDGE = 6; // px either side of a cut that grabs it

  // What is under x (client px): a section's edge or body, or nothing.
  const hit = (x: number, r: DOMRect) => {
    const sec = (x - r.left) / pps;
    for (const sp of spans) {
      const l = Math.abs(x - r.left - px(sp.from)),
        rr = Math.abs(x - r.left - px(sp.to));
      if (l <= EDGE && l <= rr && sec <= sp.to)
        return { sp, zone: "left" as const, sec };
      if (rr <= EDGE && sec >= sp.from)
        return { sp, zone: "right" as const, sec };
      if (sec > sp.from && sec < sp.to)
        return { sp, zone: "body" as const, sec };
    }
    return { sp: null, zone: null, sec };
  };

  const hover = (e: React.MouseEvent<HTMLDivElement>) => {
    if (moving || sel) return;
    const h = hit(e.clientX, e.currentTarget.getBoundingClientRect());
    e.currentTarget.style.cursor =
      h.zone === "left" || h.zone === "right"
        ? "ew-resize"
        : h.zone === "body"
          ? e.metaKey
            ? "crosshair"
            : h.sp && isSel(h.sp)
              ? "grab"
              : ""
          : "";
  };

  const down = (e: React.MouseEvent<HTMLDivElement>) => {
    if (e.button !== 0) return;
    e.stopPropagation();
    e.preventDefault();
    const r = e.currentTarget.getBoundingClientRect();
    const x0 = e.clientX;
    const h = hit(x0, r);
    const inRange = range !== null && h.sec >= range[0] && h.sec <= range[1];

    // On a section: ⌘+click splits; its edges move the cut; its body slides it
    // once it is selected (click first). Otherwise a drag selects a stretch.
    if (h.sp && !inRange && (e.metaKey || h.zone !== "body" || isSel(h.sp))) {
      const sp = h.sp;
      if (e.metaKey) {
        const at = snap(h.sec, e);
        if (at - sp.from >= 0.01 && sp.to - at >= 0.01)
          session.send({ type: "splitSection", clipId: sp.clip, at });
        onSelect(null);
        return;
      }
      onSelect(sp);
      onRange(null);
      const len = sp.to - sp.from;
      const pc = pieceOf(sp);
      const pStart = pc.start,
        pEnd = pc.start + pc.length;
      const place = (ev: {
        clientX: number;
        altKey: boolean;
      }): [number, number] => {
        const d = (ev.clientX - x0) / pps;
        if (h.zone === "left")
          return [
            Math.min(sp.to - 0.01, Math.max(pStart, snap(sp.from + d, ev))),
            sp.to,
          ];
        if (h.zone === "right")
          return [
            sp.from,
            Math.max(sp.from + 0.01, Math.min(pEnd, snap(sp.to + d, ev))),
          ];
        const f = Math.min(pEnd - len, Math.max(pStart, snap(sp.from + d, ev)));
        return [f, f + len];
      };
      const move = (ev: MouseEvent) => {
        if (Math.abs(ev.clientX - x0) >= 4) setMoving({ s: sp, to: place(ev) });
      };
      const up = (ev: MouseEvent) => {
        window.removeEventListener("mousemove", move);
        window.removeEventListener("mouseup", up);
        setMoving(null);
        if (Math.abs(ev.clientX - x0) < 4) return; // a click: selected
        const [newFrom, newTo] = place(ev);
        if (
          Math.abs(newFrom - sp.from) < 1e-6 &&
          Math.abs(newTo - sp.to) < 1e-6
        )
          return;
        session.send({
          type: "moveSection",
          clipId: sp.clip,
          from: sp.from,
          to: sp.to,
          newFrom,
          newTo,
        });
        onSelect(null);
      };
      window.addEventListener("mousemove", move);
      window.addEventListener("mouseup", up);
      return;
    }

    onSelect(null);
    const at = (x: number, ev: { altKey: boolean }) =>
      Math.min(rowEnd, Math.max(rowStart, snap((x - r.left) / pps, ev)));
    const s0 = at(x0, e);
    const move = (ev: MouseEvent) => {
      if (Math.abs(ev.clientX - x0) >= 4)
        setSel([
          Math.min(s0, at(ev.clientX, ev)),
          Math.max(s0, at(ev.clientX, ev)),
        ]);
    };
    const up = (ev: MouseEvent) => {
      window.removeEventListener("mousemove", move);
      window.removeEventListener("mouseup", up);
      setSel(null);
      if (Math.abs(ev.clientX - x0) < 4) {
        // A click: in the selection, choose it; on a section, select it;
        // elsewhere, let the selection go, or with none, choose the whole take.
        if (inRange) chooseIn(pieces, range![0], range![1]);
        else if (h.sp) onSelect(h.sp);
        else if (!range && heard !== "heard") chooseIn(pieces);
        onRange(null);
        return;
      }
      const [from, to] = [
        Math.min(s0, at(ev.clientX, ev)),
        Math.max(s0, at(ev.clientX, ev)),
      ];
      onRange(to - from >= 0.01 ? [from, to] : null);
    };
    window.addEventListener("mousemove", move);
    window.addEventListener("mouseup", up);
  };

  const isSel = (sp: Section) =>
    selected !== null &&
    selected.clip === sp.clip &&
    Math.abs(selected.from - sp.from) < 1e-6 &&
    Math.abs(selected.to - sp.to) < 1e-6;
  return (
    <div
      className={`takelane ${heard}`}
      title={`${clip.name}: drag across to select a stretch (Delete erases it from this take; Enter or a click in it plays it), click to play all of it. On a highlighted section: click to select it (Delete stops it playing there, S splits at the playhead, then drag it to slide it), drag an edge to move that cut, ⌘+click to split.`}
      onMouseDown={down}
      onMouseMove={hover}
    >
      {pieces.map((c) => (
        <ClipView key={c.id} clip={c} pps={pps} win={win} />
      ))}
      {spans.map((sp) =>
        moving && moving.s === sp ? null : (
          <div
            key={`${sp.clip}-${sp.from}`}
            className={`heardspan ${isSel(sp) ? "sel" : ""}`}
            style={{ left: px(sp.from), width: px(sp.to - sp.from) }}
          />
        ),
      )}
      {moving && (
        <div
          className="heardspan sel moving"
          style={{
            left: px(moving.to[0]),
            width: px(moving.to[1] - moving.to[0]),
          }}
        />
      )}
      {!sel && range && (
        <div
          className="compsel kept"
          style={{ left: px(range[0]), width: px(range[1] - range[0]) }}
        />
      )}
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
