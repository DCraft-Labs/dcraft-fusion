/**
 * Canvas 2D simulation of a change-data-capture stream, drawn behind the auth
 * screens. Three sources emit transactions of raw change events; each event
 * rides its source lane into the core, where events are serialised one at a
 * time (commit order) and resolved into a typed op. Typed ops fan out to an
 * Iceberg-style grid of records: inserts fill a cell, updates rewrite one in
 * place, deletes punch a hole. New writes stay outlined until the periodic
 * snapshot sweep commits them.
 *
 * All text lives in the DOM; this file only reports geometry via onLayout.
 */

type Op = 0 | 1 | 2;
type RGB = readonly [number, number, number];

const INSERT: Op = 0;
const UPDATE: Op = 1;
const DELETE: Op = 2;
const TONE_COMMIT = 3;

const EMPTY = 0;
const RESERVED = 1;
const WRITTEN = 2;
const COMMITTED = 3;
const REMOVING = 4;

interface Row {
  idx: number;
  state: Uint8Array;
  flash: Float32Array;
  tone: Uint8Array;
  pend: Uint8Array;
}

interface Particle {
  src: number;
  op: Op;
  phase: 0 | 1 | 2;
  t: number;
  dur: number;
  curve: Float32Array;
  x: number;
  y: number;
  qt: number;
  row: Row | null;
  col: number;
}

interface Pulse {
  x: number;
  y: number;
  t: number;
  life: number;
  tone: number;
  r0: number;
  r1: number;
  square: boolean;
}

interface Palette {
  dark: boolean;
  lane: [RGB, RGB, RGB];
  tone: [RGB, RGB, RGB, RGB];
  accent: RGB;
  ink: RGB;
}

export interface StreamLayout {
  width: number;
  height: number;
  compact: boolean;
  sources: { x: number; y: number; r: number }[];
  core: { x: number; y: number; hw: number; hh: number };
  grid: { x: number; y: number; w: number; h: number };
}

interface Geometry extends StreamLayout {
  cell: number;
  gap: number;
  pitch: number;
  cols: number;
  rows: number;
  spread: number;
}

export interface ChangeStreamOptions {
  host: HTMLElement;
  canvas: HTMLCanvasElement;
  inner?: HTMLElement | null;
  lattice?: HTMLElement | null;
  pointerTarget?: HTMLElement | null;
  avoidTop?: HTMLElement | null;
  avoidBottom?: HTMLElement | null;
  onLayout?: (layout: StreamLayout) => void;
}

const OP_WEIGHTS: readonly (readonly [number, number])[] = [
  [0.4, 0.82],
  [0.36, 0.8],
  [0.42, 0.84],
];

const clamp = (v: number, lo: number, hi: number) => (v < lo ? lo : v > hi ? hi : v);
const easeOutCubic = (t: number) => 1 - (1 - t) ** 3;
const easeOutExpo = (t: number) => (t >= 1 ? 1 : 1 - 2 ** (-10 * t));

