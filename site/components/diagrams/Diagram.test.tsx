// @vitest-environment jsdom
import { render, screen } from "@testing-library/react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { Diagram, SVGS } from "./Diagram";
import { DIAGRAM_META } from "./meta";

describe("Diagram", () => {
  it("renders role=img named by its caption and described by its description", () => {
    const { title, description } = DIAGRAM_META["security-layers"];
    const { container } = render(<Diagram name="security-layers" />);
    const img = screen.getByRole("img");
    expect(img.hasAttribute("aria-label")).toBe(false);
    const byId = (attr: string) =>
      document.getElementById(img.getAttribute(attr) ?? "")?.textContent;
    expect(byId("aria-labelledby")).toBe(title);
    expect(byId("aria-describedby")).toBe(description);
    expect(screen.getByRole("img", { name: title, description })).toBe(img);
    expect(container.querySelector("figcaption")?.textContent).toBe(title);
  });

  it("two diagrams on one page get distinct ids", () => {
    render(
      <>
        <Diagram name="security-layers" />
        <Diagram name="security-tool-call" />
      </>,
    );
    const ids = screen
      .getAllByRole("img")
      .flatMap((img) => [
        img.getAttribute("aria-labelledby"),
        img.getAttribute("aria-describedby"),
      ]);
    expect(ids.every(Boolean)).toBe(true);
    expect(new Set(ids).size).toBe(4);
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
