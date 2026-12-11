// One sandbox tool call, left to right and back. The model's call passes the
// runner's pre-call gates, the operator validates it against the toolspec, and
// it reaches the sandbox pod as an argv array over pods/exec. The sandbox's
// egress goes through its NetworkPolicy. The result comes back through the
// content guard and is wrapped with a fresh nonce before the model reads it.
// Colors come only from the dg-* classes in docs.css. The marker id is local
// to this drawing.

type Box = { x: number; y: number; w: number; h: number };

// Pod boundaries (dashed outlines).
const RUNNER = { x: 104, y: 8, w: 276, h: 332 }; // 104 → 380
const SANDBOX = { x: 552, y: 8, w: 160, h: 332 }; // 552 → 712

// The model spans both lanes: the call leaves at y=72, the result enters at 292.
const MODEL = { x: 8, y: 40, w: 72, h: 284 }; // 8 → 80

// Runner column: pre-call gates on the call lane, guard and wrap on the way back.
const PRE = { x: 120, y: 40, w: 244, h: 64 }; // 120 → 364
const GUARD = { x: 120, y: 160, w: 244, h: 64 }; // y 160 → 224
const WRAP = { x: 120, y: 260, w: 244, h: 64 }; // y 260 → 324

// Operator, between the pods.
const SPEC = { x: 404, y: 40, w: 124, h: 64 }; // 404 → 528

// Sandbox column: the tool spans the call and result lanes; egress below it.
const TOOL = { x: 566, y: 40, w: 132, h: 184 }; // 566 → 698, y 40 → 224
const NETPOL = { x: 566, y: 260, w: 132, h: 64 }; // y 260 → 324

const CALL_Y = PRE.y + PRE.h / 2; // 72
const RESULT_Y = GUARD.y + GUARD.h / 2; // 192
const BACK_Y = WRAP.y + WRAP.h / 2; // 292

const cx = (b: Box) => b.x + b.w / 2;

function Node({
  box,
  title,
  sub,
  tone,
}: {
  box: Box;
  title: string;
  sub: string;
  tone?: "accent";
}) {
  return (
    <g>
      <rect
        className={tone ? `dg-box dg-box--${tone}` : "dg-box"}
        x={box.x}
        y={box.y}
        width={box.w}
        height={box.h}
        rx="10"
      />
      <text
        className="dg-text dg-text--strong"
        x={cx(box)}
        y={box.y + 26}
        textAnchor="middle"
      >
        {title}
      </text>
      <text
        className="dg-text dg-text--muted"
        x={cx(box)}
        y={box.y + 48}
        textAnchor="middle"
      >
        {sub}
      </text>
    </g>
  );
}

function Arrow({
  x1,
  y1,
  x2,
  y2,
}: {
  x1: number;
  y1: number;
  x2: number;
  y2: number;
}) {
  return (
    <line
      className="dg-edge"
      x1={x1}
      y1={y1}
      x2={x2}
      y2={y2}
      markerEnd="url(#dg-arrow-toolpod)"
    />
  );
}

