import { useEffect } from "react";
import type { AudioPref, AudioState, DeviceType } from "./protocol";
import { session } from "./session";

// Device chooser. Two columns of the same fields: "My default" (saved per user,
// for every project) and "This project" (saved in the project, overriding mine
// field by field). The host resolves the layers and reports what actually opened.

const COMMON_RATES = [44100, 48000, 88200, 96000];
const COMMON_BUFFERS = [32, 64, 128, 256, 512, 1024, 2048];

type Props = { state: AudioState; project: AudioPref | null; onClose: () => void };

export function AudioSettings({ state, project, onClose }: Props) {
  useEffect(() => {
    session.send({ type: "scanDevices" }); // pick up anything plugged in since
    const onKey = (e: KeyboardEvent) => e.key === "Escape" && onClose();
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose]);

  const cur = state.current;
  const rates = cur.sampleRates?.length ? cur.sampleRates : COMMON_RATES;
  const buffers = (cur.bufferSizes?.length ? cur.bufferSizes : COMMON_BUFFERS).filter((b) => b >= 16 && b <= 4096);

  return (
    <div className="overlay" onMouseDown={(e) => e.target === e.currentTarget && onClose()}>
      <div className="dialog audio-settings" role="dialog" aria-label="Audio devices">
        <div className="dialog-head">
          <h2>Audio devices</h2>
          <button onClick={() => session.send({ type: "scanDevices" })}>Rescan</button>
          <button onClick={onClose}>Done</button>
        </div>

        <div className="now">
          <div>
            <span className="muted">Output</span> {cur.output || "—"} <span className="muted">({cur.outputChannels} ch)</span>
          </div>
          <div>
            <span className="muted">Input</span> {[cur.input, ...(cur.extraInputs ?? [])].filter(Boolean).join(" + ") || "none"}
            {cur.input && <span className="muted"> ({cur.inputChannels} ch)</span>}
          </div>
          <div>
            <span className="muted">Format</span> {cur.sampleRate ? `${cur.sampleRate / 1000} kHz` : "—"} ·{" "}
            {cur.bufferSize} samples
            {cur.sampleRate > 0 && cur.bufferSize > 0 && (
              <span className="muted"> ({((cur.bufferSize / cur.sampleRate) * 1000).toFixed(1)} ms)</span>
            )}
          </div>
        </div>

        {state.warnings?.length ? (
          <ul className="warnings">
            {state.warnings.map((w) => (
              <li key={w}>{w}</li>
            ))}
          </ul>
        ) : null}

        <div className="columns">
          <Column
            title="My default"
            hint="Every project, unless it says otherwise. Saved for you on this computer."
            pref={state.user}
            inherit="System default"
            available={state.available}
            rates={rates}
            buffers={buffers}
            onChange={(audio) => session.send({ type: "setUserAudio", audio })}
          />
          <Column
            title="This project"
            hint="Saved with the project; overrides your default where set. Undoable."
            pref={project ?? {}}
            inherit="Use my default"
            available={state.available}
            rates={rates}
            buffers={buffers}
            onChange={(audio) => session.send({ type: "setProjectAudio", audio })}
            onClear={project ? () => session.send({ type: "setProjectAudio" }) : undefined}
          />
        </div>
      </div>
    </div>
  );
}

type ColumnProps = {
  title: string;
  hint: string;
  pref: AudioPref;
  inherit: string;
  available: DeviceType[];
  rates: number[];
  buffers: number[];
  onChange: (p: AudioPref) => void;
  onClear?: () => void;
};

function Column({ title, hint, pref, inherit, available, rates, buffers, onChange, onClear }: ColumnProps) {
  const driver = available.find((t) => t.type === pref.type) ?? available[0];
  const set = (patch: Partial<AudioPref>) => {
    const next: AudioPref = { ...pref, ...patch };
    for (const k of Object.keys(next) as (keyof AudioPref)[]) if (!next[k]) delete next[k];
    onChange(next);
  };
  // Keep a saved name visible even when that device is unplugged.
  const withSaved = (names: string[], saved?: string) =>
    saved && saved !== "none" && !names.includes(saved) ? [...names, saved] : names;

  return (
    <section className="column">
      <h3>
        {title}
        {onClear && (
          <button className="link" onClick={onClear}>
            clear
          </button>
        )}
      </h3>
      <p className="muted hint">{hint}</p>
      {available.length > 1 && (
        <Field label="Driver" value={pref.type ?? ""} onChange={(v) => set({ type: v, input: "", output: "" })}>
          <option value="">{inherit}</option>
          {available.map((t) => (
            <option key={t.type}>{t.type}</option>
          ))}
        </Field>
      )}
      <Field label="Output" value={pref.output ?? ""} onChange={(v) => set({ output: v })}>
        <option value="">
          {inherit}
          {inherit === "System default" && driver ? ` (${driver.defaultOutput})` : ""}
        </option>
        {withSaved(driver?.outputs ?? [], pref.output).map((n) => (
          <option key={n} value={n}>
            {n}
            {driver?.outputs.includes(n) ? "" : " (not connected)"}
          </option>
        ))}
      </Field>
      <Field label="Input" value={pref.input ?? ""} onChange={(v) => set({ input: v })}>
        <option value="">
          {inherit}
          {inherit === "System default" && driver ? ` (${driver.defaultInput})` : ""}
        </option>
        <option value="none">None</option>
        {withSaved(driver?.inputs ?? [], pref.input).map((n) => (
          <option key={n} value={n}>
            {n}
            {driver?.inputs.includes(n) ? "" : " (not connected)"}
          </option>
        ))}
      </Field>
      <Field label="Sample rate" value={String(pref.sampleRate ?? "")} onChange={(v) => set({ sampleRate: Number(v) || undefined })}>
        <option value="">{inherit === "System default" ? "Device default" : inherit}</option>
        {[...new Set([...rates, ...(pref.sampleRate ? [pref.sampleRate] : [])])].map((r) => (
          <option key={r} value={r}>
            {r / 1000} kHz
          </option>
        ))}
      </Field>
      <Field label="Buffer" value={String(pref.bufferSize ?? "")} onChange={(v) => set({ bufferSize: Number(v) || undefined })}>
        <option value="">{inherit === "System default" ? "App default" : inherit}</option>
        {[...new Set([...buffers, ...(pref.bufferSize ? [pref.bufferSize] : [])])].map((b) => (
          <option key={b} value={b}>
            {b} samples
          </option>
        ))}
      </Field>
    </section>
  );
}

function Field(props: { label: string; value: string; onChange: (v: string) => void; children: React.ReactNode }) {
  return (
    <label className="field">
      <span>{props.label}</span>
      <select value={props.value} onChange={(e) => props.onChange(e.target.value)}>
        {props.children}
      </select>
    </label>
  );
}
