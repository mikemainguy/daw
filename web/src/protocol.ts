// Wire formats. Keep in sync with host/session (snapshot, patch, commands),
// host/server (status, result), host/meters/poller.go and host/peaks/peaks.go.

export type Clip = {
  id: number;
  name: string;
  /** bundle-relative, e.g. "audio/take.wav" */
  source: string;
  start: number;
  offset: number;
  length: number;
  gainDb: number;
  /** stacking where clips overlap: the highest (layer, id) is heard */
  layer?: number;
  /** a comped section: this clip plays part of take clip `take` (take lanes list takes only) */
  take?: number;
};

/** What a track records from: a channel (or stereo pair) of the open audio input, or a MIDI input. */
export type Input = {
  kind: "audio" | "midi";
  device: string;
  /** audio: 0-based first channel */
  channel?: number;
  /** audio: 1 or 2 */
  channels?: number;
  /** absent means auto */
  monitor?: "auto" | "off" | "on";
};

export type Track = {
  id: number;
  name: string;
  color?: string;
  gainDb: number;
  pan: number;
  mute: boolean;
  solo: boolean;
  input?: Input;
  /** processes the track in order, before gain/pan; takes are recorded dry */
  effects?: Effect[];
  clips: Clip[];
  /** stretches that repeat (iss-npb5s0v), linked: start..end plays again from end until `until` */
  loops?: TrackLoop[];
};

export type Span = { start: number; end: number };
export type TrackLoop = { id: number; start: number; end: number; until: number };

/** One effect on a track. id 0 in a command: a new effect (the server assigns one). */
/** A plugin effect also carries its opaque saved state, which the client passes back unchanged. */
export type Effect = { id: number; type: string; bypass?: boolean; params?: Record<string, number>; state?: string };

/** From GET /api/effects. */
export type EffectParam = {
  id: string;
  name: string;
  min: number;
  max: number;
  default: number;
  unit: string;
  /** >0: a discrete parameter with this many values */
  steps?: number;
  /** a plugin's own display of its values across the range (show the nearest) */
  texts?: string[];
};
/** kind "plugin": a hosted AU effect (type "plugin:…"), params normalised 0..1 */
export type EffectType = { type: string; name: string; kind?: string; manufacturer?: string; params: EffectParam[] };

export type Project = {
  schemaVersion: number;
  name: string;
  tempoBpm: number;
  timeSig: { num: number; den: number };
  master: { gainDb: number };
  /** the click and count-in; level 0.2..1 (absent: 0.6), countInBars 0..2 */
  metronome?: Metronome;
  /** low-latency monitoring; absent: on, 10 ms */
  monitoring?: Monitoring;
  /** the stretch the transport loops (iss-npb5s0v); absent or end 0: the whole project */
  loop?: Span;
  tracks: Track[];
  nextId: number;
  /** device override for this project; absent: the user's default applies */
  audio?: AudioPref | null;
};

/** Low-latency monitoring (iss-frach61): while a track plays its live input,
 *  effects delaying by more than limitMs (absent: 10) are skipped, unless
 *  keepSlowEffects. */
export type Monitoring = {
  keepSlowEffects?: boolean;
  limitMs?: number;
};

export type Metronome = {
  on?: boolean;
  level?: number;
  recordOnly?: boolean;
  countInBars?: number;
};

/** A device preference; empty fields defer to the next level (project → user → system). */
export type AudioPref = {
  type?: string;
  /** device name, or "none" for no input */
  input?: string;
  output?: string;
  sampleRate?: number;
  bufferSize?: number;
};

export type DeviceType = {
  type: string;
  inputs: string[];
  outputs: string[];
  defaultInput: string;
  defaultOutput: string;
};

export type DeviceInfo = {
  type: string;
  input: string;
  /** more input devices open alongside input, for tracks that record from them */
  extraInputs: string[] | null;
  output: string;
  sampleRate: number;
  bufferSize: number;
  inputChannels: number;
  outputChannels: number;
  sampleRates: number[] | null;
  bufferSizes: number[] | null;
};

export type AudioState = {
  current: DeviceInfo;
  available: DeviceType[];
  user: AudioPref;
  project: AudioPref | null;
  warnings: string[] | null;
};

