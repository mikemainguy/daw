import { useEffect, useRef, useState } from "react";
import {
  newGesture,
  type Effect,
  type EffectParam,
  type EffectType,
  type Track,
} from "./protocol";
import { session } from "./session";

// A track's effects chain (iss-adsvbwr): add, bypass, remove, drag to reorder,
// and a knob per parameter. The whole chain goes to the server on every change
// (setTrackEffects); knob drags share a gesture so each is one undo step.
// Takes are recorded dry; what you hear while monitoring is the input through
// this chain. During a record pass only values and bypass can change.

// The catalogue: built-ins, then scanned AU plugins (iss-hm0wkg6). It changes
// when a scan finds plugins; info.effectsVersion says so.
let typesCache: { version: number; types: Promise<EffectType[]> } | null = null;
const loadTypes = (version: number) => {
  if (typesCache?.version !== version)
    typesCache = {
      version,
      types: fetch("/api/effects").then(
        (r) => r.json() as Promise<EffectType[]>,
      ),
    };
  return typesCache.types;
};

export function useEffectTypes(): EffectType[] {
  const version = session.info?.effectsVersion ?? 0;
  const [types, setTypes] = useState<EffectType[]>([]);
  useEffect(() => {
    loadTypes(version).then(setTypes, () => (typesCache = null));
  }, [version]);
  return types;
}

const rescan = () => fetch("/api/plugins/rescan", { method: "POST" });

const isPlugin = (type: string) => type.startsWith("plugin:");
const MANY = 8; // plugin knobs shown before "all parameters"

const send = (trackId: number, effects: Effect[], gesture?: string) =>
  session.send({ type: "setTrackEffects", trackId, effects, gesture });

