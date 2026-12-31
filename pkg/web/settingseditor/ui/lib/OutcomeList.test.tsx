import "@testing-library/jest-dom/vitest";
import { render, screen, cleanup } from "@testing-library/react";
import { describe, expect, it, afterEach } from "vitest";
import { OutcomeList } from "./OutcomeList";

afterEach(cleanup);

describe("OutcomeList", () => {
  it.each([
    ["model", "Model:"],
    ["password", "Password:"],
    ["ngrok", "ngrok:"],
    ["healthNotifications", "Health notifications:"],
    ["installSources", "Install links:"],
  ])("labels the %s field group as %s, never the raw wire key", (field, label) => {
    render(<OutcomeList outcomes={[{ field, outcome: "applied" }]} />);
    expect(screen.getByText(label)).toBeInTheDocument();
  });

  it("falls back to the raw key for a field group it does not know", () => {
    render(<OutcomeList outcomes={[{ field: "somethingNew", outcome: "applied" }]} />);
    expect(screen.getByText("somethingNew:")).toBeInTheDocument();
  });
});
