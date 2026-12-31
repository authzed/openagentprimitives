import { describe, expect, it } from "vitest";
import { lineDiff, viewDiff, MAX_LCS_CELLS } from "./lineDiff";

describe("lineDiff", () => {
  it("marks a changed line as removed then added", () => {
    expect(lineDiff("a\nb\nc", "a\nB\nc")).toEqual([
      { kind: "same", text: "a" },
      { kind: "removed", text: "b" },
      { kind: "added", text: "B" },
      { kind: "same", text: "c" },
    ]);
  });

  it("treats every line as added against an empty before", () => {
    expect(lineDiff("", "a\nb")).toEqual([
      { kind: "added", text: "a" },
      { kind: "added", text: "b" },
    ]);
  });

  it("treats every line as removed against an empty after", () => {
    expect(lineDiff("a\nb", "")).toEqual([
      { kind: "removed", text: "a" },
      { kind: "removed", text: "b" },
    ]);
  });

  it("reports identical text as all same", () => {
    expect(lineDiff("a", "a")).toEqual([{ kind: "same", text: "a" }]);
  });

  it("finds common lines between insertions and deletions", () => {
    expect(lineDiff("a\nb\nc\nd", "a\nx\nc\ny\nd")).toEqual([
      { kind: "same", text: "a" },
      { kind: "removed", text: "b" },
      { kind: "added", text: "x" },
      { kind: "same", text: "c" },
      { kind: "added", text: "y" },
      { kind: "same", text: "d" },
    ]);
  });

  it("ignores a single trailing newline and CRLF line endings", () => {
    expect(lineDiff("a\r\nb\n", "a\nb")).toEqual([
      { kind: "same", text: "a" },
      { kind: "same", text: "b" },
    ]);
  });

  it("falls back to removed-then-added past the size bound, without hanging", () => {
    // Alternating lines share no common head or tail, so the middle is the
    // whole input and exceeds MAX_LCS_CELLS.
    const n = Math.ceil(Math.sqrt(MAX_LCS_CELLS)) + 10;
    const before = Array.from({ length: n }, (_, i) => `x${i}`);
    const after = Array.from({ length: n }, (_, i) => (i === 0 ? "first" : i === n - 1 ? "last" : `x${i}`));
    const d = lineDiff(before.join("\n"), after.join("\n"));
    // Common head/tail are empty (first and last differ), so the fallback ran:
    // every before line removed, then every after line added, even though
    // x1..x(n-2) are shared.
    expect(d.filter((l) => l.kind === "same")).toEqual([]);
    expect(d.slice(0, n).every((l) => l.kind === "removed")).toBe(true);
    expect(d.slice(n).every((l) => l.kind === "added")).toBe(true);
    expect(d).toHaveLength(2 * n);
  });

  it("handles two unrelated documents at the 256 KiB cap in very short lines", () => {
    // "x\n" is 2 bytes, so a 256 KiB document is about 131k lines. The result
    // holds both sides' lines (about 262k elements): building it must not
    // spread them into a call, which overflows the stack at this size.
    const lines = 131072;
    const before = Array(lines).fill("a").join("\n");
    const after = Array(lines).fill("b").join("\n");
    expect(before.length).toBeLessThanOrEqual(262144);
    const d = lineDiff(before, after);
    expect(d.filter((l) => l.kind === "removed")).toHaveLength(lines);
    expect(d.filter((l) => l.kind === "added")).toHaveLength(lines);
    expect(d.filter((l) => l.kind === "same")).toHaveLength(0);
  });

  it("keeps a very long common head and tail around a changed middle", () => {
    const lines = 131072;
    const common = Array(lines / 2).fill("c");
    const d = lineDiff([...common, "old", ...common].join("\n"), [...common, "new", ...common].join("\n"));
    expect(d.filter((l) => l.kind === "same")).toHaveLength(lines);
    expect(d.filter((l) => l.kind !== "same").map((l) => l.text)).toEqual(["old", "new"]);
  });
});

describe("viewDiff", () => {
  const same = (t: string) => ({ kind: "same" as const, text: t });
  const added = (t: string) => ({ kind: "added" as const, text: t });

  it("keeps changes with context and collapses the rest into gap rows", () => {
    const lines = [...Array.from({ length: 10 }, (_, i) => same(`a${i}`)), added("x"), ...Array.from({ length: 10 }, (_, i) => same(`b${i}`))];
    const { rows, truncated } = viewDiff(lines, 100, 2);
    expect(truncated).toBe(false);
    expect(rows.map((r) => r.kind)).toEqual(["gap", "same", "same", "added", "same", "same", "gap"]);
    expect(rows[0]).toEqual({ kind: "gap", count: 8 });
    expect(rows[6]).toEqual({ kind: "gap", count: 8 });
  });

  it("merges the context of nearby changes without a gap", () => {
    const { rows } = viewDiff([added("x"), same("m"), added("y")], 100, 3);
    expect(rows.map((r) => r.kind)).toEqual(["added", "same", "added"]);
  });

  it("caps the rows and reports truncation", () => {
    const lines = Array.from({ length: 50 }, (_, i) => added(`n${i}`));
    const { rows, truncated } = viewDiff(lines, 10);
    expect(rows).toHaveLength(10);
    expect(truncated).toBe(true);
    expect(viewDiff(lines.slice(0, 10), 10).truncated).toBe(false);
  });

  it("copes with a ~260k-line diff", () => {
    const d = lineDiff(Array(131072).fill("a").join("\n"), Array(131072).fill("b").join("\n"));
    const { rows, truncated } = viewDiff(d);
    expect(rows).toHaveLength(1000);
    expect(truncated).toBe(true);
  });
});