export type Info = {
  path: string;
  untitled: boolean;
  dirty: boolean;
  looping: boolean;
  canUndo: boolean;
  canRedo: boolean;
  undoLabel?: string;
  redoLabel?: string;
  /** armed track ids, in track order (session state, not saved) */
  armed: number[];
  /** a record pass is running, or its takes are not clips yet */
  recording: boolean;
  /** why the last record pass went wrong; cleared by the next one */
  recordError?: string;
  /** what was recovered after the daw stopped unexpectedly */
  notice?: string;
  /** changes when the effect catalogue does (plugins scanned): refetch /api/effects */
  effectsVersion?: number;
  /** a plugin scan in progress, e.g. "Scanning plugins 3/24" */
  pluginScan?: string;
  /** how much each effect delays its track (ms), by effect id; only those that do */
  effectLatencyMs?: Record<string, number>;
  /** low-latency monitoring is at work: a track plays its live input */
  lowLatency?: boolean;
  /** effects low-latency monitoring has switched off meanwhile */
  skippedEffects?: number[];
};

export type Snapshot = { type: "project"; version: number; info: Info; project: Project };

export type Patch = {
  type: "patch";
  prev: number;
  version: number;
  info?: Info;
  set?: Omit<Project, "schemaVersion" | "tracks">;
  tracks?: Track[];
  removed?: number[];
  order?: number[];
};

/** Every connected audio input device; open: in use now (the server opens the devices tracks name). */
export type AudioInput = { device: string; channels: string[] | null; open: boolean };
export type Inputs = { audio: AudioInput[] | null; midi: string[] | null };

export type InputStatus = {
  trackId: number;
  state: "ready" | "pending" | "unavailable";
  armed: boolean;
  monitoring: boolean;
  /** the device's own input gain for this track's channels, 0..1; absent when it has none */
  gain?: number;
};

export type Status = {
  type: "status";
  device: string;
  audio?: AudioState;
  /** what tracks can record from */
  inputs?: Inputs;
  /** one entry per track that has an input */
  inputStatus: InputStatus[];
};

export type Result = {
  type: "result";
  reqId?: string;
  ok: boolean;
  error?: string;
  trackId?: number;
  clipId?: number;
  /** detectTempo's answer, on the timeline */
  tempo?: TempoResult;
};

export type TempoResult = {
  clipId: number;
  bpm: number;
  /** other readings worth offering (not double or half) */
  alternatives?: number[];
  /** a bar starts here (timeline seconds) */
  downbeat: number;
  confidence: number;
};

let gestureSeq = 0;
/** A fresh gesture id: call on pointer-down, send it with every edit of the drag. */
export const newGesture = () => `g${Date.now().toString(36)}-${gestureSeq++}`;

/** Applies a patch, returning a new project (the old one is not modified), so
 *  React sees changed identities. Pure entity replacement: no domain logic. */
export function applyPatch(p: Project, m: Patch): Project {
  let tracks = p.tracks;
  if (m.removed?.length) {
    const gone = new Set(m.removed);
    tracks = tracks.filter((t) => !gone.has(t.id));
  }
  if (m.tracks?.length) {
    tracks = tracks.slice();
    for (const t of m.tracks) {
      const i = tracks.findIndex((x) => x.id === t.id);
      if (i >= 0) tracks[i] = t;
      else tracks.push(t);
    }
  }
  if (m.order) {
    const byId = new Map(tracks.map((t) => [t.id, t]));
    tracks = m.order.map((id) => byId.get(id)!).filter(Boolean);
  }
  return { ...p, ...(m.set ?? {}), tracks };
}

/** Groups a continuous interaction (fader/clip drag) into one undo step. */
type Gesture = { gesture?: string };

