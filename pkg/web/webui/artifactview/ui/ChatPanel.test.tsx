import * as React from "react";
import { afterEach, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { ChatPanel } from "./ChatPanel";

afterEach(cleanup);

// The artifact view's compose box carries OpenAI's "Using ChatGPT plan"
// disclosure (https://developers.openai.com/siwc/ui-ux-guidelines) when the
// session uses the viewer's plan, and only where there is a composer at all.
it("shows the plan indicator above the composer for a plan session", () => {
  render(<ChatPanel messages={[]} canCompose chatgptPlan onSend={vi.fn()} />);
  expect(screen.getByTestId("chatgpt-plan-indicator").textContent).toContain("Using ChatGPT plan");
  expect(screen.getByRole("link", { name: "Manage usage" }).getAttribute("href")).toBe("https://chatgpt.com/settings/usage");
});

it("shows no indicator without a composer, or for a non-plan session", () => {
  const { rerender } = render(<ChatPanel messages={[]} canCompose={false} chatgptPlan onSend={vi.fn()} />);
  expect(screen.queryByTestId("chatgpt-plan-indicator")).toBeNull();
  rerender(<ChatPanel messages={[]} canCompose onSend={vi.fn()} />);
  expect(screen.queryByTestId("chatgpt-plan-indicator")).toBeNull();
});