export function SecurityToolPod() {
  return (
    <svg viewBox="0 0 720 376" xmlns="http://www.w3.org/2000/svg">
      <defs>
        <marker
          id="dg-arrow-toolpod"
          viewBox="0 0 10 10"
          refX="9"
          refY="5"
          markerWidth="8"
          markerHeight="8"
          orient="auto-start-reverse"
        >
          <path className="dg-arrowhead" d="M0 0 L10 5 L0 10 z" />
        </marker>
      </defs>

      {/* pod boundaries */}
      <rect
        className="dg-box dg-box--outline"
        x={RUNNER.x}
        y={RUNNER.y}
        width={RUNNER.w}
        height={RUNNER.h}
        rx="12"
      />
      <rect
        className="dg-box dg-box--outline"
        x={SANDBOX.x}
        y={SANDBOX.y}
        width={SANDBOX.w}
        height={SANDBOX.h}
        rx="12"
      />
      <text className="dg-text dg-text--muted" x={PRE.x} y="28">
        Runner pod
      </text>
      <text
        className="dg-text dg-text--muted"
        x={cx(SPEC)}
        y="28"
        textAnchor="middle"
      >
        Operator
      </text>
      <text className="dg-text dg-text--muted" x={TOOL.x} y="28">
        Sandbox pod
      </text>

      {/* the model */}
      <rect
        className="dg-box"
        x={MODEL.x}
        y={MODEL.y}
        width={MODEL.w}
        height={MODEL.h}
        rx="10"
      />
      <text
        className="dg-text dg-text--strong"
        x={cx(MODEL)}
        y="184"
        textAnchor="middle"
      >
        Model
      </text>

      {/* call path */}
      <Node
        box={PRE}
        title="Pre-call gates"
        sub="breaker, guard, plan, authz"
        tone="accent"
      />
      <Node box={SPEC} title="Toolspec" sub="argv validated" tone="accent" />

      <rect
        className="dg-box"
        x={TOOL.x}
        y={TOOL.y}
        width={TOOL.w}
        height={TOOL.h}
        rx="10"
      />
      <text
        className="dg-text dg-text--strong"
        x={cx(TOOL)}
        y={TOOL.y + 26}
        textAnchor="middle"
      >
        Tool runs
      </text>
      <text
        className="dg-text"
        x={cx(TOOL)}
        y={TOOL.y + 52}
        textAnchor="middle"
      >
        argv array
      </text>
      <text
        className="dg-text dg-text--muted"
        x={cx(TOOL)}
        y={TOOL.y + 86}
        textAnchor="middle"
      >
        non-root
      </text>
      <text
        className="dg-text dg-text--muted"
        x={cx(TOOL)}
        y={TOOL.y + 108}
        textAnchor="middle"
      >
        read-only root
      </text>
      <text
        className="dg-text dg-text--muted"
        x={cx(TOOL)}
        y={TOOL.y + 130}
        textAnchor="middle"
      >
        no API token
      </text>

      <Node
        box={NETPOL}
        title="NetworkPolicy"
        sub="none, or 443/80"
        tone="accent"
      />

      {/* return path */}
      <Node
        box={GUARD}
        title="Result guard"
        sub="inspects it, if configured"
        tone="accent"
      />
      <Node box={WRAP} title="Nonce wrap" sub="fresh nonce per result" />

      <Arrow x1={MODEL.x + MODEL.w} y1={CALL_Y} x2={PRE.x} y2={CALL_Y} />
      <Arrow x1={PRE.x + PRE.w} y1={CALL_Y} x2={SPEC.x} y2={CALL_Y} />
      <Arrow x1={SPEC.x + SPEC.w} y1={CALL_Y} x2={TOOL.x} y2={CALL_Y} />
      <Arrow x1={TOOL.x} y1={RESULT_Y} x2={GUARD.x + GUARD.w} y2={RESULT_Y} />
      <text
        className="dg-text"
        x={cx(SPEC)}
        y={RESULT_Y - 12}
        textAnchor="middle"
      >
        result
      </text>
      <Arrow x1={cx(GUARD)} y1={GUARD.y + GUARD.h} x2={cx(WRAP)} y2={WRAP.y} />
      <Arrow x1={WRAP.x} y1={BACK_Y} x2={MODEL.x + MODEL.w} y2={BACK_Y} />

      {/* egress */}
      <Arrow x1={cx(TOOL)} y1={TOOL.y + TOOL.h} x2={cx(NETPOL)} y2={NETPOL.y} />
      <text className="dg-text" x={cx(TOOL) - 10} y="247" textAnchor="end">
        egress
      </text>

      <text
        className="dg-text dg-text--muted"
        x="360"
        y="364"
        textAnchor="middle"
      >
        MCP and sidecar tools skip the operator and the sandbox.
      </text>
    </svg>
  );
}