export type Command =
  // history
  | { type: "undo" }
  | { type: "redo" }
  // project
  | { type: "newProject"; name?: string }
  | { type: "openProject"; path: string }
  | { type: "saveProject" }
  | { type: "saveProjectAs"; path: string }
  | { type: "renameProject"; name: string }
  | { type: "importAudio"; path: string; trackId?: number; start?: number }
  // tracks
  | { type: "addTrack"; name?: string; color?: string; index?: number }
  | { type: "removeTrack"; trackId: number }
  | { type: "moveTrack"; trackId: number; index: number }
  | { type: "setTrackInput"; trackId: number; input?: Input }
  | { type: "armTrack"; trackId: number; on: boolean }
  | ({ type: "setTrackEffects"; trackId: number; effects: Effect[] } & Gesture)
  /** opens a plugin effect's own window on the daw's Mac */
  | { type: "openEffectWindow"; effectId: number }
  /** take lanes and comping: this take is heard from..to (default all of it) where clips overlap (undoable) */
  | ({ type: "chooseTake"; clipId: number; from?: number; to?: number } & Gesture)
  /** comp sections (iss-4h3ks5r): clipId is the take or one of its sections */
  | { type: "deleteSection"; clipId: number; from: number; to: number }
  | { type: "moveSection"; clipId: number; from: number; to: number; newFrom: number; newTo: number }
  | { type: "splitSection"; clipId: number; at: number }
  /** erase from..to of a take (iss-qwftyyv); clipId is the take (a piece of it) or one of its sections */
  | ({ type: "eraseTake"; clipId: number; from: number; to: number } & Gesture)
  /** track edits (iss-jtqjhdp): cut through every take and section on the track; a region is a stretch with no gap or cut */
  | { type: "splitTrack"; trackId: number; at: number }
  /** loops (iss-npb5s0v): the project loop (neither from nor to: the whole project) and track loops */
  | { type: "setLoop"; from?: number; to?: number }
  | { type: "addTrackLoop"; trackId: number; from: number; to: number; until?: number }
  | ({ type: "setTrackLoop"; trackId: number; loopId: number; from?: number; to?: number; until?: number } & Gesture)
  | { type: "removeTrackLoop"; trackId: number; loopId: number }
  | { type: "deleteRange"; trackId: number; from: number; to: number }
  | { type: "moveRegion"; trackId: number; from: number; to: number; by: number }
  | { type: "trimRegion"; trackId: number; from: number; to: number; newFrom: number; newTo: number }
  | { type: "pasteRange"; trackId: number; from: number; to: number; at: number; toTrackId?: number }
  /** the device's own input gain for the track's channels (not undoable, not saved) */
  | { type: "setInputGain"; trackId: number; inputGain: number }
  | ({
      type: "setTrack";
      trackId: number;
      name?: string;
      color?: string;
      gainDb?: number;
      pan?: number;
      mute?: boolean;
      solo?: boolean;
    } & Gesture)
  // clips
  | { type: "addClip"; trackId: number; source: string; start?: number; offset?: number; length?: number; gainDb?: number; name?: string }
  | ({ type: "setClip"; clipId: number; trackId?: number; start?: number; offset?: number; length?: number; gainDb?: number; name?: string } & Gesture)
  | ({ type: "removeClip"; clipId: number } & Gesture)
  // global
  | { type: "setTempo"; bpm?: number; num?: number; den?: number }
  | ({ type: "setMaster"; gainDb: number } & Gesture)
  /** find a clip's tempo (not an edit); bpm: look only near it */
  | { type: "detectTempo"; clipId: number; bpm?: number }
  /** set the tempo; with a downbeat, move every clip so it lands on a bar line */
  | { type: "setTempoFromAudio"; bpm: number; downbeat?: number }
  /** the click and count-in (an edit: undoable, saved) */
  | ({ type: "setMetronome"; metronome: Metronome } & Gesture)
  | { type: "setMonitoring"; monitoring: Monitoring }
  | { type: "setProjectAudio"; audio?: AudioPref }
  | { type: "loop"; on: boolean }
  // transport & housekeeping (not part of the model)
  | { type: "play" }
  | { type: "record" }
  | { type: "stop" }
  | { type: "seek"; sec: number }
  | { type: "sync" }
  | { type: "setUserAudio"; audio: AudioPref }
  | { type: "scanDevices" }
  | { type: "latency"; samples: number[] };

export type TrackMeter = {
  trackId: number;
  /** post-fader peak dB per channel since the previous frame; -100 is silence */
  peakDb: Float32Array;
};

export type MeterFrame = {
  playing: boolean;
  hasEdit: boolean;
  seq: number;
  positionSec: number;
  serverTimeMs: number;
  xruns: number;
  cpu: number;
  /** master, post-fader */
  peakDb: Float32Array;
  /** in no particular order; match by trackId */
  tracks: TrackMeter[];
  /** each audio-input track's input level, straight from the device (also with no edit) */
  inputs: TrackMeter[];
};

