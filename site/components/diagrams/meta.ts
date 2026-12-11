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
} as const satisfies Record<string, { title: string; description: string }>;

export type DiagramName = keyof typeof DIAGRAM_META;
