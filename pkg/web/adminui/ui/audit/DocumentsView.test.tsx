import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import { DocumentsView, documentRouteId, parseDocumentRouteId } from "./DocumentsView";
import type { DocumentRow } from "../lib/api";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

function jsonResponse(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), { status });
}

function row(overrides: Partial<DocumentRow> = {}): DocumentRow {
  return {
    resource: "dossier:acme",
    name: "lore",
    revision: 3,
    updatedAt: "2026-06-30T12:00:00Z",
    author: { session: "default/s1", agentClass: "learner", subject: "service:learner-bot" },
    ...overrides,
  };
}

describe("DocumentsView", () => {
  it("renders one row per document with resource, name, revision and author", async () => {
    const fetchMock = vi.fn(async () =>
      jsonResponse({
        documents: [
          row(),
          row({ resource: "repo:widgets", name: "style-guide", revision: 1, author: { session: "default/s2", agentClass: "reviewer", subject: "agentsession:default/s2" } }),
        ],
        truncated: false,
      }),
    );
    vi.stubGlobal("fetch", fetchMock);

    render(<DocumentsView apiBase="/admin/api" />);
    await waitFor(() => expect(screen.getByText("lore")).toBeTruthy());

    expect(fetchMock.mock.calls[0][0]).toBe("/admin/api/documents");
    expect(screen.getAllByRole("row")).toHaveLength(3); // header + 2
    expect(screen.getByText("dossier:acme")).toBeTruthy();
    expect(screen.getByText("learner")).toBeTruthy();
    expect(screen.getByText("service:learner-bot")).toBeTruthy();
    // Any subject scheme is shown as given.
    expect(screen.getByText("agentsession:default/s2")).toBeTruthy();
    // The writing session, linked to its page.
    expect(screen.getByRole("link", { name: "default/s1" }).getAttribute("href")).toBe("/admin/session/default/s1");
    expect(screen.getByRole("link", { name: "default/s2" }).getAttribute("href")).toBe("/admin/session/default/s2");
    const link = screen.getByRole("link", { name: "lore" });
    expect(link.getAttribute("href")).toBe("/admin/document/dossier:acme/lore");
    expect(screen.queryByText(/truncated/i)).toBeNull();
  });

  it("shows the truncated notice and the skipped notice", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => jsonResponse({ documents: [row()], truncated: true, skipped: 2 })));
    render(<DocumentsView apiBase="/admin/api" />);
    await waitFor(() => expect(screen.getByText(/Results truncated/)).toBeTruthy());
    expect(screen.getByText("2 revisions could not be read.")).toBeTruthy();
  });

  it("shows an empty state with no documents", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => jsonResponse({ documents: [], truncated: false })));
    render(<DocumentsView apiBase="/admin/api" />);
    await waitFor(() => expect(screen.getByText("No documents yet.")).toBeTruthy());
  });

  it("shows a load failure as an alert", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => jsonResponse({ error: "boom" }, 500)));
    render(<DocumentsView apiBase="/admin/api" />);
    const alert = await screen.findByRole("alert");
    expect(within(alert).getByText(/Could not load documents: boom/)).toBeTruthy();
  });
});

describe("documentRouteId", () => {
  it("round-trips, keeping ':' literal and encoding anything else path-unsafe", () => {
    expect(documentRouteId("dossier:acme", "lore")).toBe("dossier:acme/lore");
    const id = documentRouteId("repo:a b#c", "n");
    expect(id).toBe("repo:a%20b%23c/n");
    expect(parseDocumentRouteId(id)).toEqual({ resource: "repo:a b#c", name: "n" });
  });
});
