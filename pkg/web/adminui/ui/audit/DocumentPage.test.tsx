import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { DocumentPage } from "./DocumentPage";
import type { DocumentRevision } from "../lib/api";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  window.history.pushState({}, "", "/admin");
});

function jsonResponse(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), { status });
}

function rev(revision: number, text: string, overrides: Partial<DocumentRevision> = {}): DocumentRevision {
  return {
    revision,
    createdAt: `2026-06-${10 + revision}T12:00:00Z`,
    summary: `summary ${revision}`,
    author: { session: `default/s${revision}`, agentClass: "learner", subject: "service:learner-bot" },
    signed: true,
    text,
    ...overrides,
  };
}

// Newest first, as the API returns them.
const REVISIONS = [
  rev(3, "# Lore\nalpha\nGAMMA\nomega"),
  rev(2, "# Lore\nalpha\nbeta\nomega", { author: { session: "default/s2", agentClass: "reviewer", subject: "user:x" } }),
  rev(1, "# Lore\nalpha", { signed: false }),
];

function stub(body: unknown, status = 200) {
  const fetchMock = vi.fn(async () => jsonResponse(body, status));
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

const ID = "dossier:acme/lore";

describe("DocumentPage", () => {
  it("fetches the encoded document and Current shows the latest text as markdown", async () => {
    const fetchMock = stub({ resource: "dossier:acme", name: "lore", revisions: REVISIONS });
    render(<DocumentPage apiBase="/admin/api" id={ID} />);

    await waitFor(() => expect(screen.getByRole("heading", { name: "Lore" })).toBeTruthy());
    expect(fetchMock.mock.calls[0][0]).toBe("/admin/api/documents/dossier%3Aacme/lore");
    expect(screen.getByText(/GAMMA/)).toBeTruthy();
    expect(screen.queryByText(/beta/)).toBeNull();
    expect(screen.getByText("Revision 3")).toBeTruthy();
  });

  it("does not render raw HTML in the text", async () => {
    stub({ resource: "dossier:acme", name: "lore", revisions: [rev(1, "hi <img src=x onerror=alert(1)> <script>boom()</script>")] });
    const { container } = render(<DocumentPage apiBase="/admin/api" id={ID} />);
    await waitFor(() => expect(screen.getByText(/hi/)).toBeTruthy());
    expect(container.querySelector("img")).toBeNull();
    expect(container.querySelector("script")).toBeNull();
  });

  it("Revisions lists newest first with author and summary, and marks unsigned revisions", async () => {
    stub({ resource: "dossier:acme", name: "lore", revisions: REVISIONS });
    render(<DocumentPage apiBase="/admin/api" id={ID} tab="revisions" />);

    await waitFor(() => expect(screen.getByText("summary 3")).toBeTruthy());
    const rows = screen.getAllByRole("row").slice(1);
    expect(rows).toHaveLength(3);
    expect(rows[0].textContent).toContain("summary 3");
    expect(rows[1].textContent).toContain("summary 2");
    expect(rows[1].textContent).toContain("reviewer");
    expect(rows[2].textContent).toContain("summary 1");
    // Only the unsigned revision (1) carries the marker.
    expect(screen.getAllByText("unsigned")).toHaveLength(1);
    expect(within(rows[2]).getByText("unsigned")).toBeTruthy();
  });

  it("selecting revision 2 shows its added and removed lines against revision 1", async () => {
    stub({ resource: "dossier:acme", name: "lore", revisions: REVISIONS });
    render(<DocumentPage apiBase="/admin/api" id={ID} tab="revisions" />);
    await waitFor(() => expect(screen.getByText("summary 3")).toBeTruthy());

    fireEvent.click(screen.getByRole("button", { name: "Show revision 2" }));

    expect(screen.getByText(/changes since revision 1/)).toBeTruthy();
    const diff = screen.getByTestId("diff");
    const kinds = [...diff.querySelectorAll("[data-kind]")].map((el) => [el.getAttribute("data-kind"), el.textContent?.slice(1)]);
    expect(kinds).toEqual([
      ["same", "# Lore"],
      ["same", "alpha"],
      ["added", "beta"],
      ["added", "omega"],
    ]);
  });

  it("selecting a middle revision shows removed lines too", async () => {
    stub({ resource: "dossier:acme", name: "lore", revisions: REVISIONS });
    render(<DocumentPage apiBase="/admin/api" id={ID} tab="revisions" />);
    await waitFor(() => expect(screen.getByText("summary 3")).toBeTruthy());

    // Newest is selected by default: revision 3 against 2.
    const kinds = [...screen.getByTestId("diff").querySelectorAll("[data-kind]")].map((el) => [el.getAttribute("data-kind"), el.textContent?.slice(1)]);
    expect(kinds).toEqual([
      ["same", "# Lore"],
      ["same", "alpha"],
      ["removed", "beta"],
      ["added", "GAMMA"],
      ["same", "omega"],
    ]);
  });

  it("revision 1 shows every line as added", async () => {
    stub({ resource: "dossier:acme", name: "lore", revisions: REVISIONS });
    render(<DocumentPage apiBase="/admin/api" id={ID} tab="revisions" />);
    await waitFor(() => expect(screen.getByText("summary 3")).toBeTruthy());

    fireEvent.click(screen.getByRole("button", { name: "Show revision 1" }));

    expect(screen.getByText(/first revision/)).toBeTruthy();
    const lines = [...screen.getByTestId("diff").querySelectorAll("[data-kind]")];
    expect(lines).toHaveLength(2);
    expect(lines.every((el) => el.getAttribute("data-kind") === "added")).toBe(true);
  });

  it("renders diff lines as plain text, never markup", async () => {
    stub({ resource: "dossier:acme", name: "lore", revisions: [rev(1, "<b>bold</b>")] });
    render(<DocumentPage apiBase="/admin/api" id={ID} tab="revisions" />);
    await waitFor(() => expect(screen.getByTestId("diff")).toBeTruthy());
    expect(screen.getByTestId("diff").querySelector("b")).toBeNull();
    expect(screen.getByTestId("diff").textContent).toContain("<b>bold</b>");
  });

  it("shows a skipped notice", async () => {
    stub({ resource: "dossier:acme", name: "lore", revisions: REVISIONS, skipped: 1 });
    render(<DocumentPage apiBase="/admin/api" id={ID} />);
    await waitFor(() => expect(screen.getByText("1 revision could not be read.")).toBeTruthy());
  });

  it("shows a failed fetch as an error alert", async () => {
    stub({ error: "boom" }, 500);
    render(<DocumentPage apiBase="/admin/api" id={ID} />);
    const alert = await screen.findByRole("alert");
    expect(within(alert).getByText(/Could not load document: boom/)).toBeTruthy();
  });

  it("shows not-found for an unknown document", async () => {
    stub({ error: "no such document" }, 404);
    render(<DocumentPage apiBase="/admin/api" id={ID} />);
    await waitFor(() => expect(screen.getByText(/not found/)).toBeTruthy());
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("does not render a live javascript: or data: link from markdown", async () => {
    stub({
      resource: "dossier:acme",
      name: "lore",
      revisions: [rev(1, "[bad](javascript:alert(1)) and [worse](data:text/html;base64,PHNjcmlwdD4=) and [ok](https://example.com)")],
    });
    const { container } = render(<DocumentPage apiBase="/admin/api" id={ID} />);
    await waitFor(() => expect(screen.getByText("ok")).toBeTruthy());
    const hrefs = [...container.querySelectorAll("a")].map((a) => a.getAttribute("href") ?? "");
    expect(hrefs.some((h) => /^\s*(javascript|data):/i.test(h))).toBe(false);
    expect(hrefs).toContain("https://example.com");
  });

  it("does not render a markdown image, so the text cannot make the page fetch a URL", async () => {
    stub({ resource: "dossier:acme", name: "lore", revisions: [rev(2, "see ![x](/admin/api/whatever)"), rev(1, "a")] });
    const current = render(<DocumentPage apiBase="/admin/api" id={ID} />);
    await waitFor(() => expect(screen.getByText(/see/)).toBeTruthy());
    expect(current.container.querySelector("img")).toBeNull();
    expect(current.container.textContent).toContain("![x](/admin/api/whatever)");
    cleanup();

    const revisions = render(<DocumentPage apiBase="/admin/api" id={ID} tab="revisions" />);
    await waitFor(() => expect(screen.getByTestId("diff")).toBeTruthy());
    expect(revisions.container.querySelector("img")).toBeNull();
  });

  it("shows the writing session in the revisions table and the page's metadata, linked to the session", async () => {
    stub({ resource: "dossier:acme", name: "lore", revisions: REVISIONS });
    const current = render(<DocumentPage apiBase="/admin/api" id={ID} />);
    await waitFor(() => expect(screen.getByText("Revision 3")).toBeTruthy());
    expect(screen.getByRole("link", { name: "default/s3" }).getAttribute("href")).toBe("/admin/session/default/s3");
    current.unmount();

    render(<DocumentPage apiBase="/admin/api" id={ID} tab="revisions" />);
    await waitFor(() => expect(screen.getByText("summary 3")).toBeTruthy());
    const rows = screen.getAllByRole("row").slice(1);
    expect(within(rows[0]).getByRole("link", { name: "default/s3" }).getAttribute("href")).toBe("/admin/session/default/s3");
    expect(within(rows[1]).getByRole("link", { name: "default/s2" })).toBeTruthy();
    expect(within(rows[2]).getByRole("link", { name: "default/s1" })).toBeTruthy();
  });

  it("shows a notice for revisions missing from the store", async () => {
    stub({ resource: "dossier:acme", name: "lore", revisions: [rev(4, "d"), rev(2, "b"), rev(1, "a")], missing: 1 });
    render(<DocumentPage apiBase="/admin/api" id={ID} />);
    await waitFor(() => expect(screen.getByText("1 revision between 1 and 4 is missing from the store.")).toBeTruthy());
  });

  it("does not diff a revision against an older one when its predecessor is missing", async () => {
    stub({ resource: "dossier:acme", name: "lore", revisions: [rev(4, "d\nfour"), rev(2, "b"), rev(1, "a")], missing: 1 });
    render(<DocumentPage apiBase="/admin/api" id={ID} tab="revisions" />);
    await waitFor(() => expect(screen.getByText("summary 4")).toBeTruthy());

    expect(screen.getByText("Revision 4, previous revision unavailable")).toBeTruthy();
    expect(screen.queryByTestId("diff")).toBeNull();
    expect(screen.queryByText(/changes since revision 2/)).toBeNull();
    expect(screen.getByText(/four/)).toBeTruthy();

    // Revision 2's predecessor is present, so it is diffed as usual.
    fireEvent.click(screen.getByRole("button", { name: "Show revision 2" }));
    expect(screen.getByText(/changes since revision 1/)).toBeTruthy();
    expect(screen.getByTestId("diff")).toBeTruthy();
  });

  it("labels only revision 1 as the first revision, even when it is not in the response", async () => {
    stub({ resource: "dossier:acme", name: "lore", revisions: [rev(3, "c"), rev(2, "b")], missing: 1 });
    render(<DocumentPage apiBase="/admin/api" id={ID} tab="revisions" />);
    await waitFor(() => expect(screen.getByText("summary 3")).toBeTruthy());

    fireEvent.click(screen.getByRole("button", { name: "Show revision 2" }));
    expect(screen.getByText("Revision 2, previous revision unavailable")).toBeTruthy();
    expect(screen.queryByText(/first revision/)).toBeNull();
    expect(screen.queryByTestId("diff")).toBeNull();
  });

  it("loads older revisions on request and then diffs across the page boundary", async () => {
    const first = Array.from({ length: 20 }, (_, i) => rev(25 - i, `line\nv${25 - i}`));
    const older = Array.from({ length: 5 }, (_, i) => rev(5 - i, `line\nv${5 - i}`));
    const fetchMock = vi.fn(async (url: string) =>
      url.endsWith("?before=6")
        ? jsonResponse({ resource: "dossier:acme", name: "lore", latest: 25, revisions: older })
        : jsonResponse({ resource: "dossier:acme", name: "lore", latest: 25, revisions: first, nextBefore: 6 }),
    );
    vi.stubGlobal("fetch", fetchMock);
    render(<DocumentPage apiBase="/admin/api" id={ID} tab="revisions" />);
    await waitFor(() => expect(screen.getByText("summary 25")).toBeTruthy());

    expect(screen.getAllByRole("row").slice(1)).toHaveLength(20);
    expect(screen.getByText(/Showing revisions 6 to 25/)).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Show revision 6" }));
    expect(screen.getByText("Revision 6, previous revision not loaded")).toBeTruthy();
    expect(screen.queryByTestId("diff")).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Load older revisions" }));
    await waitFor(() => expect(screen.getByText("summary 1")).toBeTruthy());
    expect(fetchMock.mock.calls[1][0]).toBe("/admin/api/documents/dossier%3Aacme/lore?before=6");
    expect(screen.getAllByRole("row").slice(1)).toHaveLength(25);
    expect(screen.getByText(/changes since revision 5/)).toBeTruthy();
    expect(screen.getByTestId("diff")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Load older revisions" })).toBeNull();
    expect(screen.queryByText(/Showing revisions/)).toBeNull();
  });

  it("adds up missing revisions across loaded pages", async () => {
    vi.stubGlobal("fetch", vi.fn(async (url: string) =>
      url.endsWith("?before=3")
        ? jsonResponse({ resource: "dossier:acme", name: "lore", latest: 5, revisions: [rev(1, "a")], missing: 1 })
        : jsonResponse({ resource: "dossier:acme", name: "lore", latest: 5, revisions: [rev(5, "e"), rev(3, "c")], missing: 1, nextBefore: 3 }),
    ));
    render(<DocumentPage apiBase="/admin/api" id={ID} tab="revisions" />);
    await waitFor(() => expect(screen.getByText("1 revision between 3 and 5 is missing from the store.")).toBeTruthy());

    fireEvent.click(screen.getByRole("button", { name: "Load older revisions" }));
    await waitFor(() => expect(screen.getByText("2 revisions between 1 and 5 are missing from the store.")).toBeTruthy());
  });

  it("says so when older revisions fail to load, and keeps what it has", async () => {
    vi.stubGlobal("fetch", vi.fn(async (url: string) =>
      url.includes("?before=")
        ? jsonResponse({ error: "boom" }, 500)
        : jsonResponse({ resource: "dossier:acme", name: "lore", latest: 3, revisions: [rev(3, "c")], nextBefore: 3 }),
    ));
    render(<DocumentPage apiBase="/admin/api" id={ID} tab="revisions" />);
    await waitFor(() => expect(screen.getByText("summary 3")).toBeTruthy());

    fireEvent.click(screen.getByRole("button", { name: "Load older revisions" }));
    await waitFor(() => expect(screen.getByText(/Could not load older revisions: boom/)).toBeTruthy());
    expect(screen.getByText("summary 3")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Load older revisions" })).toBeTruthy();
  });

  it("bounds the diff view for a huge revision and says so", async () => {
    const big = Array.from({ length: 5000 }, (_, i) => `line ${i}`).join("\n");
    stub({ resource: "dossier:acme", name: "lore", revisions: [rev(1, big)] });
    render(<DocumentPage apiBase="/admin/api" id={ID} tab="revisions" />);
    await waitFor(() => expect(screen.getByTestId("diff")).toBeTruthy());
    expect(screen.getByTestId("diff").querySelectorAll("[data-kind]")).toHaveLength(1000);
    expect(screen.getByText(/Diff too large to show in full; showing the first 1000 lines/)).toBeTruthy();
  });

  it("collapses long unchanged runs and shows no truncation notice for a small change", async () => {
    const base = Array.from({ length: 50 }, (_, i) => `l${i}`);
    const changed = [...base];
    changed[25] = "CHANGED";
    stub({ resource: "dossier:acme", name: "lore", revisions: [rev(2, changed.join("\n")), rev(1, base.join("\n"))] });
    render(<DocumentPage apiBase="/admin/api" id={ID} tab="revisions" />);
    await waitFor(() => expect(screen.getByTestId("diff")).toBeTruthy());
    const rows = [...screen.getByTestId("diff").querySelectorAll("[data-kind]")].map((el) => el.getAttribute("data-kind"));
    expect(rows).toEqual(["gap", "same", "same", "same", "removed", "added", "same", "same", "same", "gap"]);
    expect(screen.getByText("… 22 unchanged lines")).toBeTruthy();
    expect(screen.queryByText(/Diff too large/)).toBeNull();
  });
});
