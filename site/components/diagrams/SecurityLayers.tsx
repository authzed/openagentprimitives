// The six-layer defense stack. Colors come only from the dg-* classes in
// docs.css, so the picture follows the light/dark theme. The arrowhead marker
// below is the pattern for every diagram that draws a directed edge.
const LAYERS = [
  ["Identity", "tools sharing every credential the process holds"],
  ["Authorization", "calls on resources the subject can't reach"],
  ["Plans & gates", "unapproved external calls; calls outside the plan"],
  ["Tool containment", "unlisted subcommands, shell injection, runaway tools"],
  ["Data & output", "reads of other sessions' memory, scripts in artifacts"],
  ["Audit & response", "unnoticed edits to the record, revoked access in use"],
] as const;

const TOP = 16;
const BAND_H = 54;
const GAP = 10;
const OUTER_X = 140;
const OUTER_W = 432;
const PAD = 8;
const STACK_X = OUTER_X + PAD;
const STACK_W = OUTER_W - 2 * PAD;
const MID_Y = TOP + (LAYERS.length * (BAND_H + GAP) - GAP) / 2;

export function SecurityLayers() {
  return (
    <svg viewBox="0 0 720 420" xmlns="http://www.w3.org/2000/svg">
      <defs>
        <marker
          id="dg-arrow-layers"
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

      <rect
        className="dg-box dg-box--bad"
        x="2"
        y={MID_Y - 52}
        width="104"
        height="104"
        rx="10"
      />
      <text
        className="dg-text dg-text--strong"
        x="54"
        y={MID_Y - 22}
        textAnchor="middle"
      >
        Model
      </text>
      <text
        className="dg-text dg-text--muted"
        x="54"
        y={MID_Y + 2}
        textAnchor="middle"
      >
        (untrusted)
      </text>
      <text
        className="dg-text dg-text--muted"
        x="54"
        y={MID_Y + 26}
        textAnchor="middle"
      >
        proposes
      </text>

      <line
        className="dg-edge"
        x1="106"
        y1={MID_Y}
        x2={OUTER_X}
        y2={MID_Y}
        markerEnd="url(#dg-arrow-layers)"
      />

      <rect
        className="dg-box dg-box--outline"
        x={OUTER_X}
        y={TOP - PAD}
        width={OUTER_W}
        height={LAYERS.length * (BAND_H + GAP) - GAP + 2 * PAD}
        rx="12"
      />

      {LAYERS.map(([name, stops], i) => {
        const y = TOP + i * (BAND_H + GAP);
        return (
          <g key={name}>
            <rect
              className={i === 0 ? "dg-box dg-box--accent" : "dg-box"}
              x={STACK_X}
              y={y}
              width={STACK_W}
              height={BAND_H}
              rx="8"
            />
            <text
              className="dg-text dg-text--strong"
              x={STACK_X + 18}
              y={y + 23}
            >{`${i + 1}. ${name}`}</text>
            <text
              className="dg-text dg-text--muted"
              x={STACK_X + 18}
              y={y + 43}
            >{`stops: ${stops}`}</text>
          </g>
        );
      })}

      <line
        className="dg-edge"
        x1={OUTER_X + OUTER_W}
        y1={MID_Y}
        x2="608"
        y2={MID_Y}
        markerEnd="url(#dg-arrow-layers)"
      />

      <rect
        className="dg-box"
        x="608"
        y={MID_Y - 40}
        width="104"
        height="80"
        rx="10"
      />
      <text
        className="dg-text dg-text--strong"
        x="660"
        y={MID_Y - 4}
        textAnchor="middle"
      >
        External
      </text>
      <text
        className="dg-text dg-text--strong"
        x="660"
        y={MID_Y + 16}
        textAnchor="middle"
      >
        systems
      </text>
    </svg>
  );
}
