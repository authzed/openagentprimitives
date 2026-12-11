// How one tool call is authorized: a few relationships in the SpiceDB graph
// (top), and the per-call check that reads them (bottom). Colors come only
// from the dg-* classes in docs.css. The marker id is local to this drawing so
// two diagrams on one page never share a definition.

// Graph nodes: the requester (alice) above the session, the owner (bob)
// above the resource.
const USER = { x: 40, y: 12, w: 200, h: 56 };
const OWNER = { x: 480, y: 12, w: 200, h: 56 };
const SESSION = { x: 40, y: 132, w: 200, h: 56 };
const REPO = { x: 480, y: 132, w: 200, h: 56 };
const GRANT_Y = SESSION.y + SESSION.h / 2; // 160, mid-height of both lower nodes

// Per-call flow.
const CALL = { x: 6, y: 244, w: 190, h: 84 };
const CHECK = { x: 250, y: 244, w: 230, h: 84 };
const ALLOW = { x: 534, y: 228, w: 180, h: 52 };
const DENY = { x: 534, y: 296, w: 180, h: 72 };
const FLOW_MID = CALL.y + CALL.h / 2; // 286

const cx = (b: { x: number; w: number }) => b.x + b.w / 2;

function Node({
  box,
  title,
  sub,
}: {
  box: { x: number; y: number; w: number; h: number };
  title: string;
  sub: string;
}) {
  return (
    <g>
      <rect
        className="dg-box"
        x={box.x}
        y={box.y}
        width={box.w}
        height={box.h}
        rx="10"
      />
      <text
        className="dg-text dg-text--strong"
        x={cx(box)}
        y={box.y + 24}
        textAnchor="middle"
      >
        {title}
      </text>
      <text
        className="dg-text dg-text--muted"
        x={cx(box)}
        y={box.y + 44}
        textAnchor="middle"
      >
        {sub}
      </text>
    </g>
  );
}

export function SecurityAuthzGraph() {
  return (
    <svg viewBox="0 0 720 380" xmlns="http://www.w3.org/2000/svg">
      <defs>
        <marker
          id="dg-arrow-authz"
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

      <text
        className="dg-text dg-text--muted"
        x="360"
        y={USER.y + 32}
        textAnchor="middle"
      >
        The graph
      </text>

      <Node box={USER} title="user:alice" sub="the requester" />
      <Node box={OWNER} title="user:bob" sub="owns the repo" />
      <Node box={SESSION} title="agentsession" sub="this conversation" />
      <Node box={REPO} title="repo:acme/api" sub="the resource" />

      {/* alice may interact with the session */}
      <line
        className="dg-edge"
        x1={cx(USER)}
        y1={USER.y + USER.h}
        x2={cx(SESSION)}
        y2={SESSION.y}
        markerEnd="url(#dg-arrow-authz)"
      />
      <text className="dg-text" x={cx(USER) + 10} y={104}>
        interact
      </text>

      {/* bob owns the repo */}
      <line
        className="dg-edge"
        x1={cx(OWNER)}
        y1={OWNER.y + OWNER.h}
        x2={cx(REPO)}
        y2={REPO.y}
        markerEnd="url(#dg-arrow-authz)"
      />
      <text className="dg-text" x={cx(OWNER) + 10} y={104}>
        owner
      </text>

      {/* an approval writes a grant on the repo, pointing at the session */}
      <line
        className="dg-edge dg-edge--dashed"
        x1={REPO.x}
        y1={GRANT_Y}
        x2={SESSION.x + SESSION.w}
        y2={GRANT_Y}
        markerEnd="url(#dg-arrow-authz)"
      />
      <text
        className="dg-text"
        x={(REPO.x + SESSION.x + SESSION.w) / 2}
        y={GRANT_Y - 8}
        textAnchor="middle"
      >
        slot grant
      </text>
      <text
        className="dg-text dg-text--muted"
        x={(REPO.x + SESSION.x + SESSION.w) / 2}
        y={GRANT_Y + 20}
        textAnchor="middle"
      >
        written when bob approves
      </text>

      <text className="dg-text dg-text--muted" x="6" y="228">
        Each call
      </text>

      <rect
        className="dg-box"
        x={CALL.x}
        y={CALL.y}
        width={CALL.w}
        height={CALL.h}
        rx="10"
      />
      <text
        className="dg-text dg-text--strong"
        x={cx(CALL)}
        y={CALL.y + 26}
        textAnchor="middle"
      >
        Tool call
      </text>
      <text
        className="dg-text"
        x={cx(CALL)}
        y={CALL.y + 48}
        textAnchor="middle"
      >
        git push to acme/api
      </text>

      <line
        className="dg-edge"
        x1={CALL.x + CALL.w}
        y1={FLOW_MID}
        x2={CHECK.x}
        y2={FLOW_MID}
        markerEnd="url(#dg-arrow-authz)"
      />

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
        y={CHECK.y + 26}
        textAnchor="middle"
      >
        SpiceDB check
      </text>
      <text
        className="dg-text"
        x={cx(CHECK)}
        y={CHECK.y + 48}
        textAnchor="middle"
      >
        write on repo:acme/api
      </text>
      <text
        className="dg-text dg-text--muted"
        x={cx(CHECK)}
        y={CHECK.y + 68}
        textAnchor="middle"
      >
        for user:alice
      </text>

      <line
        className="dg-edge"
        x1={CHECK.x + CHECK.w}
        y1={FLOW_MID - 10}
        x2={ALLOW.x}
        y2={ALLOW.y + ALLOW.h / 2}
        markerEnd="url(#dg-arrow-authz)"
      />
      <line
        className="dg-edge dg-edge--deny"
        x1={CHECK.x + CHECK.w}
        y1={FLOW_MID + 10}
        x2={DENY.x}
        y2={DENY.y + DENY.h / 2}
        markerEnd="url(#dg-arrow-authz)"
      />

      <rect
        className="dg-box dg-box--ok"
        x={ALLOW.x}
        y={ALLOW.y}
        width={ALLOW.w}
        height={ALLOW.h}
        rx="10"
      />
      <text
        className="dg-text dg-text--strong"
        x={cx(ALLOW)}
        y={ALLOW.y + 22}
        textAnchor="middle"
      >
        Allow
      </text>
      <text
        className="dg-text dg-text--muted"
        x={cx(ALLOW)}
        y={ALLOW.y + 42}
        textAnchor="middle"
      >
        the call runs
      </text>

      <rect
        className="dg-box dg-box--bad"
        x={DENY.x}
        y={DENY.y}
        width={DENY.w}
        height={DENY.h}
        rx="10"
      />
      <text
        className="dg-text dg-text--strong"
        x={cx(DENY)}
        y={DENY.y + 22}
        textAnchor="middle"
      >
        Deny or error
      </text>
      <text
        className="dg-text dg-text--muted"
        x={cx(DENY)}
        y={DENY.y + 42}
        textAnchor="middle"
      >
        bob may approve,
      </text>
      <text
        className="dg-text dg-text--muted"
        x={cx(DENY)}
        y={DENY.y + 60}
        textAnchor="middle"
      >
        otherwise refused
      </text>
    </svg>
  );
}
