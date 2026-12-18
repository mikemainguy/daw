// Wire formats. Keep in sync with host/meters/poller.go and host/peaks/peaks.go.

export type ClipInfo = {
  clipId: number;
  lengthSec: number;
  sampleRate: number;
  numChannels: number;
  numFrames: number;
};

export type SessionState = {
  device: string;
  clip?: ClipInfo;
  path?: string;
  gainDb: number;
  looping: boolean;
  error?: string;
};

export type Command =
  | { type: "load"; path: string }
  | { type: "play" }
  | { type: "stop" }
  | { type: "seek"; sec: number }
  | { type: "gain"; db: number }
  | { type: "loop"; on: boolean }
  | { type: "latency"; samples: number[] };

export type MeterFrame = {
  playing: boolean;
  hasEdit: boolean;
  seq: number;
  positionSec: number;
  serverTimeMs: number;
  xruns: number;
  cpu: number;
  peakDb: Float32Array;
};

const METER_VERSION = 1;
const METER_HEADER = 32;

export function decodeMeterFrame(buf: ArrayBuffer): MeterFrame | null {
  const v = new DataView(buf);
  if (buf.byteLength < METER_HEADER || v.getUint8(0) !== METER_VERSION) return null;
  const flags = v.getUint8(1);
  const n = v.getUint8(2);
  const peakDb = new Float32Array(n);
  for (let i = 0; i < n; i++) peakDb[i] = v.getFloat32(METER_HEADER + 4 * i, true);
  return {
    playing: (flags & 1) !== 0,
    hasEdit: (flags & 2) !== 0,
    seq: v.getUint32(4, true),
    positionSec: v.getFloat64(8, true),
    serverTimeMs: v.getFloat64(16, true),
    xruns: v.getUint32(24, true),
    cpu: v.getFloat32(28, true),
    peakDb,
  };
}

export type Peaks = {
  samplesPerBin: number;
  numBins: number;
  numChannels: number;
  sampleRate: number;
  /** [(bin * numChannels + ch) * 2 + {0: min, 1: max}] */
  data: Float32Array;
};

export async function fetchPeaks(clipId: number, samplesPerBin: number): Promise<Peaks> {
  const res = await fetch(`/audio/${clipId}/peaks?spp=${Math.max(1, Math.floor(samplesPerBin))}`);
  if (!res.ok) throw new Error(`peaks: ${res.status}`);
  const buf = await res.arrayBuffer();
  const v = new DataView(buf);
  const numBins = v.getUint32(4, true);
  const numChannels = v.getUint16(8, true);
  return {
    samplesPerBin: v.getUint32(0, true),
    numBins,
    numChannels,
    sampleRate: v.getFloat32(12, true),
    data: new Float32Array(buf, 16, numBins * numChannels * 2),
  };
}
