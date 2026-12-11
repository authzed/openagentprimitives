// Finds <Diagram name="…" /> references in a guide's source that name no
// diagram. An unknown name renders nothing, so a typo would otherwise ship as
// a silent gap in the page; `pnpm check` fails on it instead.
const DIAGRAM_TAG = /<Diagram\b([^>]*?)\/?>/g;
const NAME_ATTR = /\bname="([^"]*)"/;

export function checkDiagramRefs(
  src: string,
  known: ReadonlySet<string>,
): string[] {
  const bad: string[] = [];
  for (const [, attrs] of src.matchAll(DIAGRAM_TAG)) {
    const name = NAME_ATTR.exec(attrs)?.[1];
    if (name === undefined) bad.push("<missing>");
    else if (!known.has(name)) bad.push(name);
  }
  return bad;
}
