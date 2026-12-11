// A plan's life, top: proposed, frozen with a digest of its authority,
// approved by someone with standing on the repository it names, which writes a
// slot grant for that one repository. Bottom: later calls are held to the
// frozen plan and to that grant, so a call on a repository the plan did not
// name stops for a person again. Colors come only from the dg-* classes in
// docs.css. The marker id is local to this drawing.

type Box = { x: number; y: number; w: number; h: number };

// Lifecycle row: four boxes, 150 wide with 36-unit gaps (8 → 716).
const PROPOSE = { x: 8, y: 12, w: 150, h: 72 };
const FREEZE = { x: 194, y: 12, w: 150, h: 72 };
const APPROVE = { x: 380, y: 12, w: 150, h: 72 };
const GRANT = { x: 566, y: 12, w: 150, h: 72 };
const ROW1_MID = PROPOSE.y + PROPOSE.h / 2; // 48

// Later calls: two lanes into one check, then two outcomes.
const CALL_X = { x: 8, y: 144, w: 182, h: 56 };
const CALL_Y = { x: 8, y: 232, w: 182, h: 56 };
const CHECK = { x: 230, y: 144, w: 300, h: 144 };
const RUNS = { x: 566, y: 144, w: 146, h: 56 };
const ASKS = { x: 566, y: 232, w: 146, h: 56 };
const LANE_X = CALL_X.y + CALL_X.h / 2; // 172
const LANE_Y = CALL_Y.y + CALL_Y.h / 2; // 260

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
  tone?: "accent" | "ok" | "bad";
}) {
  const tall = box.h >= 72;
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
        y={box.y + (tall ? 30 : 24)}
        textAnchor="middle"
      >
        {title}
      </text>
      <text
        className="dg-text dg-text--muted"
        x={cx(box)}
        y={box.y + (tall ? 52 : 44)}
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
      markerEnd="url(#dg-arrow-plan)"
    />
  );
}

export function SecurityPlanApproval() {
  return (
    <svg viewBox="0 0 720 340" xmlns="http://www.w3.org/2000/svg">
      <defs>
        <marker
          id="dg-arrow-plan"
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

      <Node box={PROPOSE} title="Agent proposes" sub="phases, permissions" />
      <Node
        box={FREEZE}
        title="Plan frozen"
        sub="authority digest"
        tone="accent"
      />
      <Node box={APPROVE} title="Human approves" sub="with standing on X" />
      <Node box={GRANT} title="Slot grant" sub="repo X, expiring" />

      <Arrow
        x1={PROPOSE.x + PROPOSE.w}
        y1={ROW1_MID}
        x2={FREEZE.x}
        y2={ROW1_MID}
      />
      <Arrow
        x1={FREEZE.x + FREEZE.w}
        y1={ROW1_MID}
        x2={APPROVE.x}
        y2={ROW1_MID}
      />
      <Arrow
        x1={APPROVE.x + APPROVE.w}
        y1={ROW1_MID}
        x2={GRANT.x}
        y2={ROW1_MID}
      />

      <text className="dg-text dg-text--muted" x="8" y="128">
        Later calls
      </text>

      {/* the frozen plan is what later calls are held to */}
      <line
        className="dg-edge dg-edge--dashed"
        x1={cx(FREEZE)}
        y1={FREEZE.y + FREEZE.h}
        x2={cx(FREEZE)}
        y2={CHECK.y}
        markerEnd="url(#dg-arrow-plan)"
      />
      <text className="dg-text" x={cx(FREEZE) + 10} y="120">
        calls held to it
      </text>

      <Node box={CALL_X} title="Call on repo X" sub="inside the plan" />
      <Node box={CALL_Y} title="Call on repo Y" sub="same permission" />

      <rect
        className="dg-box dg-box--accent"
        x={CHECK.x}
        y={CHECK.y}
        width={CHECK.w}
        height={CHECK.h}
        rx="10"
      />
      <text
        className="dg-text dg-text--strong"
        x={cx(CHECK)}
        y={CHECK.y + 50}
        textAnchor="middle"
      >
        Each call
      </text>
      <text
        className="dg-text"
        x={cx(CHECK)}
        y={CHECK.y + 76}
        textAnchor="middle"
      >
        in the active phase’s permissions?
      </text>
      <text
        className="dg-text"
        x={cx(CHECK)}
        y={CHECK.y + 98}
        textAnchor="middle"
      >
        allowed on this repo?
      </text>

      <Arrow x1={CALL_X.x + CALL_X.w} y1={LANE_X} x2={CHECK.x} y2={LANE_X} />
      <Arrow x1={CALL_Y.x + CALL_Y.w} y1={LANE_Y} x2={CHECK.x} y2={LANE_Y} />
      <Arrow x1={CHECK.x + CHECK.w} y1={LANE_X} x2={RUNS.x} y2={LANE_X} />
      <Arrow x1={CHECK.x + CHECK.w} y1={LANE_Y} x2={ASKS.x} y2={LANE_Y} deny />

      <Node box={RUNS} title="Runs" sub="no new prompt" tone="ok" />
      <Node box={ASKS} title="Asks again" sub="no grant on Y" tone="bad" />

      <text
        className="dg-text dg-text--muted"
        x="360"
        y="322"
        textAnchor="middle"
      >
        Re-wording the plan keeps its digest. A new permission, repo or budget
        asks again.
      </text>
    </svg>
  );
}