export function EffectsPanel({
  track,
  onClose,
}: {
  track: Track;
  onClose: () => void;
}) {
  const types = useEffectTypes();
  const recording = session.info?.recording ?? false;
  const chain = track.effects ?? [];
  const [dragFrom, setDragFrom] = useState<number | null>(null);
  // Only the ⠿ handle reorders: an effect is draggable while the handle is held,
  // so presses anywhere else (knobs, buttons) never start a drag (dec: handle-only).
  const [grabbed, setGrabbed] = useState<number | null>(null);
  const [showAll, setShowAll] = useState<Record<number, boolean>>({});
  const scan = session.info?.pluginScan;
  const builtIn = types.filter((t) => t.kind !== "plugin");
  const plugins = types.filter((t) => t.kind === "plugin");

  const replace = (i: number, e: Effect, gesture?: string) =>
    send(
      track.id,
      chain.map((x, j) => (j === i ? e : x)),
      gesture,
    );

  const move = (from: number, to: number) => {
    if (from === to) return;
    const next = chain.slice();
    const [e] = next.splice(from, 1);
    next.splice(to, 0, e);
    send(track.id, next);
  };

  return (
    <div
      className="fx-panel"
      role="dialog"
      aria-label={`${track.name} effects`}
    >
      <div className="fx-head">
        <h3>{track.name} effects</h3>
        <button className="x" title="Close" onClick={onClose}>
          ×
        </button>
      </div>
      <p className="fx-note">
        Recorded dry. Effects shape what you hear, live and on playback.
      </p>
      {chain.length === 0 && <p className="fx-empty">No effects yet.</p>}
      {chain.map((e, i) => {
        const type = types.find((t) => t.type === e.type);
        const delay = session.info?.effectLatencyMs?.[e.id] ?? 0;
        const skipped = session.info?.skippedEffects?.includes(e.id) ?? false;
        return (
          <div
            key={e.id}
            className={`fx ${e.bypass || skipped ? "bypassed" : ""} ${dragFrom === i ? "dragging" : ""}`}
            draggable={!recording && grabbed === i}
            onDragStart={(ev) => {
              if (grabbed !== i) {
                ev.preventDefault();
                return;
              }
              setDragFrom(i);
              ev.dataTransfer.effectAllowed = "move";
            }}
            onDragOver={(ev) => {
              if (dragFrom !== null) ev.preventDefault();
            }}
            onDrop={(ev) => {
              ev.preventDefault();
              if (dragFrom !== null) move(dragFrom, i);
              setDragFrom(null);
            }}
            onDragEnd={() => {
              setDragFrom(null);
              setGrabbed(null);
            }}
          >
            <div className="fx-row">
              <span
                className={`grip ${recording ? "off" : ""}`}
                title={recording ? "Not while recording" : "Drag to reorder"}
                onPointerDown={() => setGrabbed(i)}
                onPointerUp={() => setGrabbed(null)}
              >
                ⠿
              </span>
              <span
                className="fx-name"
                title={
                  type?.manufacturer
                    ? `${type.name} by ${type.manufacturer}`
                    : undefined
                }
              >
                {type?.name ?? (isPlugin(e.type) ? "Missing plugin" : e.type)}
              </span>
              {skipped ? (
                <span
                  className="fx-delay skipped"
                  title={`Delays its track by ${delay.toFixed(1)} ms, so it is skipped while a track plays its live input (low-latency monitoring). It comes back when monitoring stops.`}
                >
                  skipped
                </span>
              ) : (
                delay >= 0.5 && (
                  <span
                    className={`fx-delay ${delay > 10 ? "slow" : ""}`}
                    title="How much this effect delays its track. While anything is monitored live, every track is held back to the slowest effect, unless low-latency monitoring skips it."
                  >
                    +{delay < 10 ? delay.toFixed(1) : Math.round(delay)} ms
                  </span>
                )
              )}
              {type?.kind === "plugin" && (
                <button
                  className="fx-window"
                  title="Open the plugin's own window (on the Mac running the daw); changes there show here"
                  onClick={() =>
                    session.send({ type: "openEffectWindow", effectId: e.id })
                  }
                >
                  Window
                </button>
              )}
              <button
                className={`bypass ${e.bypass ? "" : "on"}`}
                title={
                  e.bypass ? "Bypassed: click to enable" : "On: click to bypass"
                }
                onClick={() => replace(i, { ...e, bypass: !e.bypass })}
              >
                {e.bypass ? "Off" : "On"}
              </button>
              <button
                className="x"
                title={recording ? "Not while recording" : "Remove"}
                disabled={recording}
                onClick={() =>
                  send(
                    track.id,
                    chain.filter((_, j) => j !== i),
                  )
                }
              >
                ×
              </button>
            </div>
            {!type && isPlugin(e.type) && (
              <p className="fx-missing">
                Not installed or not scanned here (
                {e.type.slice("plugin:".length)}). Kept in the project, silent.
              </p>
            )}
            {type && (
              <div className="knobs">
                {(showAll[e.id] ? type.params : type.params.slice(0, MANY)).map(
                  (p) => (
                    <Knob
                      key={p.id}
                      param={p}
                      plugin={type.kind === "plugin"}
                      value={e.params?.[p.id] ?? p.default}
                      onChange={(v, gesture) =>
                        replace(
                          i,
                          { ...e, params: { ...e.params, [p.id]: v } },
                          gesture,
                        )
                      }
                    />
                  ),
                )}
              </div>
            )}
            {type && type.params.length > MANY && (
              <button
                className="link fx-more"
                onClick={() =>
                  setShowAll({ ...showAll, [e.id]: !showAll[e.id] })
                }
              >
                {showAll[e.id]
                  ? "Fewer parameters"
                  : `All ${type.params.length} parameters`}
              </button>
            )}
          </div>
        );
      })}
      <select
        className="fx-add"
        value=""
        disabled={recording || types.length === 0}
        title={
          recording
            ? "Not while recording"
            : "Add an effect at the end of the chain"
        }
        onChange={(ev) => {
          const v = ev.target.value;
          if (v === "rescan") rescan();
          else if (v) send(track.id, [...chain, { id: 0, type: v }]);
        }}
      >
        <option value="">+ Add effect…</option>
        <optgroup label="Built in">
          {builtIn.map((t) => (
            <option key={t.type} value={t.type}>
              {t.name}
            </option>
          ))}
        </optgroup>
        <optgroup
          label={
            plugins.length ? "Audio Units" : "Audio Units (none scanned yet)"
          }
        >
          {plugins.map((t) => (
            <option key={t.type} value={t.type}>
              {t.name}
              {t.manufacturer ? ` (${t.manufacturer})` : ""}
            </option>
          ))}
          <option value="rescan" disabled={!!scan}>
            Rescan plugins…
          </option>
        </optgroup>
      </select>
      {scan && <p className="fx-note">{scan}…</p>}
    </div>
  );
}

