import * as React from "react";
import { describe, it, expect, vi, afterEach } from "vitest";
import { render, cleanup, act, fireEvent } from "@testing-library/react";

import { SessionView, placeWidget, type SessionViewProps } from "./SessionView";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

// SessionView opens a real WebSocket (its own local useLiveSocket, not a
// separately-mockable module) — jsdom has no WebSocket global, so `new
// WebSocket(...)` throws synchronously and is caught (see useLiveSocket's
// try/catch -> onDrop), leaving the socket "reconnecting" forever. That never
// touches the postMessage bridge under test here, which is a fully separate
// `window.addEventListener("message", ...)` effect.
const baseProps: SessionViewProps = {
  ns: "default",
  name: "sess-1",
  sandboxOrigin: "https://sandbox.example",
  activeWidgets: [{ artifactId: "w1", hostUrl: "https://sandbox.example/mcpui-host?ct=tok-w1" }],
};

// dispatchWidgetMessage simulates a message arriving from a widget's outer
// /mcpui-host iframe (or an impostor) — the exact postMessage shape
// McpUiHost.tsx's logUIAction sends up.
function dispatchWidgetMessage(data: unknown, origin: string, source: Window | null) {
  window.dispatchEvent(new MessageEvent("message", { data, origin, source }));
}

function mountedIframe(container: HTMLElement): HTMLIFrameElement {
  const iframe = container.querySelector("iframe");
  if (!iframe) throw new Error("expected a mounted widget iframe");
  return iframe as HTMLIFrameElement;
}

describe("SessionView – widget action bridge: valid origin+source+tag -> POST /interact", () => {
  it("POSTs mcp_ui_action to /session/{ns}/{name}/interact, flattened, with no artifactId", async () => {
    const fetchMock = vi.fn().mockResolvedValue({ ok: true, status: 200, json: async () => ({}) });
    vi.stubGlobal("fetch", fetchMock);

    const { container } = render(<SessionView {...baseProps} />);
    const iframe = mountedIframe(container);

    await act(async () => {
      dispatchWidgetMessage(
        { ap: "mcpui", cmd: "action", result: { type: "tool", payload: { toolName: "refresh_data", params: { id: 1 } } } },
        "https://sandbox.example",
        iframe.contentWindow,
      );
      await Promise.resolve();
    });

    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, opts] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url).toBe("/session/default/sess-1/interact");
    expect(opts.method).toBe("POST");
    expect(opts.credentials).toBe("same-origin");
    const body = JSON.parse(opts.body as string);
    expect(body).toEqual({
      kind: "mcp_ui_action",
      payload: { type: "tool", toolName: "refresh_data", params: { id: 1 } },
    });
    expect(body.artifactId).toBeUndefined();
  });

  it("surfaces a non-2xx response visibly rather than swallowing it", async () => {
    const fetchMock = vi.fn().mockResolvedValue({ ok: false, status: 403, json: async () => ({ error: "not permitted" }) });
    vi.stubGlobal("fetch", fetchMock);

    const { container, findByText } = render(<SessionView {...baseProps} />);
    const iframe = mountedIframe(container);

    await act(async () => {
      dispatchWidgetMessage(
        { ap: "mcpui", cmd: "action", result: { type: "notify", payload: { message: "hi" } } },
        "https://sandbox.example",
        iframe.contentWindow,
      );
      await Promise.resolve();
    });

    expect(await findByText("not permitted")).toBeTruthy();
  });
});

