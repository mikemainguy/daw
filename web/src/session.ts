// Connection to the Go host. The host owns all state (pri-8y5txcq): this class
// mirrors the project from a snapshot plus patches, keeps the latest meter frame,
// and sends commands. It never computes model state itself.
import {
  applyPatch,
  decodeMeterFrame,
  type Command,
  type Info,
  type MeterFrame,
  type Patch,
  type Project,
  type Result,
  type Snapshot,
  type Status,
} from "./protocol";

type Listener = () => void;

export class Session {
  project: Project | null = null;
  info: Info | null = null;
  status: Status | null = null;
  /** Last command error, for display; cleared by the next success. */
  error: string | null = null;
  connected = false;
  /** Latest meter frame, read by rAF painters; deliberately not React state. */
  frame: MeterFrame | null = null;

  private modelVersion = -1;
  private ws: WebSocket | null = null;
  private listeners = new Set<Listener>();
  private latencySamples: number[] = [];
  private lastPaintedSeq = -1;
  private nextReq = 1;
  private pending = new Map<string, (r: Result) => void>();

  constructor(private url: string) {
    this.connect();
    setInterval(() => this.flushLatency(), 2000);
  }

  subscribe = (l: Listener) => {
    this.listeners.add(l);
    return () => this.listeners.delete(l);
  };

  getSnapshot = () => this.renderVersion;
  private renderVersion = 0;
  private emit() {
    this.renderVersion++;
    this.listeners.forEach((l) => l());
  }

  /** Fire-and-forget; failures still surface as `error`. */
  send(cmd: Command) {
    if (this.ws?.readyState === WebSocket.OPEN) this.ws.send(JSON.stringify(cmd));
  }

  /** Sends a command and resolves with its result (ok or not). */
  request(cmd: Command): Promise<Result> {
    const reqId = `q${this.nextReq++}`;
    return new Promise((resolve) => {
      if (this.ws?.readyState !== WebSocket.OPEN) {
        resolve({ type: "result", ok: false, error: "not connected" });
        return;
      }
      this.pending.set(reqId, resolve);
      this.ws.send(JSON.stringify({ ...cmd, reqId }));
    });
  }

  /** Called by a painter once per rAF after drawing `frame`: records engine→screen latency. */
  notePainted(frame: MeterFrame) {
    if (frame.seq === this.lastPaintedSeq) return;
    this.lastPaintedSeq = frame.seq;
    // Hidden tabs get throttled rAF; those delays are the browser's, not the pipeline's.
    if (document.visibilityState !== "visible") return;
    const now = performance.timeOrigin + performance.now();
    this.latencySamples.push(now - frame.serverTimeMs);
  }

  private flushLatency() {
    if (this.latencySamples.length === 0) return;
    this.send({ type: "latency", samples: this.latencySamples });
    this.latencySamples = [];
  }

  private onJSON(msg: Snapshot | Patch | Status | Result) {
    switch (msg.type) {
      case "status":
        this.status = msg;
        break;
      case "project":
        this.project = msg.project;
        this.info = msg.info;
        this.modelVersion = msg.version;
        break;
      case "patch":
        if (!this.project || msg.prev !== this.modelVersion) {
          this.send({ type: "sync" }); // missed something: the snapshot follows
          return;
        }
        this.project = applyPatch(this.project, msg);
        if (msg.info) this.info = msg.info;
        this.modelVersion = msg.version;
        break;
      case "result": {
        this.error = msg.ok ? null : (msg.error ?? "failed");
        const resolve = msg.reqId ? this.pending.get(msg.reqId) : undefined;
        if (resolve) {
          this.pending.delete(msg.reqId!);
          resolve(msg);
        }
        break;
      }
    }
    this.emit();
  }

  private connect() {
    const ws = new WebSocket(this.url);
    ws.binaryType = "arraybuffer";
    ws.onopen = () => {
      this.connected = true;
      this.emit();
    };
    ws.onclose = () => {
      this.connected = false;
      this.ws = null;
      for (const resolve of this.pending.values()) resolve({ type: "result", ok: false, error: "disconnected" });
      this.pending.clear();
      this.emit();
      setTimeout(() => this.connect(), 1000);
    };
    ws.onmessage = (ev) => {
      if (ev.data instanceof ArrayBuffer) {
        const f = decodeMeterFrame(ev.data);
        if (f) this.frame = f;
        return;
      }
      this.onJSON(JSON.parse(ev.data as string));
    };
    this.ws = ws;
  }
}

const proto = location.protocol === "https:" ? "wss:" : "ws:";
export const session = new Session(`${proto}//${location.host}/ws`);
