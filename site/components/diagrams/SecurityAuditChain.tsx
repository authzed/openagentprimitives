// One publisher's hash chain in one session's scope. Each entry carries its
// seq, the digest of the entry before it, and an Ed25519 signature over both.
// `oap audit verify` checks the chain against the trust roots and names what
// each kind of tampering looks like. Colors come only from the dg-* classes in
// docs.css. The marker id is local to this drawing.

type Box = { x: number; y: number; w: number; h: number };

// Three entries, left to right; each later one points back at the one before.
const E1 = { x: 16, y: 40, w: 184, h: 124 }; // 16 → 200
const E2 = { x: 268, y: 40, w: 184, h: 124 }; // 268 → 452
const E3 = { x: 520, y: 40, w: 184, h: 124 }; // 520 → 704, y 40 → 164

// Trust roots, bottom left; the verifier, bottom right.
const ROOTS = { x: 16, y: 236, w: 268, h: 104 }; // 16 → 284, y 236 → 340
const VERIFY = { x: 404, y: 236, w: 300, h: 144 }; // 404 → 704, y 236 → 380

const PREV_Y = E1.y + 54; // 94: the prevHash line, where the back-links run
const ROOTS_Y = ROOTS.y + 64; // 300: the keys-and-head arrow

const cx = (b: Box) => b.x + b.w / 2;

function Entry({ box, seq, prev }: { box: Box; seq: number; prev: string }) {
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
        y={box.y + 26}
        textAnchor="middle"
      >
        {`seq ${seq}`}
      </text>
      <text className="dg-text" x={cx(box)} y={PREV_Y} textAnchor="middle">
        {`prevHash: ${prev}`}
      </text>
      <text
        className="dg-text dg-text--muted"
        x={cx(box)}
        y={box.y + 78}
        textAnchor="middle"
      >
        content + header
      </text>
      <text
        className="dg-text dg-text--muted"
        x={cx(box)}
        y={box.y + 102}
        textAnchor="middle"
      >
        sig: Ed25519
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
      markerEnd="url(#dg-arrow-auditchain)"
    />
  );
}

function Lines({
  box,
  title,
  lines,
  tone,
}: {
  box: Box;
  title: string;
  lines: string[];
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
      {lines.map((line, i) => (
        <text
          key={line}
          className="dg-text"
          x={cx(box)}
          y={box.y + 48 + i * 20}
          textAnchor="middle"
        >
          {line}
        </text>
      ))}
    </g>
  );
}

export function SecurityAuditChain() {
  return (
    <svg viewBox="0 0 720 416" xmlns="http://www.w3.org/2000/svg">
      <defs>
        <marker
          id="dg-arrow-auditchain"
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

      <text className="dg-text dg-text--muted" x={E1.x} y="24">
        {"One publisher's chain in one session's scope"}
      </text>

      <Entry box={E1} seq={1} prev="none" />
      <Entry box={E2} seq={2} prev="H(seq 1)" />
      <Entry box={E3} seq={3} prev="H(seq 2)" />

      {/* each entry links back to the digest of the one before */}
      <Arrow x1={E2.x} y1={PREV_Y} x2={E1.x + E1.w} y2={PREV_Y} />
      <Arrow x1={E3.x} y1={PREV_Y} x2={E2.x + E2.w} y2={PREV_Y} />

      <Lines
        box={ROOTS}
        title="Trust roots"
        lines={[
          "session key: AgentSession.status",
          "component keys: a ConfigMap",
          "chain heads: status, at completion",
        ]}
      />
      <Lines
        box={VERIFY}
        title="oap audit verify"
        tone="accent"
        lines={[
          "edited entry: bad signature",
          "unknown signer: unknown key",
          "deleted entry: gap",
          "two at one seq: fork",
          "cut tail: truncated (vs head)",
        ]}
      />

      {/* the verifier reads the stored entries and the trust roots */}
      <Arrow
        x1={cx(VERIFY) + 58}
        y1={E3.y + E3.h}
        x2={cx(VERIFY) + 58}
        y2={VERIFY.y}
      />
      <text className="dg-text" x={cx(VERIFY) + 68} y="204">
        entries
      </text>
      <Arrow x1={ROOTS.x + ROOTS.w} y1={ROOTS_Y} x2={VERIFY.x} y2={ROOTS_Y} />
      <text
        className="dg-text"
        x={(ROOTS.x + ROOTS.w + VERIFY.x) / 2}
        y={ROOTS_Y - 10}
        textAnchor="middle"
      >
        keys, heads
      </text>

      <text
        className="dg-text dg-text--muted"
        x="360"
        y="404"
        textAnchor="middle"
      >
        The session, channelsd, authzd and the operator each keep their own
        chain.
      </text>
    </svg>
  );
}
