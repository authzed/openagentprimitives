// Every diagram a guide can embed with <Diagram name="…" />: the figure's
// caption (title) and its text alternative (description). The description is
// also what agents get in /docs/<slug>.md, so it must carry the whole point of
// the picture, not just name it.
export const DIAGRAM_META = {
  "security-layers": {
    title: "Six layers between the model and the world",
    description:
      "A stack of six layers, outermost first. Identity decides whose credentials a session uses, and gives each tool only the ones it names. Authorization checks each tool call that reaches a resource against the permission graph. Plans and gates decide when a person is asked: an external call needs an approval, and with the plan gate on, calls are held to a plan someone approved. Tool containment limits what a tool can run and reach. Data and output controls keep memory reads inside the session's scopes and render artifacts with their scripts disabled. Audit and response keep a signed, append-only record that shows tampering, and revoke a credential, tool or session while it runs. The model sits outside the stack: it can only propose.",
  },
  "security-tool-call": {
    title: "One tool call, the main checkpoints",
    description:
      "One tool call and its main checkpoints, in the order the runner checks it. The model proposes a call. For an MCP tool the runner checks the call against the server's spec, a call whose origin was revoked is refused, and the circuit breaker refuses a tool or server that keeps failing. If a settings tier configures content guards, they inspect the arguments. A sandbox call whose subcommand the toolspec excludes is then refused. If the class turns the plan gate on, it refuses a call outside the approved phase or asks a person. The authorization check asks SpiceDB whether the subject holds the tool's permission on the resource; by default an error counts as a no, and a denial can ask a person to approve. For a CLI tool, the operator then validates the arguments against the toolspec. The tool runs, in a sandbox pod as an argv array with only the credentials it names, or as a call to its MCP server. Configured content guards inspect the result. The result is wrapped in a marker with a fresh nonce, so the model reads it as data, and the call and its result are kept in the session's signed transcript. A refusal at any check before the tool runs comes back to the model as an error, and nothing ran. Most meta tools, those whose permission is stateless or passthrough such as respond_to_user and update_plan, skip these checks; configured content guards still inspect them, and their results are marked as data too. Two opt-in gates, the trifecta gate and session scope, also run in this pipeline and are not drawn.",
  },
  "security-identity-resolution": {
    title: "From session to tool: one named credential",
    description:
      "Four steps, left to right. A session starts with its class's identityMode; the four modes resolve to two, agent or userPassthrough, and for ask and dynamic a human picks which. The token broker then resolves only the named credentials the tool declares, from that identity. The tool, a sandbox exec or an MCP server, receives them as an environment variable or an HTTP header. Below, the contrast: what OAP does not do is hand every secret to the process environment. No process gets the whole keyring; each tool gets only the credentials it names.",
  },
  "security-authz-graph": {
    title: "A check per call that reaches a resource",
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
  "security-audit-chain": {
    title: "A signed chain, checked against witnessed keys",
    description:
      "Top, three entries from one publisher in one session's scope, left to right: seq 1, seq 2 and seq 3. Each carries its sequence number, a prevHash that is the digest of the entry before it (none for seq 1), its content and header, and an Ed25519 signature over all of that, so each entry points back at the one before. Bottom left, the trust roots: the session's public key on AgentSession.status, the platform components' public keys in a ConfigMap, and the chain heads the operator writes to status when the session completes. Bottom right, oap audit verify reads the stored entries and the trust roots and names what each kind of tampering looks like: an edited entry fails its signature, an entry from an unregistered key is an unknown key, a deleted entry leaves a gap, two entries at one sequence number are a fork, and a tail cut after completion falls short of the recorded head. The session, channelsd, authzd and the operator each keep their own chain.",
  },
} as const satisfies Record<string, { title: string; description: string }>;

export type DiagramName = keyof typeof DIAGRAM_META;