// ---- knob -------------------------------------------------------------------

const SWEEP = 270; // degrees
const logScale = (p: EffectParam) => p.unit === "Hz" && p.min > 0;
const toUnit = (p: EffectParam, v: number) =>
  logScale(p)
    ? Math.log(v / p.min) / Math.log(p.max / p.min)
    : (v - p.min) / (p.max - p.min);
const fromUnit = (p: EffectParam, u: number) => {
  u = Math.min(1, Math.max(0, u));
  return logScale(p)
    ? p.min * Math.pow(p.max / p.min, u)
    : p.min + u * (p.max - p.min);
};

export function formatValue(p: EffectParam, v: number, plugin = false): string {
  // A plugin's values are 0..1 and its unit label describes its own scale, so
  // show the position (or the step), not a number in a unit it isn't.
  if (plugin) {
    if (p.texts?.length)
      return p.texts[
        Math.round(Math.min(1, Math.max(0, v)) * (p.texts.length - 1))
      ];
    return p.steps && p.steps > 1
      ? `${Math.round(v * (p.steps - 1)) + 1} / ${p.steps}`
      : `${Math.round(v * 100)}%`;
  }
  const digits = Math.abs(v) >= 100 ? 0 : Math.abs(v) >= 10 ? 1 : 2;
  if (p.unit === "Hz" && v >= 1000)
    return `${(v / 1000).toFixed(v >= 10000 ? 1 : 2)} kHz`;
  if (p.unit === ":1") return `${v.toFixed(1)}:1`;
  return `${v.toFixed(digits)}${p.unit ? (p.unit === "%" ? "%" : ` ${p.unit}`) : ""}`;
}

/** Drag up/down to turn (Shift for fine), double-click for the default. */
function Knob({
  param,
  value,
  plugin = false,
  onChange,
}: {
  param: EffectParam;
  value: number;
  plugin?: boolean;
  onChange: (v: number, gesture?: string) => void;
}) {
  const [drag, setDrag] = useState<number | null>(null); // local value while dragging
  const start = useRef<{ y: number; u: number; gesture: string } | null>(null);
  const shown = drag ?? value;
  const u = toUnit(param, shown);
  const angle = -SWEEP / 2 + u * SWEEP;
  const arc = (from: number, to: number) => {
    const r = 14;
    const pt = (deg: number) => {
      const rad = ((deg - 90) * Math.PI) / 180;
      return `${18 + r * Math.cos(rad)} ${18 + r * Math.sin(rad)}`;
    };
    return `M ${pt(from)} A ${r} ${r} 0 ${to - from > 180 ? 1 : 0} 1 ${pt(to)}`;
  };

  return (
    <div
      className="knob"
      title={`${param.name}: ${formatValue(param, shown, plugin)}`}
    >
      <svg
        width="36"
        height="36"
        onPointerDown={(e) => {
          // The knob owns this press: no text selection, no drag of anything around it.
          e.preventDefault();
          e.stopPropagation();
          e.currentTarget.setPointerCapture(e.pointerId);
          start.current = { y: e.clientY, u, gesture: newGesture() };
        }}
        onPointerMove={(e) => {
          const s = start.current;
          if (!s) return;
          const v = fromUnit(
            param,
            s.u + (s.y - e.clientY) / (e.shiftKey ? 800 : 160),
          );
          setDrag(v);
          onChange(v, s.gesture);
        }}
        onPointerUp={() => {
          start.current = null;
          setDrag(null);
        }}
        onPointerCancel={() => {
          start.current = null;
          setDrag(null);
        }}
        onDragStart={(e) => e.preventDefault()}
        onDoubleClick={() => onChange(param.default)}
      >
        <path d={arc(-SWEEP / 2, SWEEP / 2)} className="track" />
        {u > 0.001 && <path d={arc(-SWEEP / 2, angle)} className="fill" />}
        <line
          x1="18"
          y1="18"
          x2={18 + 10 * Math.sin((angle * Math.PI) / 180)}
          y2={18 - 10 * Math.cos((angle * Math.PI) / 180)}
          className="pointer"
        />
      </svg>
      <div className="knob-name">{param.name}</div>
      <div className="knob-value">{formatValue(param, shown, plugin)}</div>
    </div>
  );
}