describe("SessionView – widget action bridge: security assertions have teeth (NO fetch on failure)", () => {
  it("does NOT fetch when the message origin is not this session's sandbox origin", async () => {
    const fetchMock = vi.fn();
    vi.stubGlobal("fetch", fetchMock);
    const { container } = render(<SessionView {...baseProps} />);
    const iframe = mountedIframe(container);

    act(() => {
      dispatchWidgetMessage(
        { ap: "mcpui", cmd: "action", result: { type: "notify", payload: { message: "hi" } } },
        "https://evil.example",
        iframe.contentWindow,
      );
    });

    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("does NOT fetch when the message source is not a currently-mounted widget iframe", async () => {
    const fetchMock = vi.fn();
    vi.stubGlobal("fetch", fetchMock);
    render(<SessionView {...baseProps} />);

    act(() => {
      // The correct origin and tag, but the source is the top window itself
      // (or any other frame) — never a mounted widget's contentWindow.
      dispatchWidgetMessage(
        { ap: "mcpui", cmd: "action", result: { type: "notify", payload: { message: "hi" } } },
        "https://sandbox.example",
        window,
      );
    });

    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("does NOT fetch when the message tag isn't exactly {ap:'mcpui', cmd:'action'} with a result", async () => {
    const fetchMock = vi.fn();
    vi.stubGlobal("fetch", fetchMock);
    const { container } = render(<SessionView {...baseProps} />);
    const iframe = mountedIframe(container);

    act(() => {
      dispatchWidgetMessage({ ap: "other", cmd: "action", result: { type: "notify", payload: {} } }, "https://sandbox.example", iframe.contentWindow);
      dispatchWidgetMessage({ ap: "mcpui", cmd: "other", result: { type: "notify", payload: {} } }, "https://sandbox.example", iframe.contentWindow);
      dispatchWidgetMessage({ ap: "mcpui", cmd: "action" }, "https://sandbox.example", iframe.contentWindow);
      dispatchWidgetMessage({ ap: "annot", cmd: "send", bundle: {} }, "https://sandbox.example", iframe.contentWindow);
    });

    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("does NOT fetch once a widget's frame unmounts (its source is no longer in the mounted map)", async () => {
    const fetchMock = vi.fn();
    vi.stubGlobal("fetch", fetchMock);
    const { container, unmount } = render(<SessionView {...baseProps} />);
    const iframe = mountedIframe(container);
    const source = iframe.contentWindow;

    unmount();

    act(() => {
      dispatchWidgetMessage({ ap: "mcpui", cmd: "action", result: { type: "notify", payload: { message: "hi" } } }, "https://sandbox.example", source);
    });

    expect(fetchMock).not.toHaveBeenCalled();
  });
});

// jsonResponse builds a minimal fetch Response stub for these tests — only
// the members the listener under test actually calls (ok, status, json()).
function jsonResponse(status: number, body: unknown): { ok: boolean; status: number; json: () => Promise<unknown> } {
  return { ok: status >= 200 && status < 300, status, json: async () => body };
}

describe("SessionView – appToolCall bridge: correlated /app-tool-call round-trip + response mapping + reply-down", () => {
  it("POSTs {toolName,args} from d.result.payload to /app-tool-call, then replies appToolCallReply with the mapped ok result", async () => {
    const fetchMock = vi.fn().mockImplementation((url: string) => {
      if (url === "/session/default/sess-1/app-tool-call") {
        return Promise.resolve(jsonResponse(200, { status: "ok", result: "42 widgets refreshed", isError: false }));
      }
      throw new Error(`unexpected fetch: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const { container } = render(<SessionView {...baseProps} />);
    const iframe = mountedIframe(container);
    const contentWindow = iframe.contentWindow as Window;
    const postMessageSpy = vi.spyOn(contentWindow, "postMessage");

    await act(async () => {
      dispatchWidgetMessage(
        { ap: "mcpui", cmd: "appToolCall", corrId: "corr-1", result: { type: "tool", payload: { toolName: "refresh_data", params: { id: 7 } } } },
        "https://sandbox.example",
        contentWindow,
      );
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, opts] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url).toBe("/session/default/sess-1/app-tool-call");
    expect(opts.method).toBe("POST");
    expect(opts.credentials).toBe("same-origin");
    // artifactId names the CALLING widget, so the server can resolve which MCP
    // server authored it and refuse a call reaching for another server's tool.
    expect(JSON.parse(opts.body as string)).toEqual({ toolName: "refresh_data", args: { id: 7 }, artifactId: "w1" });

    expect(postMessageSpy).toHaveBeenCalledTimes(1);
    const [reply, targetOrigin] = postMessageSpy.mock.calls[0] as [unknown, string];
    expect(targetOrigin).toBe("https://sandbox.example");
    expect(reply).toEqual({
      ap: "mcpui",
      cmd: "appToolCallReply",
      corrId: "corr-1",
      response: { content: [{ type: "text", text: "42 widgets refreshed" }], isError: false },
    });
  });

  it("gate failure (non-2xx from the FIRST /app-tool-call fetch, e.g. an auth/CSRF/malformed-body rejection): surfaces setSendError AND still replies down an isError result (no hang)", async () => {
    const fetchMock = vi.fn().mockImplementation((url: string) => {
      if (url === "/session/default/sess-1/app-tool-call") {
        return Promise.resolve(jsonResponse(403, { error: "nope" }));
      }
      throw new Error(`unexpected fetch: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const { container, findByText } = render(<SessionView {...baseProps} />);
    const iframe = mountedIframe(container);
    const contentWindow = iframe.contentWindow as Window;
    const postMessageSpy = vi.spyOn(contentWindow, "postMessage");

    await act(async () => {
      dispatchWidgetMessage(
        { ap: "mcpui", cmd: "appToolCall", corrId: "corr-5", result: { type: "tool", payload: { toolName: "refresh_data", params: {} } } },
        "https://sandbox.example",
        contentWindow,
      );
      await Promise.resolve();
      await Promise.resolve();
    });

    // Only the gate-failing fetch fires — this is NOT the not_found path, so
    // there must be no /interact fallback call.
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(await findByText("nope")).toBeTruthy();

    expect(postMessageSpy).toHaveBeenCalledTimes(1);
    const [reply] = postMessageSpy.mock.calls[0] as [unknown, string];
    expect(reply).toEqual({
      ap: "mcpui",
      cmd: "appToolCallReply",
      corrId: "corr-5",
      response: { content: [{ type: "text", text: "The action could not be sent." }], isError: true },
    });
  });

  it("not_found: falls back to POST /interact, then replies down a benign ack (widget never hangs)", async () => {
    const fetchMock = vi.fn().mockImplementation((url: string) => {
      if (url === "/session/default/sess-1/app-tool-call") {
        return Promise.resolve(jsonResponse(200, { status: "not_found" }));
      }
      if (url === "/session/default/sess-1/interact") {
        return Promise.resolve(jsonResponse(200, {}));
      }
      throw new Error(`unexpected fetch: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const { container } = render(<SessionView {...baseProps} />);
    const iframe = mountedIframe(container);
    const contentWindow = iframe.contentWindow as Window;
    const postMessageSpy = vi.spyOn(contentWindow, "postMessage");

    await act(async () => {
      dispatchWidgetMessage(
        { ap: "mcpui", cmd: "appToolCall", corrId: "corr-2", result: { type: "tool", payload: { toolName: "unknown_tool", params: {} } } },
        "https://sandbox.example",
        contentWindow,
      );
      await Promise.resolve();
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(fetchMock).toHaveBeenCalledTimes(2);
    const urls = fetchMock.mock.calls.map((c) => c[0]);
    expect(urls).toContain("/session/default/sess-1/app-tool-call");
    expect(urls).toContain("/session/default/sess-1/interact");
    const interactCall = fetchMock.mock.calls.find((c) => c[0] === "/session/default/sess-1/interact") as [string, RequestInit];
    expect(JSON.parse(interactCall[1].body as string)).toEqual({
      kind: "mcp_ui_action",
      payload: { type: "tool", toolName: "unknown_tool", params: {} },
    });

    expect(postMessageSpy).toHaveBeenCalledTimes(1);
    const [reply] = postMessageSpy.mock.calls[0] as [unknown, string];
    expect(reply).toEqual({
      ap: "mcpui",
      cmd: "appToolCallReply",
      corrId: "corr-2",
      response: { content: [{ type: "text", text: "Sent to the agent." }], isError: false },
    });
  });

  it("network failure: surfaces setSendError AND still replies down an isError result (no hang)", async () => {
    const fetchMock = vi.fn().mockRejectedValue(new Error("network down"));
    vi.stubGlobal("fetch", fetchMock);

    const { container, findByText } = render(<SessionView {...baseProps} />);
    const iframe = mountedIframe(container);
    const contentWindow = iframe.contentWindow as Window;
    const postMessageSpy = vi.spyOn(contentWindow, "postMessage");

    await act(async () => {
      dispatchWidgetMessage(
        { ap: "mcpui", cmd: "appToolCall", corrId: "corr-3", result: { type: "tool", payload: { toolName: "refresh_data", params: {} } } },
        "https://sandbox.example",
        contentWindow,
      );
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(await findByText("The server was unreachable while sending the widget action.")).toBeTruthy();

    expect(postMessageSpy).toHaveBeenCalledTimes(1);
    const [reply] = postMessageSpy.mock.calls[0] as [{ response?: { isError?: boolean } }, string];
    expect(reply.response?.isError).toBe(true);
  });

  it("a non-tool appToolCall-tagged message is ignored (result.type must be 'tool')", async () => {
    const fetchMock = vi.fn();
    vi.stubGlobal("fetch", fetchMock);
    const { container } = render(<SessionView {...baseProps} />);
    const iframe = mountedIframe(container);

    act(() => {
      dispatchWidgetMessage(
        { ap: "mcpui", cmd: "appToolCall", corrId: "corr-4", result: { type: "notify", payload: { message: "hi" } } },
        "https://sandbox.example",
        iframe.contentWindow,
      );
    });

    expect(fetchMock).not.toHaveBeenCalled();
  });

  // This page frames SEVERAL widgets at once, each authored by a different MCP
  // server, which is exactly why the source match has to say WHICH one sent the
  // message rather than only that one did. Sending the wrong artifactId would
  // pin the call to the wrong server — a check that runs and answers about
  // somebody else.
  it("sends the artifactId of the widget that actually sent the message, not the first mounted one", async () => {
    const fetchMock = vi.fn().mockImplementation((url: string) => {
      if (url === "/session/default/sess-1/app-tool-call") {
        return Promise.resolve(jsonResponse(200, { status: "ok", result: "done", isError: false }));
      }
      throw new Error(`unexpected fetch: ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const { container } = render(
      <SessionView
        {...baseProps}
        activeWidgets={[
          { artifactId: "w1", hostUrl: "https://sandbox.example/mcpui-host?ct=tok-w1" },
          { artifactId: "w2", hostUrl: "https://sandbox.example/mcpui-host?ct=tok-w2" },
        ]}
      />,
    );
    const frames = Array.from(container.querySelectorAll("iframe")) as HTMLIFrameElement[];
    expect(frames.length).toBe(2);
    const second = frames[1].contentWindow as Window;

    await act(async () => {
      dispatchWidgetMessage(
        { ap: "mcpui", cmd: "appToolCall", corrId: "corr-6", result: { type: "tool", payload: { toolName: "refresh_data", params: {} } } },
        "https://sandbox.example",
        second,
      );
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [, opts] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(JSON.parse(opts.body as string).artifactId).toBe("w2");
  });
});

describe("SessionView – a server notice on a 200 response", () => {
  // sampleNotice is the wire shape interactResponse.Notice
  // (pkg/web/webui/interact/handlers.go) carries: channelevents.NoticeWire, built
  // from the same pipeline decision the chat path returns. Modelled on
  // refusalNotice — a trusted lead/body, an untrusted excerpt reason, and the
  // nextStep this tone requires.
  const sampleNotice = {
    category: "session_ended",
    tone: "critical",
    terminal: true,
    lead: "This session has ended and can't continue",
    body: "The agent hit an unrecoverable failure.",
    nextStep: "Start a new thread to begin again.",
    excerpt: { label: "Reason", content: "the runner pod was evicted" },
  };

  function typeAndSend(text: string) {
    const ta = document.querySelector("textarea") as HTMLTextAreaElement;
    if (!ta) throw new Error("expected the composer textarea");
    fireEvent.change(ta, { target: { value: text } });
    fireEvent.click(document.querySelector('button[title="Send"]') as HTMLButtonElement);
  }

  it("a composer send answered 200-with-a-notice shows it, rather than falling silent", async () => {
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse(200, { outcome: "refused", notice: sampleNotice }));
    vi.stubGlobal("fetch", fetchMock);

    const { findByText } = render(<SessionView {...baseProps} />);
    await act(async () => {
      typeAndSend("are you there?");
      await Promise.resolve();
    });

    expect(await findByText(sampleNotice.lead)).toBeTruthy();
    expect(await findByText(sampleNotice.nextStep)).toBeTruthy();
  });

  it("a widget action answered 200-with-a-notice shows it too", async () => {
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse(200, { outcome: "refused", notice: sampleNotice }));
    vi.stubGlobal("fetch", fetchMock);

    const { container, findByText } = render(<SessionView {...baseProps} />);
    const iframe = mountedIframe(container);

    await act(async () => {
      dispatchWidgetMessage(
        { ap: "mcpui", cmd: "action", result: { type: "notify", payload: { message: "hi" } } },
        "https://sandbox.example",
        iframe.contentWindow,
      );
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(await findByText(sampleNotice.lead)).toBeTruthy();
  });

  it("a clean 200 with no notice shows no banner", async () => {
    const fetchMock = vi.fn().mockResolvedValue(jsonResponse(200, { outcome: "routed" }));
    vi.stubGlobal("fetch", fetchMock);

    const { queryByTestId } = render(<SessionView {...baseProps} />);
    await act(async () => {
      typeAndSend("hello");
      await Promise.resolve();
    });

    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(queryByTestId("notice-banner")).toBeNull();
  });

  it("a later send clears the previous send's notice — the banner shows the LATEST outcome only", async () => {
    let calls = 0;
    const fetchMock = vi.fn().mockImplementation(() => {
      calls += 1;
      return Promise.resolve(
        calls === 1 ? jsonResponse(200, { outcome: "refused", notice: sampleNotice }) : jsonResponse(200, { outcome: "routed" }),
      );
    });
    vi.stubGlobal("fetch", fetchMock);

    const { findByTestId, queryByTestId } = render(<SessionView {...baseProps} />);
    await act(async () => {
      typeAndSend("first");
      await Promise.resolve();
    });
    expect(await findByTestId("notice-banner")).toBeTruthy();

    await act(async () => {
      typeAndSend("second");
      await Promise.resolve();
    });
    // A stale notice beside a fresh, accepted send would misreport what just
    // happened — the second send routed cleanly, so the slot must be empty.
    expect(queryByTestId("notice-banner")).toBeNull();
  });
});

describe("placeWidget – a widget with a key is updated where it is", () => {
  const w = (artifactId: string, key?: string) => ({ artifactId, hostUrl: `https://sandbox.example/mcpui-host?ct=${artifactId}`, key });
  const said = { id: "m1", role: "agent" as const, text: "hello" };
  const ids = (lines: ReturnType<typeof placeWidget>) => lines.map((l) => l.id);
  const start = placeWidget([...placeWidget([], w("a", "k")), said], w("b"));

  it("same key: takes the earlier one's place, with the new frame URL", () => {
    const got = placeWidget(start, w("a2", "k"));
    expect(ids(got)).toEqual(["widget:a2", "m1", "widget:b"]);
    expect(got[0]!.hostUrl).toContain("ct=a2");
  });

  it("no key, or another key: added at the end", () => {
    expect(ids(placeWidget(start, w("c")))).toEqual(["widget:a", "m1", "widget:b", "widget:c"]);
    expect(ids(placeWidget(start, w("c", "k2")))).toEqual(["widget:a", "m1", "widget:b", "widget:c"]);
  });

  it("the same artifact again: nothing changes", () => {
    expect(placeWidget(start, w("a", "k"))).toBe(start);
  });
});

describe("SessionView – widget resize: untrusted heights are validated, clamped and applied to the sender only", () => {
  const send = (height: unknown, source: Window | null, origin = "https://sandbox.example") =>
    act(() => dispatchWidgetMessage({ ap: "mcpui", cmd: "resize", height }, origin, source));
  const boxHeight = (f: HTMLIFrameElement) => (f.parentElement as HTMLElement).style.height;

  it.each([
    ["a tall widget gets its full height", 2400.2, "2401px"],
    ["a small widget keeps the default height", 100, "480px"],
    ["a huge height is capped", 10_000_000, "20000px"],
    ["a negative height keeps the default", -5, "480px"],
    ["NaN is ignored", NaN, "480px"],
    ["Infinity is ignored", Infinity, "480px"],
    ["a string is ignored", "9000", "480px"],
    ["a missing height is ignored", undefined, "480px"],
  ])("%s", (_name, height, want) => {
    const { container } = render(<SessionView {...baseProps} />);
    const iframe = mountedIframe(container);
    send(height, iframe.contentWindow);
    expect(boxHeight(iframe)).toBe(want);
  });

  it("ignores a height from another origin or an unmounted source", () => {
    const { container } = render(<SessionView {...baseProps} />);
    const iframe = mountedIframe(container);
    send(2400, iframe.contentWindow, "https://evil.example");
    send(2400, window);
    expect(boxHeight(iframe)).toBe("480px");
  });

  it("resizes only the widget that reported", () => {
    const { container } = render(
      <SessionView {...baseProps} activeWidgets={[...baseProps.activeWidgets!, { artifactId: "w2", hostUrl: "https://sandbox.example/mcpui-host?ct=tok-w2" }]} />,
    );
    const [a, b] = Array.from(container.querySelectorAll("iframe"));
    send(2400, b!.contentWindow);
    expect(boxHeight(a!)).toBe("480px");
    expect(boxHeight(b!)).toBe("2400px");
  });
});

describe("SessionView – a widget updated in place starts at the old one's height, then uses its own", () => {
  // The only socket these tests need: one that hands frames to the page.
  let socket: { onmessage?: (ev: { data: string }) => void };
  const offer = (artifactId: string, key?: string) =>
    act(() =>
      socket.onmessage!({
        data: JSON.stringify({
          type: "event",
          event: { kind: "widget_offer", payload: { artifactId, hostUrl: `https://sandbox.example/mcpui-host?ct=${artifactId}`, key } },
        }),
      }),
    );
  const report = (f: HTMLIFrameElement, height: number) =>
    act(() => dispatchWidgetMessage({ ap: "mcpui", cmd: "resize", height }, "https://sandbox.example", f.contentWindow));
  const box = (f: HTMLIFrameElement) => f.parentElement as HTMLElement;
  const isWide = (f: HTMLIFrameElement) => box(f).className.includes("1200px");

  // Shows a keyed 2400px widget and replaces it, returning the replacement.
  function replaced(): { container: HTMLElement; frame: HTMLIFrameElement } {
    vi.useFakeTimers();
    vi.stubGlobal(
      "WebSocket",
      class {
        onmessage?: (ev: { data: string }) => void;
        constructor() {
          socket = this;
        }
        close() {}
      },
    );
    const { container } = render(
      <SessionView {...baseProps} activeWidgets={[{ artifactId: "old", hostUrl: "https://sandbox.example/mcpui-host?ct=old", key: "k" }]} />,
    );
    report(mountedIframe(container), 2400);
    offer("new", "k");
    expect(container.querySelectorAll("iframe")).toHaveLength(1);
    const frame = mountedIframe(container);
    expect(frame.src).toContain("ct=new");
    return { container, frame };
  }
  afterEach(() => vi.useRealTimers());

  it("holds the old height and width while the new one loads", () => {
    const { frame } = replaced();
    expect(box(frame).style.height).toBe("2400px");
    expect(isWide(frame)).toBe(true);
  });

  it("takes the new one's height as soon as it reports, and keeps it", () => {
    const { frame } = replaced();
    report(frame, 900);
    expect(box(frame).style.height).toBe("900px");
    act(() => vi.advanceTimersByTime(60_000));
    expect(box(frame).style.height).toBe("900px");
    expect(isWide(frame)).toBe(true);
  });

  it("goes back to the default size when the new one never reports", () => {
    const { frame } = replaced();
    act(() => vi.advanceTimersByTime(60_000));
    expect(box(frame).style.height).toBe("480px");
    expect(isWide(frame)).toBe(false);
  });

  // A height kept after its widget is gone has no other visible effect: the
  // page only ever looks one up again when the same widget comes back.
  it("forgets a replaced widget's height: shown again, it starts from the default", () => {
    const { container } = replaced();
    offer("newer", "k"); // "new" never reported, so there is no height to hold
    offer("old", "k");
    const frame = mountedIframe(container);
    expect(frame.src).toContain("ct=old");
    expect(box(frame).style.height).toBe("480px");
  });

  it("does not give the old height to an unrelated widget", () => {
    const { container } = replaced();
    offer("chart");
    const frames = Array.from(container.querySelectorAll("iframe"));
    expect(frames).toHaveLength(2);
    expect(box(frames[1]!).style.height).toBe("480px");
  });
});

describe("SessionView – a dashboard comes first, the conversation after it", () => {
  let socket: { onmessage?: (ev: { data: string }) => void };
  const frame = (f: unknown) => act(() => socket.onmessage!({ data: JSON.stringify(f) }));
  const event = (kind: string, payload: unknown) => frame({ type: "event", event: { kind, payload } });
  const widget = (artifactId: string, key?: string, leadPage = key !== undefined) => ({
    artifactId,
    hostUrl: `https://sandbox.example/mcpui-host?ct=${artifactId}`,
    key,
    leadPage,
  });
  const says = (text: string, role = "agent") => ({ kind: "message", role, text });

  function open(activeWidgets: ReturnType<typeof widget>[], snapshot: Record<string, unknown> = {}) {
    vi.stubGlobal(
      "WebSocket",
      class {
        onmessage?: (ev: { data: string }) => void;
        constructor() {
          socket = this;
        }
        close() {}
      },
    );
    const view = render(<SessionView {...baseProps} activeWidgets={activeWidgets} />);
    frame({ type: "snapshot", history: [says("hello", "user"), says("**Dashboard** refreshed")], ...snapshot });
    const region = (name: string) => view.queryByRole("region", { name });
    return {
      ...view,
      dashboard: () => region("Dashboard"),
      panel: () => view.container.querySelector("#conversation") as HTMLElement,
      toggle: () => view.getByRole("button", { name: "Conversation" }),
      status: () => view.getByRole("status").textContent,
      iframe: (id: string) => view.container.querySelector(`iframe[src$="ct=${id}"]`) as HTMLIFrameElement,
    };
  }

  // Records every iframe taken out of the document. Moving one counts: the
  // browser reloads it, though React still holds the same element.
  async function removedIframes(root: HTMLElement, during: () => void): Promise<number> {
    let removed = 0;
    const count = (records: MutationRecord[]) => {
      for (const r of records)
        for (const n of r.removedNodes) if (n instanceof HTMLElement && (n.matches("iframe") || n.querySelector("iframe"))) removed++;
    };
    const o = new MutationObserver(count);
    o.observe(root, { childList: true, subtree: true });
    during();
    count(o.takeRecords());
    o.disconnect();
    return removed;
  }

  it("a session without one keeps the plain layout, ordinary widgets included", () => {
    const v = open([widget("chart")]);
    expect(v.dashboard()).toBeNull();
    expect(v.queryByRole("button", { name: "Conversation" })).toBeNull();
    expect(v.panel().contains(v.iframe("chart"))).toBe(true);
    expect(v.panel().className).toContain("flex-1");
  });

  it("a widget updated in place that may not lead stays in the conversation, live replacements too", () => {
    const v = open([widget("w1", "k", false)]);
    expect(v.dashboard()).toBeNull();
    event("widget_offer", widget("w2", "k", false));
    expect(v.dashboard()).toBeNull();
    expect(v.iframe("w1")).toBeNull();
    expect(v.panel().contains(v.iframe("w2"))).toBe(true);
    expect(v.panel().className).toContain("flex-1");
  });

  it("after a load: dashboards lead in order, the conversation is closed and comes before the message box", () => {
    const v = open([widget("chart"), widget("dash1", "k1"), widget("dash2", "k2")]);
    const shown = Array.from(v.dashboard()!.querySelectorAll("iframe")).map((f) => f.src.split("ct=")[1]);
    expect(shown).toEqual(["dash1", "dash2"]);
    expect(v.panel().contains(v.iframe("chart"))).toBe(true);
    expect(v.toggle().getAttribute("aria-expanded")).toBe("false");
    expect(v.panel().className).toContain("invisible");
    expect(v.status()).toBe("Dashboard refreshed");

    const order = [v.dashboard()!, v.toggle(), v.panel(), v.container.querySelector("textarea")!];
    for (let i = 1; i < order.length; i++)
      expect(order[i - 1]!.compareDocumentPosition(order[i]!) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();

    fireEvent.click(v.toggle());
    expect(v.toggle().getAttribute("aria-expanded")).toBe("true");
    expect(v.panel().className).not.toContain("invisible");
  });

  it("no iframe leaves the document when the first dashboard arrives, on messages, on a resync, or on open and close", async () => {
    const v = open([widget("chart")]);
    const removed = await removedIframes(v.container, () => {
      event("widget_offer", widget("dash", "k"));
      expect(v.dashboard()!.contains(v.iframe("dash"))).toBe(true);
      event("user_message", { text: "one more" });
      event("widget_offer", widget("chart2"));
      fireEvent.click(v.toggle());
      frame({ type: "snapshot", history: [says("a"), says("b"), says("c")] });
      fireEvent.click(v.toggle());
      event("turn_activity", { active: true });
      event("turn_activity", { active: false, cause: "awaiting_reply" });
    });
    expect(removed).toBe(0);
    expect(v.container.querySelectorAll("iframe")).toHaveLength(3);
  });

  it("a resync shows what was replaced while the socket was down, and reloads nothing else", async () => {
    const v = open([widget("chart"), widget("dash", "k"), widget("steady", "k2")]);
    const chart = v.iframe("chart");
    const steady = v.iframe("steady");
    const removed = await removedIframes(v.container, () => {
      // The server mints a new URL for the same artifact on every snapshot.
      const again = { ...widget("steady", "k2"), hostUrl: "https://sandbox.example/mcpui-host?ct=newer" };
      // "chart" is gone from the list, as when the runner's cap drops it.
      frame({ type: "snapshot", history: [says("hi")], widgets: [widget("dash9", "k"), again, widget("chart2")] });
      expect(v.iframe("dash9")).not.toBeNull();
      expect(v.iframe("dash")).toBeNull();
      // The offer for a widget the snapshot already placed.
      event("widget_offer", widget("dash9", "k"));
    });
    const shown = Array.from(v.dashboard()!.querySelectorAll("iframe"));
    expect(shown.map((f) => f.src.split("ct=")[1])).toEqual(["dash9", "steady"]);
    expect(shown[1]).toBe(steady);
    expect(v.iframe("chart")).toBe(chart);
    expect(v.panel().contains(v.iframe("chart2"))).toBe(true);
    expect(v.container.querySelectorAll("iframe")).toHaveLength(4);
    expect(removed).toBe(1); // the replaced dashboard, and only it
  });

  it("a resync without widgets keeps the ones on the page", () => {
    const v = open([widget("chart"), widget("dash", "k")]);
    frame({ type: "snapshot", history: [] });
    expect(v.container.querySelectorAll("iframe")).toHaveLength(2);
  });

  it("the conversation stays open when the first dashboard arrives while someone is reading it", () => {
    const v = open([]);
    event("widget_offer", widget("dash", "k"));
    expect(v.toggle().getAttribute("aria-expanded")).toBe("true");
  });

  it("messages never scroll a dashboard page; an ordinary page still follows them", () => {
    const scroll = vi.fn();
    const had = Element.prototype.scrollIntoView;
    Element.prototype.scrollIntoView = scroll;
    try {
      const plain = open([]);
      scroll.mockClear();
      event("user_message", { text: "new" });
      expect(scroll).toHaveBeenCalled();
      plain.unmount();

      const v = open([widget("dash", "k")]);
      v.dashboard()!.scrollTop = 120;
      scroll.mockClear();
      event("user_message", { text: "new" });
      expect(scroll).not.toHaveBeenCalled();
      expect(v.dashboard()!.scrollTop).toBe(120);
    } finally {
      Element.prototype.scrollIntoView = had;
    }
  });

  it.each([
    ["awaiting_reply", "Waiting for a reply"],
    ["awaiting_approval", "Waiting for an approval"],
    ["awaiting_leakage_approval", "Waiting for approval to share data"],
    ["awaiting_identity_choice", "Waiting for a choice of identity"],
    ["awaiting_budget_extension", "Waiting for a time budget extension"],
    ["failed", "The agent hit an error"],
    ["idle", "Dashboard refreshed"],
  ])("closed, the bar shows %s, both live and after a reload", (cause, want) => {
    const v = open([widget("dash", "k")], { waitingCause: cause });
    expect(v.status()).toBe(want);
    event("turn_activity", { active: true });
    expect(v.status()).toBe("The agent is working…");
    event("notification", { text: "Reading accounts" });
    expect(v.status()).toBe("Reading accounts");
    event("turn_activity", { active: false, cause });
    expect(v.status()).toBe(want);
  });

  it("closed, an unanswered question is shown in full until the session moves on", () => {
    const v = open([widget("dash", "k")]);
    event("user_message", { text: "First line.\n\nWhich region should I use?" });
    expect(v.queryByTestId("waiting-question")).toBeNull();
    event("turn_activity", { active: false, cause: "awaiting_reply" });
    expect(v.getByTestId("waiting-question").textContent).toContain("Which region should I use?");
    fireEvent.click(v.toggle());
    expect(v.queryByTestId("waiting-question")).toBeNull();
    fireEvent.click(v.toggle());
    event("turn_activity", { active: true });
    expect(v.queryByTestId("waiting-question")).toBeNull();
  });
});
