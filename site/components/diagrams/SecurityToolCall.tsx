// One tool call, in the order the runner's pipeline runs it
// (pkg/authz/hooks/order.go). Row one, left to right: the pre-call gates. Row
// two, right to left: toolspec validation, the tool, the result guard and the
// marking before the model reads it. Every gate before the tool can refuse;
// the dashed path is the meta tools that skip the gates. Colors come only from
// the dg-* classes in docs.css. The marker id is local to this drawing.

type Box = { x: number; y: number; w: number; h: number };

const W = 130; // gate box width
const ROW1 = 40; // y 40 → 112
const ROW2 = 250; // y 250 → 322
const H = 72;
const COLS = [120, 274, 428, 582]; // rights: 250, 404, 558, 712 (gaps of 24)

const MODEL: Box = { x: 8, y: ROW1, w: 88, h: ROW2 + H - ROW1 }; // 8 → 96, y 40 → 322
const REFUSED: Box = { x: 120, y: 146, w: 540, h: 44 }; // 120 → 660, y 146 → 190

const r1 = (i: number): Box => ({ x: COLS[i], y: ROW1, w: W, h: H });
const r2 = (i: number): Box => ({ x: COLS[i], y: ROW2, w: W, h: H });

const ORIGIN = r1(0);
const GUARD_ARGS = r1(1);
const PLAN = r1(2);
const AUTHZ = r1(3);
const TOOLSPEC = r2(3);
const RUNS = r2(2);
const GUARD_RESULT = r2(1);
const MARKED = r2(0);

const CALL_Y = ROW1 + H / 2; // 76
const BACK_Y = ROW2 + H / 2; // 286
const DOWN_X = 690; // authz → toolspec, right of REFUSED (660)
const DENY_X5 = 610; // authz and toolspec refusals, inside column 5 (582 → 712)
const META_Y = 218; // between REFUSED (190) and row two (250)
const META_X = 150; // lands on MARKED's top edge (120 → 250)

const cx = (b: Box) => b.x + b.w / 2;
const ARROW = "url(#dg-arrow-toolcall)";

function Node({
  box,
  title,
  lines,
  tone,
}: {
  box: Box;
  title: string;
  lines: [string, string];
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
        y={box.y + 25}
        textAnchor="middle"
      >
        {title}
      </text>
      {lines.map((line, i) => (
        <text
          key={line}
          className="dg-text dg-text--muted"
          x={cx(box)}
          y={box.y + 46 + i * 17}
          textAnchor="middle"
        >
          {line}
        </text>
      ))}
    </g>
  );
}

function Edge({
  x1,
  y1,
  x2,
  y2,
  deny,
}: {
  x1: number;
  y1: number;
  x2: number;
  y2: number;
  deny?: boolean;
}) {
  return (
    <line
      className={deny ? "dg-edge dg-edge--deny" : "dg-edge"}
      x1={x1}
      y1={y1}
      x2={x2}
      y2={y2}
      markerEnd={ARROW}
    />
  );
}

