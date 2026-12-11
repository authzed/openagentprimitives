import { describe, expect, it } from "vitest";
import { checkDiagramRefs } from "./diagrams";

const known = new Set(["security-layers"]);

describe("checkDiagramRefs", () => {
  it.each([
    [
      "a known name: nothing reported",
      '<Diagram name="security-layers" />',
      [],
    ],
    ["an unknown name: reported by name", '<Diagram name="nope" />', ["nope"]],
    ["no name attribute: reported as <missing>", "<Diagram />", ["<missing>"]],
    [
      "two references, one unknown: only the unknown",
      '<Diagram name="security-layers" />\n\n<Diagram name="typo" />',
      ["typo"],
    ],
  ])("%s", (_, src, want) => {
    expect(checkDiagramRefs(src, known)).toEqual(want);
  });
});
