// How a credential reaches a tool: the session's identity mode resolves to
// one of two identities, and the token broker resolves only the named
// credentials a tool declares. Colors come only from the dg-* classes in
// docs.css. The marker id is local to this drawing so two diagrams on one
// page never share a definition.
const STEPS = [
  {
    title: "Session",
    lines: ["identityMode", "from its class"],
    muted: ["four modes", "resolve to two"],
    accent: false,
  },
  {
    title: "Resolved mode",
    lines: ["agent or", "userPassthrough"],
    muted: ["a human picks for", "ask and dynamic"],
    accent: false,
  },
  {
    title: "Token broker",
    lines: ["one named", "credential"],
    muted: ["only what this", "tool declares"],
    accent: true,
  },
  {
    title: "Tool",
    lines: ["sandbox exec", "or MCP server"],
    muted: ["gets an env var", "or a header"],
    accent: false,
  },
] as const;

const X0 = 6;
const TOP = 12;
const BOX_W = 144;
const BOX_H = 136;
const GAP = 44;
const MID_Y = TOP + BOX_H / 2;
const NOT_Y = TOP + BOX_H + 28;
const NOT_H = 56;
const FULL_W = STEPS.length * BOX_W + (STEPS.length - 1) * GAP;

const boxX = (i: number) => X0 + i * (BOX_W + GAP);

export function SecurityIdentityResolution() {
  return (
    <svg viewBox="0 0 720 244" xmlns="http://www.w3.org/2000/svg">
      <defs>
        <marker
          id="dg-arrow-identity"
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

      {STEPS.map((step, i) => {
        const x = boxX(i);
        const cx = x + BOX_W / 2;
        return (
          <g key={step.title}>
            <rect
              className={step.accent ? "dg-box dg-box--accent" : "dg-box"}
              x={x}
              y={TOP}
              width={BOX_W}
              height={BOX_H}
              rx="10"
            />
            <text
              className="dg-text dg-text--strong"
              x={cx}
              y={TOP + 30}
              textAnchor="middle"
            >
              {step.title}
            </text>
            {step.lines.map((line, j) => (
              <text
                key={line}
                className="dg-text"
                x={cx}
                y={TOP + 56 + j * 20}
                textAnchor="middle"
              >
                {line}
              </text>
            ))}
            {step.muted.map((line, j) => (
              <text
                key={line}
                className="dg-text dg-text--muted"
                x={cx}
                y={TOP + 100 + j * 20}
                textAnchor="middle"
              >
                {line}
              </text>
            ))}
            {i < STEPS.length - 1 && (
              <line
                className="dg-edge"
                x1={x + BOX_W}
                y1={MID_Y}
                x2={boxX(i + 1)}
                y2={MID_Y}
                markerEnd="url(#dg-arrow-identity)"
              />
            )}
          </g>
        );
      })}

      <rect
        className="dg-box dg-box--bad"
        x={X0}
        y={NOT_Y}
        width={FULL_W}
        height={NOT_H}
        rx="10"
      />
      <text
        className="dg-text dg-text--strong"
        x={X0 + FULL_W / 2}
        y={NOT_Y + 24}
        textAnchor="middle"
      >
        Not: every secret in the process environment
      </text>
      <text
        className="dg-text dg-text--muted"
        x={X0 + FULL_W / 2}
        y={NOT_Y + 44}
        textAnchor="middle"
      >
        No process is handed the whole keyring. Each tool gets only the
        credentials it names.
      </text>
    </svg>
  );
}
