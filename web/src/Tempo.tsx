import { useEffect, useState } from "react";
import type { Clip, Project, TempoResult } from "./protocol";
import { session } from "./session";

const fmt = (bpm: number) => (Math.round(bpm * 100) / 100).toString();

/** Find the tempo from a clip (iss-4xcbrp1, dec-rptsd8g): one steady tempo and
 *  where bar 1 falls; apply sets the tempo and lines the bars up with the music. */
export function TempoDialog({
  project,
  onClose,
}: {
  project: Project;
  onClose: () => void;
}) {
  const clips = project.tracks.flatMap((t) =>
    t.clips.filter((c) => !c.take).map((c) => ({ clip: c, track: t.name })),
  );
  const longest = clips.reduce<Clip | null>(
    (b, { clip }) => (!b || clip.length > b.length ? clip : b),
    null,
  );
  const [clipId, setClipId] = useState<number | null>(longest?.id ?? null);
  const [res, setRes] = useState<TempoResult | null>(null);
  const [readings, setReadings] = useState<number[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [align, setAlign] = useState(true);

  const detect = async (id: number, hint?: number) => {
    setBusy(true);
    setError(null);
    const r = await session.request({
      type: "detectTempo",
      clipId: id,
      bpm: hint,
    });
    setBusy(false);
    if (!r.ok || !r.tempo) {
      setError(r.error ?? "no tempo found");
      return;
    }
    setRes(r.tempo);
    if (hint === undefined) {
      // The first answer and its other readings; ×2 and ÷2 of each are offered too.
      const t = r.tempo;
      setReadings([t.bpm, ...(t.alternatives ?? [])]);
    }
  };

  useEffect(() => {
    if (clipId !== null) detect(clipId);
  }, [clipId]);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => e.key === "Escape" && onClose();
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose]);

  const beat = res ? 60 / res.bpm : 0;
  const choices = readings
    .flatMap((b) => [b, b * 2, b / 2])
    .filter((b) => b >= 30 && b <= 300)
    .filter((b, i, a) => a.findIndex((x) => Math.abs(x / b - 1) < 0.02) === i)
    .sort((a, b) => a - b);

  return (
    <div
      className="overlay"
      onMouseDown={(e) => e.target === e.currentTarget && onClose()}
    >
      <div
        className="dialog tempo-dialog"
        role="dialog"
        aria-label="Find the tempo"
      >
        <div className="dialog-head">
          <h2>Find the tempo</h2>
          <button onClick={onClose}>Cancel</button>
        </div>
        {clips.length === 0 ? (
          <p className="muted">Import or record some audio first.</p>
        ) : (
          <>
            <label className="row">
              From
              <select
                value={clipId ?? ""}
                onChange={(e) => setClipId(Number(e.target.value))}
              >
                {clips.map(({ clip, track }) => (
                  <option key={clip.id} value={clip.id}>
                    {track}: {clip.name} ({clip.start.toFixed(1)}–
                    {(clip.start + clip.length).toFixed(1)} s)
                  </option>
                ))}
              </select>
            </label>
            {busy && <p className="muted">Listening…</p>}
            {error && !busy && <p className="error">{error}</p>}
            {res && !busy && (
              <>
                <div className="tempo-big">
                  {fmt(res.bpm)} <span className="muted">BPM</span>
                </div>
                {res.confidence < 6 && (
                  <p className="muted">
                    The beat is faint here; check it by ear.
                  </p>
                )}
                <div className="row readings">
                  <span className="muted">Other readings</span>
                  {choices.map((b) => (
                    <button
                      key={b}
                      className={Math.abs(b / res.bpm - 1) < 0.02 ? "on" : ""}
                      title="Detect again at this tempo (double time, half time, or another feel)"
                      onClick={() => clipId !== null && detect(clipId, b)}
                    >
                      {fmt(b)}
                    </button>
                  ))}
                </div>
                <div className="row">
                  <span className="muted">Bar 1 on the beat at</span>{" "}
                  {res.downbeat.toFixed(2)} s
                  <button
                    title="A beat earlier"
                    onClick={() =>
                      setRes({ ...res, downbeat: res.downbeat - beat })
                    }
                  >
                    ◀ beat
                  </button>
                  <button
                    title="A beat later"
                    onClick={() =>
                      setRes({ ...res, downbeat: res.downbeat + beat })
                    }
                  >
                    beat ▶
                  </button>
                </div>
                <label className="row">
                  <input
                    type="checkbox"
                    checked={align}
                    onChange={(e) => setAlign(e.target.checked)}
                  />
                  Line up the bars: move every clip (by less than a bar) so this
                  beat starts a bar
                </label>
                <div className="row end">
                  <span className="muted">
                    One undo step. Turn on the click (K) to check it.
                  </span>
                  <button
                    className="primary"
                    onClick={() => {
                      session.send({
                        type: "setTempoFromAudio",
                        bpm: res.bpm,
                        downbeat: align ? res.downbeat : undefined,
                      });
                      onClose();
                    }}
                  >
                    Set {fmt(res.bpm)} BPM
                  </button>
                </div>
              </>
            )}
          </>
        )}
      </div>
    </div>
  );
}
