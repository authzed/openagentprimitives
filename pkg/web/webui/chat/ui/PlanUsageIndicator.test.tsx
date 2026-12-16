import { renderHook, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { useChatGPTPlan } from "./PlanUsageIndicator";

afterEach(() => vi.unstubAllGlobals());

const detail = (chatgptPlan: boolean) =>
  new Response(JSON.stringify({ chatgptPlan }), { status: 200, headers: { "Content-Type": "application/json" } });

it("useChatGPTPlan reads the session detail's flag", async () => {
  const fetchMock = vi.fn(async () => detail(true));
  vi.stubGlobal("fetch", fetchMock);
  const { result } = renderHook(() => useChatGPTPlan("ns", "s1"));
  await waitFor(() => expect(result.current).toBe(true));
  expect(fetchMock).toHaveBeenCalledWith("/sessions/api/ns/s1/detail");
});

it("useChatGPTPlan stays false and logs when the read fails", async () => {
  const errors = vi.spyOn(console, "error").mockImplementation(() => {});
  vi.stubGlobal("fetch", vi.fn(async () => new Response("no", { status: 403 })));
  const { result } = renderHook(() => useChatGPTPlan("ns", "s1"));
  await waitFor(() => expect(errors).toHaveBeenCalled());
  expect(result.current).toBe(false);
  errors.mockRestore();
});

it("useChatGPTPlan does not read when disabled (a page with no composer)", async () => {
  const fetchMock = vi.fn(async () => detail(true));
  vi.stubGlobal("fetch", fetchMock);
  const { result } = renderHook(() => useChatGPTPlan("ns", "s1", false));
  await new Promise((r) => setTimeout(r, 10));
  expect(fetchMock).not.toHaveBeenCalled();
  expect(result.current).toBe(false);
});
