// Finds <Diagram name="…" /> references in a guide's source that name no
// diagram, or are malformed, and returns one message per problem. An unknown
// name renders nothing, so a typo would otherwise ship as a silent gap in the
// page; `pnpm check` fails on it instead.
const DIAGRAM_TAG = /<Diagram\b([^>]*)>/g;
const NAME_ATTR = /\bname="([^"]*)"/;

export function checkDiagramRefs(
  src: string,
  known: ReadonlySet<string>,
): string[] {
  const bad: string[] = [];
  for (const [, attrs] of src.matchAll(DIAGRAM_TAG)) {
    // lib/markdown.ts only rewrites the self-closing form; anything else
    // would leak JSX into the agent-facing Markdown.
    if (!attrs.trimEnd().endsWith("/")) {
      bad.push("<Diagram> must be self-closing");
      continue;
    }
    const name = NAME_ATTR.exec(attrs)?.[1];
    if (name === undefined) bad.push('<Diagram> needs a name="…" attribute');
    else if (!known.has(name)) bad.push(`unknown diagram "${name}"`);
  }
  return bad;
}