const METER_VERSION = 3;
const METER_HEADER = 32;
const TRACK_RECORD = 20;

export function decodeMeterFrame(buf: ArrayBuffer): MeterFrame | null {
  const v = new DataView(buf);
  if (buf.byteLength < METER_HEADER || v.getUint8(0) !== METER_VERSION) return null;
  const flags = v.getUint8(1);
  const n = v.getUint8(2);
  const peakDb = new Float32Array(n);
  for (let i = 0; i < n; i++) peakDb[i] = v.getFloat32(METER_HEADER + 4 * i, true);
  // u16 count, u16 reserved, then 20-byte records; returns them and where the section ends
  const section = (at: number): [TrackMeter[], number] | null => {
    if (buf.byteLength < at + 4) return null;
    const count = v.getUint16(at, true);
    if (buf.byteLength < at + 4 + TRACK_RECORD * count) return null;
    const out: TrackMeter[] = [];
    for (let i = 0; i < count; i++) {
      const r = at + 4 + TRACK_RECORD * i;
      const nch = Math.min(2, v.getUint8(r + 8));
      const pk = new Float32Array(nch);
      for (let ch = 0; ch < nch; ch++) pk[ch] = v.getFloat32(r + 12 + 4 * ch, true);
      out.push({ trackId: v.getFloat64(r, true), peakDb: pk });
    }
    return [out, at + 4 + TRACK_RECORD * count];
  };
  const t = section(METER_HEADER + 4 * n);
  const ins = t && section(t[1]);
  if (!t || !ins) return null;
  const [tracks] = t;
  const [inputs] = ins;
  return {
    playing: (flags & 1) !== 0,
    hasEdit: (flags & 2) !== 0,
    seq: v.getUint32(4, true),
    positionSec: v.getFloat64(8, true),
    serverTimeMs: v.getFloat64(16, true),
    xruns: v.getUint32(24, true),
    cpu: v.getFloat32(28, true),
    peakDb,
    tracks,
    inputs,
  };
}

export type Peaks = {
  samplesPerBin: number;
  numBins: number;
  numChannels: number;
  sampleRate: number;
  /** the file frame bin 0 starts at (0 for whole-file levels) */
  startFrame: number;
  /** [(bin * numChannels + ch) * 2 + {0: min, 1: max}] */
  data: Float32Array;
};

/** Waveform mipmap of a project source, at the closest level not coarser than samplesPerBin. */
export async function fetchPeaks(source: string, samplesPerBin: number): Promise<Peaks> {
  const q = new URLSearchParams({ source, spp: String(Math.max(1, Math.floor(samplesPerBin))) });
  return cached(`${q}`, async () => readPeaks(await fetch(`/api/peaks?${q}`), 0));
}

// Sources never change once recorded, so their peaks are kept (a track loop
// draws the same stretch many times, iss-npb5s0v). The oldest go first.
const peakCache = new Map<string, Promise<Peaks>>();
function cached(key: string, load: () => Promise<Peaks>): Promise<Peaks> {
  let p = peakCache.get(key);
  if (!p) {
    p = load();
    p.catch(() => peakCache.delete(key));
    peakCache.set(key, p);
    if (peakCache.size > 200) peakCache.delete(peakCache.keys().next().value!);
  }
  return p;
}

/** A stretch of a file in more detail than the whole-file levels (finer than
 *  256 frames a bin), for a zoomed-in timeline (iss-qy8c43m). */
export async function fetchPeaksRange(source: string, startFrame: number, samplesPerBin: number, bins: number): Promise<Peaks> {
  const q = new URLSearchParams({ source, start: String(startFrame), spp: String(samplesPerBin), bins: String(bins) });
  return cached(`${q}`, async () => readPeaks(await fetch(`/api/peaks?${q}`), startFrame));
}

async function readPeaks(res: Response, startFrame: number): Promise<Peaks> {
  if (!res.ok) throw new Error(`peaks: ${res.status} ${await res.text()}`);
  const buf = await res.arrayBuffer();
  const v = new DataView(buf);
  const numBins = v.getUint32(4, true);
  const numChannels = v.getUint16(8, true);
  return {
    samplesPerBin: v.getUint32(0, true),
    numBins,
    numChannels,
    sampleRate: v.getFloat32(12, true),
    startFrame,
    data: new Float32Array(buf, 16, numBins * numChannels * 2),
  };
}
