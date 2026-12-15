import * as React from "react";
import { render, screen, waitFor, fireEvent, cleanup } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { ChatGPTAccount } from "./ChatGPTAccount";

afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

it("signs in, lists account models and clears the selected account on sign-out", async () => {
  let signedIn = false;
  const fetcher = vi.fn(async (input: string, init?: RequestInit) => {
    let value: unknown;
    if (input === "/accounts/login") {
      expect(JSON.parse(String(init?.body))).toEqual({ account: "" });
      signedIn = true; value = { account: "oaiapp_test" };
    } else if (input === "/accounts/logout") {
      expect(JSON.parse(String(init?.body))).toEqual({ account: "oaiapp_test" });
      signedIn = false; value = { status: "signed out" };
    } else if (input.startsWith("/accounts/models")) {
      expect(input).toContain("account=oaiapp_test");
      value = [{ slug: "available-model", display_name: "Available model" }];
    } else value = signedIn ? [{ id: "oaiapp_test", label: "person@example.test", signedIn, planNoticeAcknowledged: true }] : [];
    return new Response(JSON.stringify(value), { status: 200 });
  });
  vi.stubGlobal("fetch", fetcher);
  function Fixture() {
    const [account, setAccount] = React.useState(""); const [model, setModel] = React.useState("");
    return <ChatGPTAccount account={account} onAccount={setAccount} model={model} onModel={setModel} />;
  }
  render(<Fixture />);
  fireEvent.click(screen.getByText("Continue with ChatGPT"));
  await waitFor(() => expect(screen.getByRole("option", { name: "Available model" })).toBeTruthy());
  expect((screen.getByLabelText("ChatGPT account") as HTMLSelectElement).value).toBe("oaiapp_test");
  fireEvent.change(screen.getByLabelText("Available model"), { target: { value: "available-model" } });
  fireEvent.click(screen.getByText("Sign out of selected account"));
  await waitFor(() => expect((screen.getByLabelText("ChatGPT account") as HTMLSelectElement).value).toBe(""));
  expect((screen.getByLabelText("Available model") as HTMLSelectElement).value).toBe("");
});

it("shows declined sign-in without selecting an account", async () => {
  const select = vi.fn();
  vi.stubGlobal("fetch", vi.fn(async (path: string) => new Response(
    path === "/accounts" ? "[]" : "Sign-in was declined", { status: path === "/accounts" ? 200 : 502 },
  )));
  render(<ChatGPTAccount account="" onAccount={select} model="" onModel={vi.fn()} />);
  fireEvent.click(screen.getByText("Continue with ChatGPT"));
  await waitFor(() => expect(screen.getByText("Sign-in was declined")).toBeTruthy());
  expect(select).not.toHaveBeenCalled();
});

it("reloads the account list and keeps the error visible when sign-out partly fails", async () => {
  let accountListFetches = 0;
  const onModel = vi.fn();
  vi.stubGlobal("fetch", vi.fn(async (path: string) => {
    if (path === "/accounts") {
      accountListFetches++;
      return new Response(JSON.stringify([{ id: "oaiapp_test", label: "person@example.test", signedIn: accountListFetches === 1 }]), { status: 200 });
    }
    if (path.startsWith("/accounts/models")) return new Response("[]", { status: 200 });
    return new Response("signed out locally; remote revocation unconfirmed", { status: 502 });
  }));
  render(<ChatGPTAccount account="oaiapp_test" onAccount={vi.fn()} model="m" onModel={onModel} />);
  await waitFor(() => expect(accountListFetches).toBe(1));
  fireEvent.click(screen.getByText("Sign out of selected account"));
  await waitFor(() => expect(screen.getByText("signed out locally; remote revocation unconfirmed")).toBeTruthy());
  await waitFor(() => expect(accountListFetches).toBe(2));
  expect(onModel).toHaveBeenCalledWith("");
  await waitFor(() => expect(screen.getByRole("option", { name: "person@example.test (signed out)" })).toBeTruthy());
});

it("shows the first-sign-in plan welcome once and records Got it durably", async () => {
  let acknowledged = false;
  const posts: string[] = [];
  vi.stubGlobal("fetch", vi.fn(async (path: string, init?: RequestInit) => {
    if (init?.method === "POST") posts.push(path);
    if (path === "/accounts/acknowledge-plan") {
      expect(JSON.parse(String(init?.body))).toEqual({ account: "oaiapp_test" });
      acknowledged = true;
      return new Response(JSON.stringify({ status: "acknowledged" }), { status: 200 });
    }
    if (path.startsWith("/accounts/models")) return new Response("[]", { status: 200 });
    return new Response(JSON.stringify([{ id: "oaiapp_test", label: "person@example.test", signedIn: true, planNoticeAcknowledged: acknowledged }]), { status: 200 });
  }));
  render(<ChatGPTAccount account="oaiapp_test" onAccount={vi.fn()} model="" onModel={vi.fn()} />);
  await waitFor(() => expect(screen.getByText("You’re using your ChatGPT plan")).toBeTruthy());
  expect(screen.getByText("Eligible usage in this app uses your ChatGPT plan. Manage usage in your ChatGPT settings.")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "Got it" }));
  await waitFor(() => expect(screen.queryByText("You’re using your ChatGPT plan")).toBeNull());
  expect(posts).toEqual(["/accounts/acknowledge-plan"]);
  expect(acknowledged).toBe(true);
});

it("does not show the plan welcome for an account that already dismissed it, or one signed out", async () => {
  vi.stubGlobal("fetch", vi.fn(async (path: string) => {
    if (path.startsWith("/accounts/models")) return new Response("[]", { status: 200 });
    return new Response(JSON.stringify([
      { id: "seen", label: "a", signedIn: true, planNoticeAcknowledged: true },
      { id: "out", label: "b", signedIn: false, planNoticeAcknowledged: false },
    ]), { status: 200 });
  }));
  const { rerender } = render(<ChatGPTAccount account="seen" onAccount={vi.fn()} model="" onModel={vi.fn()} />);
  await waitFor(() => expect(screen.getByRole("option", { name: "a" })).toBeTruthy());
  expect(screen.queryByText("You’re using your ChatGPT plan")).toBeNull();
  rerender(<ChatGPTAccount account="out" onAccount={vi.fn()} model="" onModel={vi.fn()} />);
  expect(screen.queryByText("You’re using your ChatGPT plan")).toBeNull();
});

it("renders the approved sign-in button and the Using ChatGPT plan indicator", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => new Response("[]", { status: 200 })));
  render(<ChatGPTAccount account="" onAccount={vi.fn()} model="" onModel={vi.fn()} />);
  const button = screen.getByRole("button", { name: "Continue with ChatGPT" });
  expect(button.hasAttribute("data-oai-siwc-button")).toBe(true);
  expect(button.querySelector("svg")).toBeTruthy();
  const indicator = screen.getByTestId("chatgpt-plan-indicator");
  expect(indicator.textContent).toContain("Using ChatGPT plan");
  const link = screen.getByRole("link", { name: "Manage usage" });
  expect(link.getAttribute("href")).toBe("https://chatgpt.com/settings/usage");
  expect(link.getAttribute("target")).toBe("_blank");
});
