import type { JSX } from "react";
import { DIAGRAM_META, type DiagramName } from "./meta";
import { SecurityAuditChain } from "./SecurityAuditChain";
import { SecurityAuthzGraph } from "./SecurityAuthzGraph";
import { SecurityIdentityResolution } from "./SecurityIdentityResolution";
import { SecurityLayers } from "./SecurityLayers";
import { SecurityPlanApproval } from "./SecurityPlanApproval";
import { SecurityToolCall } from "./SecurityToolCall";
import { SecurityToolPod } from "./SecurityToolPod";

// Typed over DiagramName so a meta entry with no drawing fails typecheck.
export const SVGS: Record<DiagramName, () => JSX.Element> = {
  "security-layers": SecurityLayers,
  "security-tool-call": SecurityToolCall,
  "security-identity-resolution": SecurityIdentityResolution,
  "security-authz-graph": SecurityAuthzGraph,
  "security-plan-approval": SecurityPlanApproval,
  "security-tool-pod": SecurityToolPod,
  "security-audit-chain": SecurityAuditChain,
};

function isDiagram(name: string): name is DiagramName {
  return Object.hasOwn(DIAGRAM_META, name);
}

// An inline-SVG figure for guides: <Diagram name="security-layers" />. The
// wrapper is named by the caption and described by a visually hidden copy of
// the description, so a screen reader hears a short name first and the whole
// account on request. Ids derive from the name: a page embeds each diagram
// once. The drawing scales to the column.
export function Diagram({ name }: { name: string }) {
  if (!isDiagram(name)) return null;
  const { title, description } = DIAGRAM_META[name];
  const Svg = SVGS[name];
  const titleId = `diagram-${name}-title`;
  const descId = `diagram-${name}-desc`;
  return (
    <figure className="doc-diagram">
      <div role="img" aria-labelledby={titleId} aria-describedby={descId}>
        <Svg />
      </div>
      <figcaption id={titleId}>{title}</figcaption>
      <div id={descId} className="doc-sr">
        {description}
      </div>
    </figure>
  );
}
