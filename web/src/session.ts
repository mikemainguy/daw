// Connection to the Go host. The host owns all state (pri-8y5txcq): this class
// only mirrors the last snapshot and the latest meter frame, and sends commands.
import { decodeMeterFrame, type Command, type MeterFrame, type SessionState } from "./protocol";

type Listener = () => void;

export class Session {
  state: SessionState | null = null;
  connected = false;
  /** Latest meter frame, read by rAF painters; deliberately not React state. */
  frame: MeterFrame | null = null;

  private ws: WebSocket | null = null;
  private listeners = new Set<Listener>();
  private latencySamples: number[] = [];
  private lastPaintedSeq = -1;

  constructor(private url: string) {
    this.connect();
    setInterval(() => this.flushLatency(), 2000);
  }

  subscribe = (l: Listener) => {
    this.listeners.add(l);
    return () => this.listeners.delete(l);
  };

  getSnapshot = () => this.version;
  private version = 0;
  private emit() {
    this.version++;
    this.listeners.forEach((l) => l());
  }

  send(cmd: Command) {
    if (this.ws?.readyState === WebSocket.OPEN) this.ws.send(JSON.stringify(cmd));
  }

  /** Called by the painter once per rAF after drawing `frame`: records engine→screen latency. */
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
      this.emit();
      setTimeout(() => this.connect(), 1000);
    };
    ws.onmessage = (ev) => {
      if (ev.data instanceof ArrayBuffer) {
        const f = decodeMeterFrame(ev.data);
        if (f) this.frame = f;
        return;
      }
      const msg = JSON.parse(ev.data as string);
      if (msg.type === "state") {
        this.state = msg.state as SessionState;
        this.emit();
      }
    };
    this.ws = ws;
  }
}

const proto = location.protocol === "https:" ? "wss:" : "ws:";
export const session = new Session(`${proto}//${location.host}/ws`);
