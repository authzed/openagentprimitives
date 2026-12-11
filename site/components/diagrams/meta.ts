// Every diagram a guide can embed with <Diagram name="…" />: the figure's
// caption (title) and its text alternative (description). The description is
// also what agents get in /docs/<slug>.md, so it must carry the whole point of
// the picture, not just name it.
export const DIAGRAM_META = {
  "security-layers": {
    title: "Six layers between the model and the world",
    description:
      "A stack of six layers, outermost first. Identity decides who the agent acts as. Authorization checks every action against the permission graph. Plans and gates pause high-impact actions for a human. Tool containment limits what a tool can touch. Data and output controls govern what leaves the session. Audit records every decision in a tamper-evident log. The model sits outside the stack: it can only propose.",
  },
  "security-identity-resolution": {
    title: "From session to tool: one named credential",
    description:
      "Four steps, left to right. A session starts with its class's identityMode; the four modes resolve to two, agent or userPassthrough, and for ask and dynamic a human picks which. The token broker then resolves only the named credentials the tool declares, from that identity. The tool, a sandbox exec or an MCP server, receives them as an environment variable or an HTTP header. Below, the contrast: what OAP does not do is hand every secret to the process environment. No process gets the whole keyring; each tool gets only the credentials it names.",
  },
  "security-authz-graph": {
    title: "One check per call, against one graph",
    description:
      "Top, a few relationships in the SpiceDB graph: user alice, the requester, can interact with an agent session, and user bob is an owner of the repository acme/api. A dashed edge shows the slot grant bob's approval writes on the repository, pointing at the session, so the session's members, alice included, pass that check afterward. Bottom, one tool call: a git push to acme/api becomes a SpiceDB check of the write permission on repo:acme/api for user alice. If the graph says yes, the call runs. Under the default enforcing mode, if it says no or the check errors, the call does not run; bob, as an owner of the repository, may approve it, and otherwise it is refused.",
  },
  "security-plan-approval": {
    title: "A plan approved once, for the repository it named",
    description:
      "Top, left to right: the agent proposes a plan of phases, each naming the permissions it needs and the repository it will touch. The plan is frozen and identified by a digest of its authority, not its wording. One of the session's approvers approves it; the plan card goes to the session's approvers, not to the repository's owners. The approval writes a slot grant for repo X that points at this session and expires. Below, later calls are held to the frozen plan: each call must be within the active phase's permissions and allowed on the repository it names. A call on repo X runs with no new prompt. A call with the same permission on repo Y finds no grant there and stops for a person again, unless the requester already holds that permission on Y in their own right, which never counts for an external action. Re-wording the plan keeps its digest; adding a permission, a repository or a larger budget is priced again and, unless it is a read-only phase within the auto-approve budget, asks again.",
  },
  "security-tool-pod": {
    title: "Where each check sits on a tool call",
    description:
      "Left to right, one sandbox tool call. The model proposes a call. Inside the runner pod it passes the pre-call gates: the circuit breaker, content inspection of the arguments when a settings tier enables it, the plan gate and the authorization check. The operator then validates the call against the toolspec and sends it to the sandbox pod as an argv array, never a shell string. The sandbox pod runs the tool as a non-root user, with a read-only root filesystem and no Kubernetes API token. Anything the tool sends out leaves through the sandbox's NetworkPolicy, which allows nothing in mode none, or DNS plus ports 443 and 80 in mode allowlist. The result comes back into the runner pod, where a configured content guard inspects it, and is wrapped in a marker with a fresh random nonce before the model reads it. MCP and sidecar tools skip the operator and the sandbox: the runner validates their JSON arguments and calls the server directly.",
  },
} as const satisfies Record<string, { title: string; description: string }>;

export type DiagramName = keyof typeof DIAGRAM_META;
