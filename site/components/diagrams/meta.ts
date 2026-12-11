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
} as const satisfies Record<string, { title: string; description: string }>;

export type DiagramName = keyof typeof DIAGRAM_META;