function mulberry32(seed: number) {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = a;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

function mix(a: RGB, b: RGB, t: number): RGB {
  return [
    Math.round(a[0] + (b[0] - a[0]) * t),
    Math.round(a[1] + (b[1] - a[1]) * t),
    Math.round(a[2] + (b[2] - a[2]) * t),
  ];
}

function rgba(c: RGB, a: number) {
  return `rgba(${c[0]},${c[1]},${c[2]},${a < 0 ? 0 : a > 1 ? 1 : a.toFixed(3)})`;
}

function bezier(c: ArrayLike<number>, t: number, out: { x: number; y: number }) {
  const u = 1 - t;
  const a = u * u * u;
  const b = 3 * u * u * t;
  const d = 3 * u * t * t;
  const e = t * t * t;
  out.x = a * c[0] + b * c[2] + d * c[4] + e * c[6];
  out.y = a * c[1] + b * c[3] + d * c[5] + e * c[7];
}

function curveLength(c: ArrayLike<number>) {
  const p = { x: c[0], y: c[1] };
  const q = { x: 0, y: 0 };
  let len = 0;
  for (let i = 1; i <= 14; i++) {
    bezier(c, i / 14, q);
    len += Math.hypot(q.x - p.x, q.y - p.y);
    p.x = q.x;
    p.y = q.y;
  }
  return len;
}

function capsule(c: CanvasRenderingContext2D, x: number, y: number, w: number, h: number, r: number) {
  c.beginPath();
  c.moveTo(x + r, y);
  c.lineTo(x + w - r, y);
  c.arcTo(x + w, y, x + w, y + r, r);
  c.lineTo(x + w, y + h - r);
  c.arcTo(x + w, y + h, x + w - r, y + h, r);
  c.lineTo(x + r, y + h);
  c.arcTo(x, y + h, x, y + h - r, r);
  c.lineTo(x, y + r);
  c.arcTo(x, y, x + r, y, r);
  c.closePath();
}

export class ChangeStreamEngine {
  private o: ChangeStreamOptions;
  private ctx: CanvasRenderingContext2D;
  private staticLayer: HTMLCanvasElement;
  private staticReady = false;
  private sprites = new Map<string, HTMLCanvasElement>();
  private probe: CanvasRenderingContext2D | null = null;

  private w = 0;
  private h = 0;
  private dpr = 1;
  private g: Geometry | null = null;
  private pal: Palette | null = null;

  private rand = mulberry32(20270101);
  private rows: Row[] = [];
  private ghosts: Row[] = [];
  private particles: Particle[] = [];
  private queue: Particle[] = [];
  private pulses: Pulse[] = [];
  private pendingSpawns: { src: number; delay: number }[] = [];
  private srcPulse = [0, 0, 0];
  private corePulse = 0;

  private time = 0;
  private introT = 0;
  private txClock = 0.2;
  private popClock = 0;
  private commitClock = 1.6;
  private sweepT = -1;
  private shiftFrom = 0;
  private shiftP = 1;
  private rate = 10;
  private maxParticles = 80;
  private speed = 200;

  private raf = 0;
  private last = 0;
  private running = false;
  private visible = true;
  private inView = true;
  private reduced = false;
  private destroyed = false;
  private relayoutQueued = 0;

  private pointer = { tx: 0, ty: 0, x: 0, y: 0, applied: "" };
  private finePointer = false;

  private ro: ResizeObserver;
  private io: IntersectionObserver | null = null;
  private mo: MutationObserver;
  private mqReduce: MediaQueryList;

  private tmp = { x: 0, y: 0 };
  private tmp2 = { x: 0, y: 0 };
  private outCurve = new Float32Array(8);

  constructor(options: ChangeStreamOptions) {
    this.o = options;
    const ctx = options.canvas.getContext("2d");
    if (!ctx) throw new Error("Canvas 2D unavailable");
    this.ctx = ctx;
    this.staticLayer = document.createElement("canvas");

    this.mqReduce = window.matchMedia("(prefers-reduced-motion: reduce)");
    this.reduced = this.mqReduce.matches;
    this.mqReduce.addEventListener("change", this.onReduceChange);
    this.finePointer = window.matchMedia("(hover: hover) and (pointer: fine)").matches;

    this.ro = new ResizeObserver(this.queueRelayout);
    this.ro.observe(options.host);
    if (options.avoidTop) this.ro.observe(options.avoidTop);
    if (options.avoidBottom) this.ro.observe(options.avoidBottom);
    window.addEventListener("resize", this.queueRelayout, { passive: true });

    if ("IntersectionObserver" in window) {
      this.io = new IntersectionObserver((entries) => {
        this.inView = entries.some((e) => e.isIntersecting);
        this.updateRunning();
      });
      this.io.observe(options.host);
    }

    this.mo = new MutationObserver(this.onThemeChange);
    this.mo.observe(document.documentElement, { attributes: true, attributeFilter: ["class"] });

    document.addEventListener("visibilitychange", this.onVisibility);
    this.visible = !document.hidden;

    if (this.finePointer && options.pointerTarget) {
      options.pointerTarget.addEventListener("pointermove", this.onPointerMove, { passive: true });
      options.pointerTarget.addEventListener("pointerleave", this.onPointerLeave, { passive: true });
    }

    this.readPalette();
    this.relayout(true);
  }

  destroy() {
    this.destroyed = true;
    cancelAnimationFrame(this.raf);
    cancelAnimationFrame(this.relayoutQueued);
    this.ro.disconnect();
    this.io?.disconnect();
    this.mo.disconnect();
    this.mqReduce.removeEventListener("change", this.onReduceChange);
    window.removeEventListener("resize", this.queueRelayout);
    document.removeEventListener("visibilitychange", this.onVisibility);
    this.o.pointerTarget?.removeEventListener("pointermove", this.onPointerMove);
    this.o.pointerTarget?.removeEventListener("pointerleave", this.onPointerLeave);
  }

  // ---------------------------------------------------------------- lifecycle

  private onReduceChange = () => {
    this.reduced = this.mqReduce.matches;
    if (this.reduced) this.renderStill();
    this.resetParallax();
    this.updateRunning();
  };

  private onVisibility = () => {
    this.visible = !document.hidden;
    this.updateRunning();
  };

  private onThemeChange = () => {
    this.readPalette();
    this.staticReady = false;
    if (!this.running) this.draw();
  };

  private onPointerMove = (e: PointerEvent) => {
    this.pointer.tx = e.clientX / window.innerWidth - 0.5;
    this.pointer.ty = e.clientY / window.innerHeight - 0.5;
  };

  private onPointerLeave = () => {
    this.pointer.tx = 0;
    this.pointer.ty = 0;
  };

  private queueRelayout = () => {
    if (this.relayoutQueued) return;
    this.relayoutQueued = requestAnimationFrame(() => {
      this.relayoutQueued = 0;
      this.relayout(false);
    });
  };

  private updateRunning() {
    const should = !this.destroyed && this.visible && this.inView && this.w > 0 && this.h > 0;
    if (should && !this.running) {
      this.running = true;
      this.last = performance.now();
      this.raf = requestAnimationFrame(this.frame);
    } else if (!should && this.running) {
      this.running = false;
      cancelAnimationFrame(this.raf);
    }
  }

  private frame = (now: number) => {
    if (!this.running) return;
    const dt = Math.min(0.05, Math.max(0, (now - this.last) / 1000));
    this.last = now;
    this.step(dt);
    this.draw();
    this.applyParallax(dt);
    this.raf = requestAnimationFrame(this.frame);
  };

  private applyParallax(dt: number) {
    if (!this.finePointer) return;
    const p = this.pointer;
    const k = Math.min(1, dt * 3.5);
    p.x += (p.tx - p.x) * k;
    p.y += (p.ty - p.y) * k;
    const key = `${(p.x * 100) | 0},${(p.y * 100) | 0}`;
    if (key === p.applied) return;
    p.applied = key;
    if (this.o.inner) this.o.inner.style.transform = `translate3d(${(-p.x * 10).toFixed(2)}px,${(-p.y * 8).toFixed(2)}px,0)`;
    if (this.o.lattice) this.o.lattice.style.transform = `translate3d(${(p.x * 18).toFixed(2)}px,${(p.y * 14).toFixed(2)}px,0)`;
  }

  private resetParallax() {
    this.pointer.x = this.pointer.y = this.pointer.tx = this.pointer.ty = 0;
    this.pointer.applied = "";
    if (this.o.inner) this.o.inner.style.transform = "";
    if (this.o.lattice) this.o.lattice.style.transform = "";
  }

  // ------------------------------------------------------------------ palette

  private resolveColor(value: string, fallback: RGB): RGB {
    if (!value) return fallback;
    if (!this.probe) {
      const c = document.createElement("canvas");
      c.width = c.height = 1;
      this.probe = c.getContext("2d", { willReadFrequently: true });
    }
    const p = this.probe;
    if (!p) return fallback;
    p.clearRect(0, 0, 1, 1);
    p.fillStyle = `rgb(${fallback[0]},${fallback[1]},${fallback[2]})`;
    p.fillStyle = value;
    p.fillRect(0, 0, 1, 1);
    const d = p.getImageData(0, 0, 1, 1).data;
    return [d[0], d[1], d[2]];
  }

  private readPalette() {
    const cs = getComputedStyle(this.o.host);
    const v = (name: string) => cs.getPropertyValue(name).trim();
    const bg = this.resolveColor(v("--auth-bg"), [11, 13, 18]);
    const lum = (0.2126 * bg[0] + 0.7152 * bg[1] + 0.0722 * bg[2]) / 255;
    const dark = lum < 0.5;
    const accent = this.resolveColor(v("--auth-accent"), [124, 92, 255]);
    this.pal = {
      dark,
      accent,
      ink: this.resolveColor(v("--auth-ink"), dark ? [231, 234, 240] : [17, 19, 24]),
      lane: [
        this.resolveColor(v("--auth-flow-1"), [72, 200, 230]),
        this.resolveColor(v("--auth-flow-2"), accent),
        this.resolveColor(v("--auth-flow-3"), [225, 80, 190]),
      ],
      tone: [
        this.resolveColor(v("--auth-insert"), [45, 190, 126]),
        this.resolveColor(v("--auth-update"), [224, 168, 24]),
        this.resolveColor(v("--auth-delete"), [241, 125, 219]),
        accent,
      ],
    };
    this.sprites.clear();
  }

  private sprite(c: RGB) {
    const key = c.join(",");
    let s = this.sprites.get(key);
    if (!s) {
      s = document.createElement("canvas");
      s.width = s.height = 64;
      const x = s.getContext("2d");
      if (x) {
        const gr = x.createRadialGradient(32, 32, 0, 32, 32, 32);
        gr.addColorStop(0, rgba(c, 0.9));
        gr.addColorStop(0.25, rgba(c, 0.35));
        gr.addColorStop(1, rgba(c, 0));
        x.fillStyle = gr;
        x.fillRect(0, 0, 64, 64);
      }
      this.sprites.set(key, s);
    }
    return s;
  }

  // ------------------------------------------------------------------- layout

  private relayout(first: boolean) {
    const host = this.o.host;
    const w = host.clientWidth;
    const h = host.clientHeight;
    const hostRect = host.getBoundingClientRect();
    let insetTop = 0;
    let insetBottom = 0;
    const top = this.o.avoidTop;
    if (top) {
      const r = top.getBoundingClientRect();
      const overlapsX = r.left < hostRect.right && r.right > hostRect.left;
      if (overlapsX && r.top < hostRect.bottom && r.bottom > hostRect.top) insetTop = Math.max(0, r.bottom - hostRect.top);
    }
    const bottom = this.o.avoidBottom;
    if (bottom) {
      const r = bottom.getBoundingClientRect();
      if (r.height > 0 && r.top < hostRect.bottom) insetBottom = Math.max(0, hostRect.bottom - r.top);
    }

    const dpr = Math.min(2, window.devicePixelRatio || 1);
    const sameSize = w === this.w && h === this.h && dpr === this.dpr;
    const sameInsets = this.g && Math.abs(insetTop - this.insetTop) < 2 && Math.abs(insetBottom - this.insetBottom) < 2;
    if (!first && sameSize && sameInsets) return;

    this.w = w;
    this.h = h;
    this.dpr = dpr;
    this.insetTop = insetTop;
    this.insetBottom = insetBottom;
    if (w === 0 || h === 0) {
      this.updateRunning();
      return;
    }

    const canvas = this.o.canvas;
    canvas.width = Math.round(w * dpr);
    canvas.height = Math.round(h * dpr);
    this.staticLayer.width = canvas.width;
    this.staticLayer.height = canvas.height;
    this.staticReady = false;

    this.g = this.computeGeometry();
    const area = w * h;
    this.rate = clamp(area / 32000, 3.2, 18);
    this.maxParticles = Math.round(clamp(area / 6000, 18, 120));
    this.speed = clamp(Math.min(w, 1400) * 0.3, 110, 260);
    this.resetSim(first);
    if (!first && !this.reduced && this.introT >= 1.2) {
      for (let i = 0; i < 150; i++) this.step(1 / 50);
    }
    this.o.onLayout?.(this.g);

    if (this.reduced) this.renderStill();
    else this.draw();
    this.updateRunning();
  }

  private insetTop = 0;
  private insetBottom = 0;

  private computeGeometry(): Geometry {
    const w = this.w;
    const h = this.h;
    const x0 = Math.max(16, w * 0.06);
    const x1 = w - Math.max(16, w * 0.05);
    const y0 = Math.max(this.insetTop + 14, h * 0.06);
    const bandLike = this.insetBottom < h * 0.25;
    let y1 = h - this.insetBottom - (bandLike ? 16 : Math.max(28, h * 0.045));
    if (y1 - y0 < 96) y1 = Math.min(h - 6, y0 + 96);
    const compact = w < 540 || y1 - y0 < 230;
    const rw = x1 - x0;
    const rh = y1 - y0;
    const labelH = compact ? 22 : 38;

    const r = clamp(Math.min(rw * 0.03, rh * 0.06), 6.5, 13);
    const ya = y0 + r * 0.8;
    const yb = y1 - labelH - r * 0.8;
    const sources = [0, 1, 2].map((i) => ({ x: x0 + r, y: ya + ((yb - ya) * i) / 2, r }));

    const gridMaxW = rw * (compact ? 0.32 : 0.36);
    const cell = clamp(Math.round(Math.min(gridMaxW / 11, rh / 22)), 6, 14);
    const gap = cell >= 10 ? 3 : 2;
    const pitch = cell + gap;
    const cols = clamp(Math.floor((gridMaxW + gap) / pitch), 4, 14);
    const gridTop = y0 + (compact ? 14 : labelH - 6);
    const rows = clamp(Math.floor((y1 - gridTop + gap) / pitch), 4, 44);
    const gw = cols * pitch - gap;
    const gh = rows * pitch - gap;
    const gx = x1 - gw;
    const gy = y1 - gh;

    const coreY = (ya + yb) / 2;
    const hh = clamp((yb - ya) * 0.36, 20, 110);
    const hw = clamp(rw * 0.014, 5, 10);
    const coreX = x0 + r + (gx - x0 - r) * 0.55;

    return {
      width: w,
      height: h,
      compact,
      sources,
      core: { x: coreX, y: coreY, hw, hh },
      grid: { x: gx, y: gy, w: gw, h: gh },
      cell,
      gap,
      pitch,
      cols,
      rows,
      spread: hh * 0.22,
    };
  }

  // --------------------------------------------------------------- simulation

  private newRow(idx: number, cols: number): Row {
    return {
      idx,
      state: new Uint8Array(cols),
      flash: new Float32Array(cols),
      tone: new Uint8Array(cols),
      pend: new Uint8Array(cols),
    };
  }

  private resetSim(first: boolean) {
    const g = this.g;
    if (!g) return;
    this.rand = mulberry32(20270101);
    const rnd = this.rand;
    this.rows = [];
    this.ghosts = [];
    this.particles = [];
    this.queue = [];
    this.pulses = [];
    this.pendingSpawns = [];
    this.shiftFrom = 0;
    this.shiftP = 1;
    this.sweepT = -1;
    this.commitClock = 1.4;
    this.txClock = 0.1;
    this.corePulse = 0;
    this.srcPulse = [0, 0, 0];
    const filled = Math.floor(g.rows * 0.46);
    for (let r = 0; r < g.rows; r++) {
      const row = this.newRow(r, g.cols);
      if (r < filled) {
        for (let c = 0; c < g.cols; c++) row.state[c] = rnd() < 0.93 ? COMMITTED : EMPTY;
      } else if (r === filled) {
        const n = Math.floor(g.cols * 0.45);
        for (let c = 0; c < n; c++) row.state[c] = WRITTEN;
      }
      this.rows.push(row);
    }
    if (first) {
      this.introT = 0;
      this.time = 0;
    }
    this.staticReady = false;
  }

  private pickOp(src: number): Op {
    const x = this.rand();
    const [a, b] = OP_WEIGHTS[src];
    return x < a ? INSERT : x < b ? UPDATE : DELETE;
  }

  private spawnTransaction() {
    const rnd = this.rand;
    const src = Math.floor(rnd() * 3);
    const n = 1 + Math.floor(rnd() ** 1.8 * 4);
    for (let i = 0; i < n; i++) this.pendingSpawns.push({ src, delay: i * 0.065 });
    this.srcPulse[src] = 1;
  }

  private spawn(src: number) {
    const g = this.g;
    if (!g || this.particles.length >= this.maxParticles) return;
    const rnd = this.rand;
    const s = g.sources[src];
    const off = (src - 1) * g.core.hh * 0.5 + (rnd() * 2 - 1) * g.spread;
    const x0 = s.x + s.r + 2;
    const y0 = s.y;
    const x3 = g.core.x - g.core.hw;
    const y3 = g.core.y + off;
    const curve = new Float32Array([x0, y0, x0 + (x3 - x0) * 0.55, y0, x3 - (x3 - x0) * 0.4, y3, x3, y3]);
    const dur = (curveLength(curve) / this.speed) * (0.9 + rnd() * 0.25);
    this.particles.push({
      src,
      op: this.pickOp(src),
      phase: 0,
      t: 0,
      dur,
      curve,
      x: x3,
      y: y3,
      qt: 0,
      row: null,
      col: 0,
    });
  }

  private findInsertCell(): [Row, number] | null {
    for (const row of this.rows) {
      for (let c = 0; c < row.state.length; c++) if (row.state[c] === EMPTY) return [row, c];
    }
    return null;
  }

  private findExistingCell(): [Row, number] | null {
    let top = 0;
    for (const row of this.rows) {
      for (let c = 0; c < row.state.length; c++) {
        if (row.state[c] === WRITTEN || row.state[c] === COMMITTED) {
          top = row.idx;
          break;
        }
      }
    }
    for (let i = 0; i < 14; i++) {
      const row = this.rows[Math.floor(this.rand() * (top + 1))];
      if (!row) continue;
      const c = Math.floor(this.rand() * row.state.length);
      const st = row.state[c];
      if ((st === WRITTEN || st === COMMITTED) && !row.pend[c]) return [row, c];
    }
    return null;
  }

  private shiftRows() {
    const g = this.g;
    if (!g) return;
    const k = Math.max(2, Math.round(g.rows * 0.22));
    const current = this.currentShift();
    const out = this.rows.splice(0, k);
    for (const row of out) row.idx -= k;
    for (const row of this.ghosts) row.idx -= k;
    this.ghosts.push(...out);
    for (const row of this.rows) row.idx -= k;
    for (let i = 0; i < k; i++) this.rows.push(this.newRow(g.rows - k + i, g.cols));
    this.shiftFrom = current + k * g.pitch;
    this.shiftP = 0;
  }

  private currentShift() {
    return this.shiftFrom * (1 - easeOutCubic(Math.min(1, this.shiftP)));
  }

  private assignTarget(p: Particle) {
    if (p.op !== INSERT) {
      const hit = this.findExistingCell();
      if (hit) {
        p.row = hit[0];
        p.col = hit[1];
        if (p.op === DELETE) hit[0].pend[hit[1]] = 1;
        return;
      }
      p.op = INSERT;
    }
    let hit = this.findInsertCell();
    if (!hit) {
      this.shiftRows();
      hit = this.findInsertCell();
    }
    if (hit) {
      p.row = hit[0];
      p.col = hit[1];
      hit[0].state[hit[1]] = RESERVED;
    }
  }

  private cellPos(row: Row, col: number, out: { x: number; y: number }) {
    const g = this.g as Geometry;
    const bottom = g.grid.y + g.grid.h;
    out.x = g.grid.x + col * g.pitch + g.cell / 2;
    out.y = bottom - g.cell / 2 - row.idx * g.pitch - this.currentShift();
  }

  private buildOutCurve(p: Particle) {
    const g = this.g as Geometry;
    const c = this.outCurve;
    const x0 = g.core.x + g.core.hw;
    const y0 = g.core.y;
    const t = this.tmp2;
    if (p.row) this.cellPos(p.row, p.col, t);
    else {
      t.x = g.grid.x;
      t.y = g.core.y;
    }
    const gx = g.grid.x - g.cell;
    c[0] = x0;
    c[1] = y0;
    c[2] = x0 + (gx - x0) * 0.5;
    c[3] = y0;
    c[4] = gx - (gx - x0) * 0.22;
    c[5] = t.y;
    c[6] = t.x;
    c[7] = t.y;
    return c;
  }

  private land(p: Particle) {
    const row = p.row;
    if (!row || row.idx < 0) return;
    const c = p.col;
    if (p.op === INSERT) {
      row.state[c] = WRITTEN;
    } else if (p.op === UPDATE) {
      if (row.state[c] === COMMITTED) row.state[c] = WRITTEN;
    } else {
      row.state[c] = REMOVING;
      row.pend[c] = 0;
    }
    row.flash[c] = 1;
    row.tone[c] = p.op;
    const g = this.g as Geometry;
    this.cellPos(row, c, this.tmp);
    this.pulses.push({
      x: this.tmp.x,
      y: this.tmp.y,
      t: 0,
      life: 0.45,
      tone: p.op,
      r0: g.cell * 0.5,
      r1: g.cell * 1.6,
      square: true,
    });
  }

  private step(dt: number) {
    const g = this.g;
    if (!g) return;
    this.time += dt;
    this.introT += dt;

    if (this.introT > 0.5) {
      this.txClock -= dt;
      while (this.txClock <= 0) {
        this.spawnTransaction();
        const mean = 2.2 / this.rate;
        this.txClock += -Math.log(1 - this.rand() * 0.98) * mean;
      }
    }
    for (let i = this.pendingSpawns.length - 1; i >= 0; i--) {
      const s = this.pendingSpawns[i];
      s.delay -= dt;
      if (s.delay <= 0) {
        this.spawn(s.src);
        this.pendingSpawns.splice(i, 1);
      }
    }

    const ps = this.particles;
    let keep = 0;
    for (let i = 0; i < ps.length; i++) {
      const p = ps[i];
      let alive = true;
      if (p.phase === 0) {
        p.t += dt / p.dur;
        if (p.t >= 1) {
          p.t = 1;
          p.phase = 1;
          p.qt = 0;
          p.x = p.curve[6];
          p.y = p.curve[7];
          this.queue.push(p);
        }
      } else if (p.phase === 1) {
        p.qt += dt;
      } else {
        p.t += dt / p.dur;
        if (p.t >= 1) {
          this.land(p);
          alive = false;
        }
      }
      if (alive) ps[keep++] = p;
    }
    ps.length = keep;

    const q = this.queue;
    const n = q.length;
    const slot = Math.min(6, (g.core.hh * 1.5) / Math.max(1, n));
    const k = Math.min(1, dt * 14);
    for (let i = 0; i < n; i++) {
      const p = q[i];
      const ty = g.core.y + (i - (n - 1) / 2) * slot;
      p.x += (g.core.x - p.x) * k;
      p.y += (ty - p.y) * k;
    }
    this.popClock += dt;
    const gap = Math.min(0.05, 0.5 / this.rate);
    if (n && this.popClock >= gap && q[0].qt >= 0.1) {
      const p = q.shift() as Particle;
      this.popClock = 0;
      this.assignTarget(p);
      p.phase = 2;
      p.t = 0;
      p.dur = (curveLength(this.buildOutCurve(p)) / this.speed) * 1.15;
      this.corePulse = Math.min(1, this.corePulse + 0.35);
      this.pulses.push({
        x: g.core.x + g.core.hw,
        y: g.core.y,
        t: 0,
        life: 0.35,
        tone: p.op,
        r0: 2,
        r1: 10,
        square: false,
      });
    }

    const decay = dt / 0.9;
    const decayRows = (rows: Row[]) => {
      for (const row of rows) {
        for (let c = 0; c < row.flash.length; c++) {
          if (row.flash[c] > 0) {
            row.flash[c] = Math.max(0, row.flash[c] - decay);
            if (row.state[c] === REMOVING && row.flash[c] < 0.35) row.state[c] = EMPTY;
          }
        }
      }
    };
    decayRows(this.rows);

    if (this.shiftP < 1) {
      this.shiftP = Math.min(1, this.shiftP + dt / 0.7);
      if (this.shiftP >= 1) {
        this.shiftFrom = 0;
        this.ghosts = [];
      }
    }

    this.commitClock -= dt;
    if (this.commitClock <= 0 && this.sweepT < 0) {
      this.sweepT = 0;
      this.commitClock = 2.6;
    }
    if (this.sweepT >= 0) {
      this.sweepT += dt / 0.6;
      const sweepY = g.grid.y + easeOutCubic(Math.min(1, this.sweepT)) * (g.grid.h + 4);
      const bottom = g.grid.y + g.grid.h;
      const shift = this.currentShift();
      for (const row of this.rows) {
        const rowTop = bottom - g.cell - row.idx * g.pitch - shift;
        if (rowTop > sweepY) continue;
        for (let c = 0; c < row.state.length; c++) {
          if (row.state[c] === WRITTEN && row.flash[c] < 0.4) {
            row.state[c] = COMMITTED;
            row.flash[c] = 0.45;
            row.tone[c] = TONE_COMMIT;
          }
        }
      }
      if (this.sweepT >= 1) this.sweepT = -1;
    }

    for (let i = this.pulses.length - 1; i >= 0; i--) {
      const pu = this.pulses[i];
      pu.t += dt / pu.life;
      if (pu.t >= 1) this.pulses.splice(i, 1);
    }
    for (let i = 0; i < 3; i++) this.srcPulse[i] = Math.max(0, this.srcPulse[i] - dt * 2.2);
    this.corePulse = Math.max(0, this.corePulse - dt * 1.6);
  }

  /** Reduced motion: advance the simulation off-screen and paint one composed frame. */
  private renderStill() {
    if (!this.g || !this.pal) return;
    this.resetSim(false);
    this.introT = 10;
    for (let i = 0; i < 60 * 9; i++) this.step(1 / 60);
    this.draw();
  }

  // ---------------------------------------------------------------- rendering

  private draw() {
    const g = this.g;
    const pal = this.pal;
    if (!g || !pal) return;
    const c = this.ctx;
    c.setTransform(this.dpr, 0, 0, this.dpr, 0, 0);
    c.clearRect(0, 0, this.w, this.h);

    const intro = this.introT < 1.1;
    if (intro) {
      this.drawStatic(c, this.introT);
    } else {
      if (!this.staticReady) {
        const sc = this.staticLayer.getContext("2d");
        if (sc) {
          sc.setTransform(this.dpr, 0, 0, this.dpr, 0, 0);
          sc.clearRect(0, 0, this.w, this.h);
          this.drawStatic(sc, 10);
          this.staticReady = true;
        }
      }
      c.drawImage(this.staticLayer, 0, 0, this.w, this.h);
    }

    this.drawCore(c, g, pal);
    this.drawGrid(c, g, pal);
    this.drawParticles(c, g, pal);
    this.drawPulses(c, pal);
  }

  private drawStatic(c: CanvasRenderingContext2D, t: number) {
    const g = this.g as Geometry;
    const pal = this.pal as Palette;
    const dark = pal.dark;
    const lanesP = easeOutExpo(clamp(t / 0.8, 0, 1));
    const fanP = easeOutExpo(clamp((t - 0.3) / 0.7, 0, 1));
    const nodesA = clamp(t / 0.35, 0, 1);

    c.save();
    c.lineCap = "round";
    const curve = new Float32Array(8);
    const stroke = (p: number) => {
      if (p >= 1) {
        c.setLineDash([]);
      } else {
        const len = curveLength(curve) + 2;
        c.setLineDash([len, len]);
        c.lineDashOffset = len * (1 - p);
      }
      c.beginPath();
      c.moveTo(curve[0], curve[1]);
      c.bezierCurveTo(curve[2], curve[3], curve[4], curve[5], curve[6], curve[7]);
      c.stroke();
    };

    for (let s = 0; s < 3; s++) {
      const src = g.sources[s];
      const lane = pal.lane[s];
      for (let k = -1; k <= 1; k++) {
        const x0 = src.x + src.r + 2;
        const y0 = src.y;
        const x3 = g.core.x - g.core.hw;
        const y3 = g.core.y + (s - 1) * g.core.hh * 0.5 + k * g.spread;
        curve.set([x0, y0, x0 + (x3 - x0) * 0.55, y0, x3 - (x3 - x0) * 0.4, y3, x3, y3]);
        c.lineWidth = k === 0 ? 1.15 : 0.8;
        c.strokeStyle = rgba(lane, (k === 0 ? 0.34 : 0.16) * (dark ? 1 : 1.5));
        stroke(lanesP);
      }
    }

    const x0 = g.core.x + g.core.hw;
    const y0 = g.core.y;
    const gx = g.grid.x - g.cell;
    const bottom = g.grid.y + g.grid.h;
    const step = Math.max(1, Math.round(g.rows / 9));
    c.lineWidth = 0.8;
    c.strokeStyle = rgba(pal.ink, dark ? 0.08 : 0.12);
    for (let r = 0; r < g.rows; r += step) {
      const ty = bottom - g.cell / 2 - r * g.pitch;
      curve.set([x0, y0, x0 + (gx - x0) * 0.5, y0, gx - (gx - x0) * 0.22, ty, g.grid.x - 3, ty]);
      stroke(fanP);
    }
    c.setLineDash([]);

    c.globalAlpha = nodesA;
    for (let s = 0; s < 3; s++) this.drawSource(c, g.sources[s], pal.lane[s], dark);

    const { x, y, hw, hh } = g.core;
    capsule(c, x - hw, y - hh, hw * 2, hh * 2, hw);
    c.fillStyle = rgba(pal.accent, dark ? 0.2 : 0.14);
    c.fill();
    c.lineWidth = 1.2;
    c.strokeStyle = rgba(pal.accent, dark ? 0.85 : 0.9);
    c.stroke();

    c.strokeStyle = rgba(pal.ink, dark ? 0.28 : 0.35);
    c.lineWidth = 1;
    c.beginPath();
    c.moveTo(g.grid.x - 2, bottom + g.gap + 2.5);
    c.lineTo(g.grid.x + g.grid.w + 2, bottom + g.gap + 2.5);
    c.stroke();
    c.restore();
  }

  private drawSource(c: CanvasRenderingContext2D, s: { x: number; y: number; r: number }, lane: RGB, dark: boolean) {
    const r = s.r;
    const ry = r * 0.34;
    const top = s.y - r * 0.62;
    const bot = s.y + r * 0.62;
    c.beginPath();
    c.ellipse(s.x, top, r, ry, 0, Math.PI, 0);
    c.lineTo(s.x + r, bot);
    c.ellipse(s.x, bot, r, ry, 0, 0, Math.PI);
    c.closePath();
    c.fillStyle = rgba(lane, dark ? 0.16 : 0.18);
    c.fill();
    c.lineWidth = 1.2;
    c.strokeStyle = rgba(lane, 0.95);
    c.stroke();
    c.beginPath();
    c.ellipse(s.x, top, r, ry, 0, 0, Math.PI);
    c.stroke();
    c.globalAlpha *= 0.55;
    c.beginPath();
    c.ellipse(s.x, s.y, r, ry, 0, 0, Math.PI);
    c.stroke();
    c.globalAlpha /= 0.55;
  }

  private drawCore(c: CanvasRenderingContext2D, g: Geometry, pal: Palette) {
    const { x, y, hw, hh } = g.core;
    const a = clamp(this.introT / 0.5, 0, 1);
    if (pal.dark) {
      c.globalCompositeOperation = "lighter";
      c.globalAlpha = a * (0.22 + this.corePulse * 0.4);
      c.drawImage(this.sprite(pal.accent), x - hw * 6, y - hh * 1.35, hw * 12, hh * 2.7);
      c.globalCompositeOperation = "source-over";
    }
    c.globalAlpha = a;
    c.save();
    capsule(c, x - hw, y - hh, hw * 2, hh * 2, hw);
    c.clip();
    c.lineWidth = 1;
    const ticks = 9;
    for (let i = 0; i < ticks; i++) {
      const f = (i / ticks + this.time * 0.22) % 1;
      const ty = y - hh + f * hh * 2;
      c.strokeStyle = rgba(pal.ink, Math.sin(f * Math.PI) * (pal.dark ? 0.22 : 0.3));
      c.beginPath();
      c.moveTo(x - hw + 2.5, ty);
      c.lineTo(x + hw - 2.5, ty);
      c.stroke();
    }
    c.restore();

    for (let s = 0; s < 3; s++) {
      const p = this.srcPulse[s];
      if (p <= 0.01) continue;
      const src = g.sources[s];
      const lane = pal.lane[s];
      if (pal.dark) {
        c.globalCompositeOperation = "lighter";
        c.globalAlpha = p * 0.8;
        const sz = src.r * 3.2;
        c.drawImage(this.sprite(lane), src.x - sz / 2, src.y - sz / 2, sz, sz);
        c.globalCompositeOperation = "source-over";
      }
      c.globalAlpha = p;
      c.fillStyle = rgba(lane, 1);
      c.beginPath();
      c.arc(src.x + src.r + 2, src.y, 1.8, 0, Math.PI * 2);
      c.fill();
    }
    c.globalAlpha = 1;
  }

  private drawGrid(c: CanvasRenderingContext2D, g: Geometry, pal: Palette) {
    const dark = pal.dark;
    const bottom = g.grid.y + g.grid.h;
    const shift = this.currentShift();
    const cell = g.cell;
    const emptyStroke = rgba(pal.ink, dark ? 0.1 : 0.14);
    const writtenFill = rgba(pal.ink, dark ? 0.08 : 0.06);
    const writtenStroke = rgba(pal.ink, dark ? 0.6 : 0.62);
    const tint = mix(pal.ink, pal.accent, dark ? 0.45 : 0.6);
    const committed = rgba(tint, dark ? 0.34 : 0.42);
    const key = rgba(mix(pal.ink, pal.accent, dark ? 0.2 : 0.35), dark ? 0.62 : 0.78);

    let fillTop = 0;
    for (const row of this.rows) {
      for (let col = 0; col < row.state.length; col++) {
        if (row.state[col] !== EMPTY) {
          fillTop = row.idx;
          break;
        }
      }
    }

    c.save();
    c.beginPath();
    c.rect(g.grid.x - 4, g.grid.y - 4, g.grid.w + 8, g.grid.h + 8);
    c.clip();
    c.lineWidth = 1;

    const ghostA = 1 - easeOutCubic(Math.min(1, this.shiftP));
    const drawRows = (rows: Row[], fade: number) => {
      for (const row of rows) {
        const top = bottom - cell - row.idx * g.pitch - shift;
        if (top > bottom + 2 || top + cell < g.grid.y - 4) continue;
        let a = fade;
        if (this.introT < 1.2) a *= clamp((this.introT - 0.12 - row.idx * 0.018) / 0.3, 0, 1);
        if (a <= 0) continue;
        c.globalAlpha = a * clamp(1 - (row.idx - fillTop - 1) / 7, 0.3, 1);
        c.beginPath();
        for (let col = 0; col < row.state.length; col++) {
          const st = row.state[col];
          if (st === EMPTY || st === RESERVED) c.rect(g.grid.x + col * g.pitch + 0.5, top + 0.5, cell - 1, cell - 1);
        }
        c.strokeStyle = emptyStroke;
        c.stroke();
        c.globalAlpha = a;

        c.beginPath();
        for (let col = 1; col < row.state.length; col++) {
          if (row.state[col] === COMMITTED) c.rect(g.grid.x + col * g.pitch, top, cell, cell);
        }
        c.fillStyle = committed;
        c.fill();
        if (row.state[0] === COMMITTED) {
          c.fillStyle = key;
          c.fillRect(g.grid.x, top, cell, cell);
        }

        c.beginPath();
        for (let col = 0; col < row.state.length; col++) {
          if (row.state[col] === WRITTEN) c.rect(g.grid.x + col * g.pitch + 0.5, top + 0.5, cell - 1, cell - 1);
        }
        c.fillStyle = writtenFill;
        c.fill();
        c.strokeStyle = writtenStroke;
        c.stroke();

        for (let col = 0; col < row.state.length; col++) {
          const f = row.flash[col];
          if (f <= 0.01) continue;
          const tone = pal.tone[row.tone[col]];
          const x = g.grid.x + col * g.pitch;
          const strength = row.tone[col] === TONE_COMMIT ? 0.55 : 1;
          c.globalAlpha = a * f * strength;
          c.fillStyle = rgba(tone, 1);
          c.fillRect(x, top, cell, cell);
          if (dark && row.tone[col] !== TONE_COMMIT) {
            c.globalCompositeOperation = "lighter";
            c.globalAlpha = a * f * 0.5;
            c.drawImage(this.sprite(tone), x - cell, top - cell, cell * 3, cell * 3);
            c.globalCompositeOperation = "source-over";
          }
          c.globalAlpha = a;
        }
      }
    };
    if (this.ghosts.length) drawRows(this.ghosts, ghostA);
    drawRows(this.rows, 1);
    c.globalAlpha = 1;

    if (this.sweepT >= 0) {
      const p = easeOutCubic(Math.min(1, this.sweepT));
      const y = g.grid.y + p * (g.grid.h + 4) - 2;
      const a = Math.sin(Math.min(1, this.sweepT) * Math.PI);
      c.globalAlpha = a * 0.9;
      c.fillStyle = rgba(pal.accent, 1);
      c.fillRect(g.grid.x - 3, y, g.grid.w + 6, 1.25);
      if (dark) {
        c.globalCompositeOperation = "lighter";
        c.globalAlpha = a * 0.35;
        c.drawImage(this.sprite(pal.accent), g.grid.x - 12, y - 7, g.grid.w + 24, 14);
        c.globalCompositeOperation = "source-over";
      }
    }
    c.restore();
    c.globalAlpha = 1;
  }

  private drawGlyph(c: CanvasRenderingContext2D, op: Op, x: number, y: number, s: number) {
    c.beginPath();
    if (op === INSERT) {
      c.arc(x, y, s, 0, Math.PI * 2);
      c.fill();
    } else if (op === UPDATE) {
      const d = s * 1.2;
      c.moveTo(x, y - d);
      c.lineTo(x + d, y);
      c.lineTo(x, y + d);
      c.lineTo(x - d, y);
      c.closePath();
      c.fill();
    } else {
      c.lineWidth = 1.4;
      c.arc(x, y, s * 0.95, 0, Math.PI * 2);
      c.stroke();
    }
  }

  private drawParticles(c: CanvasRenderingContext2D, g: Geometry, pal: Palette) {
    const dark = pal.dark;
    const pt = this.tmp;
    const pt2 = this.tmp2;
    const glyph = clamp(g.cell * 0.3, 2, 3.2);
    c.lineCap = "round";

    for (const p of this.particles) {
      if (p.phase === 1) continue;
      let color: RGB;
      let curve: ArrayLike<number>;
      let ts: number[];
      if (p.phase === 0) {
        color = pal.lane[p.src];
        curve = p.curve;
        const t = p.t;
        ts = [t, t - 0.03, t - 0.065, t - 0.11];
      } else {
        color = pal.tone[p.op];
        curve = this.buildOutCurve(p);
        const e = (t: number) => (t <= 0 ? 0 : easeOutCubic(t));
        ts = [e(p.t), e(p.t - 0.035), e(p.t - 0.075), e(p.t - 0.12)];
      }

      bezier(curve, ts[0], pt);
      const hx = pt.x;
      const hy = pt.y;
      c.lineWidth = p.phase === 0 ? 1.3 : 1.7;
      for (let i = 1; i < 4; i++) {
        const t1 = Math.max(0, ts[i]);
        bezier(curve, t1, pt2);
        c.strokeStyle = rgba(color, (dark ? 0.7 : 0.8) * (1 - i / 4));
        c.beginPath();
        c.moveTo(pt.x, pt.y);
        c.lineTo(pt2.x, pt2.y);
        c.stroke();
        pt.x = pt2.x;
        pt.y = pt2.y;
        if (t1 === 0) break;
      }

      const sz = p.phase === 0 ? 10 : 16;
      if (dark) {
        c.globalCompositeOperation = "lighter";
        c.globalAlpha = p.phase === 0 ? 0.45 : 0.7;
        c.drawImage(this.sprite(color), hx - sz / 2, hy - sz / 2, sz, sz);
        c.globalCompositeOperation = "source-over";
      } else if (p.phase === 2) {
        c.globalAlpha = 0.28;
        c.drawImage(this.sprite(color), hx - sz / 2, hy - sz / 2, sz, sz);
      }
      c.globalAlpha = 1;

      if (p.phase === 0) {
        c.fillStyle = rgba(color, 1);
        c.beginPath();
        c.arc(hx, hy, 1.5, 0, Math.PI * 2);
        c.fill();
      } else {
        c.fillStyle = rgba(color, 1);
        c.strokeStyle = rgba(color, 1);
        this.drawGlyph(c, p.op, hx, hy, glyph);
      }
    }

    c.fillStyle = rgba(pal.ink, dark ? 0.95 : 0.85);
    for (const p of this.queue) {
      c.beginPath();
      c.arc(p.x, p.y, 1.6, 0, Math.PI * 2);
      c.fill();
    }
  }

  private drawPulses(c: CanvasRenderingContext2D, pal: Palette) {
    c.lineWidth = 1;
    for (const pu of this.pulses) {
      const e = easeOutCubic(pu.t);
      const r = pu.r0 + (pu.r1 - pu.r0) * e;
      c.strokeStyle = rgba(pal.tone[pu.tone], (1 - pu.t) * 0.85);
      c.beginPath();
      if (pu.square) c.rect(pu.x - r / 2, pu.y - r / 2, r, r);
      else c.arc(pu.x, pu.y, r, 0, Math.PI * 2);
      c.stroke();
    }
  }
}
