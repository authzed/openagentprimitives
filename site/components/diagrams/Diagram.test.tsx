// @vitest-environment jsdom
import { render, screen } from "@testing-library/react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { Diagram, SVGS } from "./Diagram";
import { DIAGRAM_META } from "./meta";

describe("Diagram", () => {
  it("renders role=img with the description as its label", () => {
    const { container } = render(<Diagram name="security-layers" />);
    const img = screen.getByRole("img");
    expect(img.getAttribute("aria-label")).toBe(
      DIAGRAM_META["security-layers"].description,
    );
    expect(container.querySelector("figcaption")?.textContent).toBe(
      DIAGRAM_META["security-layers"].title,
    );
  });

  it("unknown name renders nothing", () => {
    const { container } = render(<Diagram name="nope" />);
    expect(container.innerHTML).toBe("");
  });

  const entries = Object.entries(SVGS);

  it.each(entries)("diagram SVGs contain no literal colors: %s", (_, Svg) => {
    const html = renderToStaticMarkup(<Svg />);
    expect(html).not.toMatch(
      /#[0-9a-fA-F]{3,8}\b|rgba?\(|\b(fill|stroke)="(?!none|url\()[a-z]/,
    );
  });

  it.each(entries)(
    "every diagram has a viewBox and no width/height attributes: %s",
    (_, Svg) => {
      const html = renderToStaticMarkup(<Svg />);
      const root = /^<svg\b[^>]*>/.exec(html)?.[0] ?? "";
      expect(root).toMatch(/viewBox="/);
      expect(root).not.toMatch(/\s(width|height)=/);
    },
  );
});
