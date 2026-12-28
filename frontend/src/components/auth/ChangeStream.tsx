import { useEffect, useRef, useState, type RefObject } from "react";
import { ChangeStreamEngine, type StreamLayout } from "./change-stream-engine";

const SOURCES = [
  { name: "MongoDB", via: "change streams" },
  { name: "PostgreSQL", via: "WAL · pgoutput" },
  { name: "MySQL", via: "binlog" },
];

interface ChangeStreamProps {
  /** Elements the composition should keep clear of (brand on mobile, headline block). */
  avoidTop?: RefObject<HTMLElement | null>;
  avoidBottom?: RefObject<HTMLElement | null>;
}

export function ChangeStream({ avoidTop, avoidBottom }: ChangeStreamProps) {
  const hostRef = useRef<HTMLDivElement>(null);
  const innerRef = useRef<HTMLDivElement>(null);
  const canvasRef = useRef<HTMLCanvasElement>(null);
  const latticeRef = useRef<HTMLDivElement>(null);
  const [layout, setLayout] = useState<StreamLayout | null>(null);

  useEffect(() => {
    const host = hostRef.current;
    const canvas = canvasRef.current;
    if (!host || !canvas) return;
    let engine: ChangeStreamEngine | null = null;
    try {
      engine = new ChangeStreamEngine({
        host,
        canvas,
        inner: innerRef.current,
        lattice: latticeRef.current,
        pointerTarget: host.parentElement,
        avoidTop: avoidTop?.current,
        avoidBottom: avoidBottom?.current,
        onLayout: setLayout,
      });
    } catch {
      engine = null;
    }
    return () => engine?.destroy();
  }, [avoidTop, avoidBottom]);

  return (
    <>
      <div ref={latticeRef} className="auth-lattice" aria-hidden="true" />
      <div
        ref={hostRef}
        className="auth-stage"
        role="img"
        aria-label="Diagram: change events from MongoDB, PostgreSQL and MySQL pass through Fusion CDC in commit order and land as rows in an Apache Iceberg table."
      >
        <div ref={innerRef} className="auth-stage-inner" aria-hidden="true">
          <canvas ref={canvasRef} className="auth-canvas" />
          {layout && <StreamLabels layout={layout} />}
        </div>
      </div>
    </>
  );
}

function StreamLabels({ layout }: { layout: StreamLayout }) {
  const { sources, core, grid, compact } = layout;
  return (
    <div className="auth-nodes" data-compact={compact || undefined}>
      {sources.map((s, i) => (
        <div
          key={SOURCES[i].name}
          className="auth-node"
          style={{ transform: `translate(${Math.round(s.x - s.r)}px, ${Math.round(s.y + s.r * 0.98 + 6)}px)` }}
        >
          <span className="auth-node-name">{SOURCES[i].name}</span>
          <span className="auth-node-via">{SOURCES[i].via}</span>
        </div>
      ))}
      <div
        className="auth-node auth-node-center"
        style={{ transform: `translate(${Math.round(core.x)}px, ${Math.round(core.y + core.hh + 10)}px) translateX(-50%)` }}
      >
        <span className="auth-node-name">Fusion</span>
        <span className="auth-node-via">in commit order</span>
      </div>
      <div
        className="auth-node auth-node-above"
        style={{ transform: `translate(${Math.round(grid.x)}px, ${Math.round(grid.y - 10)}px) translateY(-100%)` }}
      >
        <span className="auth-node-name">Apache Iceberg</span>
        <span className="auth-node-via">rows commit per snapshot</span>
      </div>
    </div>
  );
}