export function SecurityToolCall() {
  return (
    <svg viewBox="0 0 720 364" xmlns="http://www.w3.org/2000/svg">
      <defs>
        <marker
          id="dg-arrow-toolcall"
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

      <text className="dg-text dg-text--muted" x={COLS[0]} y="28">
        Before the tool runs
      </text>

      {/* the model spans both rows: the call leaves on row one, the result returns on row two */}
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
        y="176"
        textAnchor="middle"
      >
        Model
      </text>
      <text
        className="dg-text dg-text--muted"
        x={cx(MODEL)}
        y="196"
        textAnchor="middle"
      >
        proposes
      </text>

      {/* row one: pre-call gates */}
      <Node
        box={ORIGIN}
        title="Origin checks"
        lines={["MCP spec, revoked,", "circuit breaker"]}
        tone="accent"
      />
      <Node
        box={GUARD_ARGS}
        title="Content guard"
        lines={["on the arguments,", "if configured"]}
        tone="accent"
      />
      <Node
        box={PLAN}
        title="Plan gate"
        lines={["inside the plan?", "if enabled"]}
        tone="accent"
      />
      <Node
        box={AUTHZ}
        title="Authorization"
        lines={["SpiceDB check;", "an error is a no"]}
        tone="accent"
      />

      {/* row two, right to left: validation, the tool, the way back */}
      <Node
        box={TOOLSPEC}
        title="Toolspec"
        lines={["CLI args checked", "by the operator"]}
        tone="accent"
      />
      <Node
        box={RUNS}
        title="Tool runs"
        lines={["sandbox pod or", "MCP server"]}
      />
      <Node
        box={GUARD_RESULT}
        title="Content guard"
        lines={["on the result,", "if configured"]}
      />
      <Node
        box={MARKED}
        title="Marked as data"
        lines={["fresh nonce, kept", "in signed log"]}
      />

      {/* refusal */}
      <rect
        className="dg-box dg-box--bad"
        x={REFUSED.x}
        y={REFUSED.y}
        width={REFUSED.w}
        height={REFUSED.h}
        rx="10"
      />
      <text
        className="dg-text dg-text--strong"
        x={cx(REFUSED)}
        y={REFUSED.y + 27}
        textAnchor="middle"
      >
        Refused: the model reads an error, and nothing ran
      </text>

      {/* the call, row one */}
      <Edge x1={MODEL.x + MODEL.w} y1={CALL_Y} x2={ORIGIN.x} y2={CALL_Y} />
      <Edge x1={ORIGIN.x + W} y1={CALL_Y} x2={GUARD_ARGS.x} y2={CALL_Y} />
      <Edge x1={GUARD_ARGS.x + W} y1={CALL_Y} x2={PLAN.x} y2={CALL_Y} />
      <Edge x1={PLAN.x + W} y1={CALL_Y} x2={AUTHZ.x} y2={CALL_Y} />
      <Edge x1={DOWN_X} y1={ROW1 + H} x2={DOWN_X} y2={ROW2} />

      {/* row two */}
      <Edge x1={TOOLSPEC.x} y1={BACK_Y} x2={RUNS.x + W} y2={BACK_Y} />
      <Edge x1={RUNS.x} y1={BACK_Y} x2={GUARD_RESULT.x + W} y2={BACK_Y} />
      <Edge x1={GUARD_RESULT.x} y1={BACK_Y} x2={MARKED.x + W} y2={BACK_Y} />
      <Edge x1={MARKED.x} y1={BACK_Y} x2={MODEL.x + MODEL.w} y2={BACK_Y} />

      {/* refusals */}
      <Edge deny x1={cx(ORIGIN)} y1={ROW1 + H} x2={cx(ORIGIN)} y2={REFUSED.y} />
      <Edge
        deny
        x1={cx(GUARD_ARGS)}
        y1={ROW1 + H}
        x2={cx(GUARD_ARGS)}
        y2={REFUSED.y}
      />
      <Edge deny x1={cx(PLAN)} y1={ROW1 + H} x2={cx(PLAN)} y2={REFUSED.y} />
      <Edge deny x1={DENY_X5} y1={ROW1 + H} x2={DENY_X5} y2={REFUSED.y} />
      <Edge
        deny
        x1={DENY_X5}
        y1={ROW2}
        x2={DENY_X5}
        y2={REFUSED.y + REFUSED.h}
      />

      {/* meta tools with a trivial permission skip the gates */}
      <path
        className="dg-edge dg-edge--dashed"
        d={`M${MODEL.x + MODEL.w} ${META_Y} H${META_X} V${ROW2}`}
        markerEnd={ARROW}
      />
      <text className="dg-text" x={META_X + 12} y={META_Y + 5}>
        meta tools with a trivial permission skip the gates
      </text>

      <text
        className="dg-text dg-text--muted"
        x="360"
        y="352"
        textAnchor="middle"
      >
        Configured content guards still inspect a meta tool’s arguments, and
        every result is marked as data.
      </text>
    </svg>
  );
}
