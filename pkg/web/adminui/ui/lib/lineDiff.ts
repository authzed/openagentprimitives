// lineDiff is a small in-house line diff for the Documents page: it answers
// "what changed between two revisions of a document" without a dependency.
export type DiffLine = { kind: "same" | "added" | "removed"; text: string };

// MAX_LCS_CELLS bounds the LCS table (after the common head and tail are
// trimmed). A document is capped at 256 KiB, so a pathological pair of
// documents can have tens of thousands of lines each; past this bound the diff
// stops looking for common lines and reports the middle as removed then added.
// That is a coarser diff, never a wrong one.
export const MAX_LCS_CELLS = 4_000_000;

function toLines(text: string): string[] {
  if (text === "") return [];
  // One trailing newline ends the last line; it does not start another.
  return text.replace(/\r?\n$/, "").split(/\r?\n/);
}

// lineDiff returns the lines of `after` and `before` in document order, each
// tagged same, added (only in after) or removed (only in before).
export function lineDiff(before: string, after: string): DiffLine[] {
  const a = toLines(before);
  const b = toLines(after);

  let head = 0;
  while (head < a.length && head < b.length && a[head] === b[head]) head++;
  let tail = 0;
  while (tail < a.length - head && tail < b.length - head && a[a.length - 1 - tail] === b[b.length - 1 - tail]) tail++;

  const midA = a.slice(head, a.length - tail);
  const midB = b.slice(head, b.length - tail);

  // Built with loops, never `push(...big)`: a spread passes every element as a
  // call argument, which overflows the stack at the sizes this guards against.
  const out: DiffLine[] = [];
  for (let i = 0; i < head; i++) out.push({ kind: "same", text: a[i] });
  diffMiddle(out, midA, midB);
  for (let i = a.length - tail; i < a.length; i++) out.push({ kind: "same", text: a[i] });
  return out;
}

function pushRemovedThenAdded(out: DiffLine[], a: string[], b: string[]): void {
  for (const text of a) out.push({ kind: "removed", text });
  for (const text of b) out.push({ kind: "added", text });
}

function diffMiddle(out: DiffLine[], a: string[], b: string[]): void {
  if (a.length === 0 || b.length === 0 || (a.length + 1) * (b.length + 1) > MAX_LCS_CELLS) {
    pushRemovedThenAdded(out, a, b);
    return;
  }

  // lcs[i][j] is the LCS length of a[i:] and b[j:], flattened.
  const w = b.length + 1;
  const lcs = new Uint32Array((a.length + 1) * w);
  for (let i = a.length - 1; i >= 0; i--) {
    for (let j = b.length - 1; j >= 0; j--) {
      lcs[i * w + j] =
        a[i] === b[j] ? lcs[(i + 1) * w + j + 1] + 1 : Math.max(lcs[(i + 1) * w + j], lcs[i * w + j + 1]);
    }
  }

  let i = 0;
  let j = 0;
  while (i < a.length && j < b.length) {
    if (a[i] === b[j]) {
      out.push({ kind: "same", text: a[i] });
      i++;
      j++;
    } else if (lcs[(i + 1) * w + j] >= lcs[i * w + j + 1]) {
      out.push({ kind: "removed", text: a[i++] });
    } else {
      out.push({ kind: "added", text: b[j++] });
    }
  }
  while (i < a.length) out.push({ kind: "removed", text: a[i++] });
  while (j < b.length) out.push({ kind: "added", text: b[j++] });
}

// DiffRow is one row of the diff view: a diff line, or a stand-in for a run of
// unchanged lines left out between hunks.
export type DiffRow = DiffLine | { kind: "gap"; count: number };

// MAX_DIFF_ROWS bounds what the diff view puts in the DOM. A 256 KiB document
// can be ~130k lines, and a revision that rewrites it diffs to ~260k; that many
// rows hangs the page. 1000 rows is far more than a person reads in a diff, and
// the revision's full text stays available in the text view below it.
export const MAX_DIFF_ROWS = 1000;

// DIFF_CONTEXT is how many unchanged lines are kept around each change.
export const DIFF_CONTEXT = 3;

// viewDiff turns a full diff into the rows to show: changed lines with a few
// lines of context, runs of other unchanged lines collapsed to one gap row, and
// at most `maxRows` rows. `truncated` says rows were dropped from the end for
// that cap (collapsed unchanged lines do not count as truncation).
export function viewDiff(
  lines: DiffLine[],
  maxRows: number = MAX_DIFF_ROWS,
  context: number = DIFF_CONTEXT,
): { rows: DiffRow[]; truncated: boolean } {
  // keep[i] is true for a changed line and the `context` lines either side.
  const keep = new Uint8Array(lines.length);
  let lastChange = -Infinity;
  for (let i = 0; i < lines.length; i++) {
    if (lines[i].kind !== "same") {
      for (let k = Math.max(0, i - context, lastChange + 1); k <= i; k++) keep[k] = 1;
      lastChange = i;
    } else if (i - lastChange <= context) {
      keep[i] = 1;
    }
  }

  const rows: DiffRow[] = [];
  let gap = 0;
  for (let i = 0; i < lines.length; i++) {
    if (!keep[i]) {
      gap++;
      continue;
    }
    if (gap > 0) {
      if (rows.length >= maxRows) return { rows, truncated: true };
      rows.push({ kind: "gap", count: gap });
      gap = 0;
    }
    if (rows.length >= maxRows) return { rows, truncated: true };
    rows.push(lines[i]);
  }
  if (gap > 0) {
    if (rows.length >= maxRows) return { rows, truncated: true };
    rows.push({ kind: "gap", count: gap });
  }
  return { rows, truncated: false };
}
