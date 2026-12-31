import * as React from "react";
import {
  Alert, AlertDescription, Badge, Button, Markdown,
  Table, TableBody, TableCell, TableHead, TableHeader, TableRow,
} from "@ap/design";
import { DetailPage, type DetailTab } from "../shell/DetailPage";
import { navigate } from "../lib/router";
import { ApiError, getDocument, type DocumentResponse, type DocumentRevision } from "../lib/api";
import { lineDiff, viewDiff, MAX_DIFF_ROWS, type DiffLine } from "../lib/lineDiff";
import { Author, SkippedNotice, parseDocumentRouteId } from "./DocumentsView";

const TABS: DetailTab[] = [
  { id: "current", label: "Current" },
  { id: "revisions", label: "Revisions" },
];

// DocumentPage is one document's page: its latest text (Current) and its
// revisions with who wrote them, when, and what changed (Revisions). The API
// serves the history a page at a time, newest first; older pages are loaded on
// request and appended, so a long history never arrives in one response.
//
// The text is agent-written from untrusted input, so it only ever reaches the
// screen through the shared Markdown component (which never renders raw HTML),
// with images shown as text so the text cannot make the admin's browser fetch
// a URL with the admin's cookies, or as plain text in the diff.
export function DocumentPage({ apiBase, id, tab }: { apiBase: string; id: string; tab?: string }) {
  const { resource, name } = parseDocumentRouteId(id);
  const activeTab = tab === "revisions" ? "revisions" : "current";

  const [doc, setDoc] = React.useState<DocumentResponse | null>(null);
  const [error, setError] = React.useState<string | null>(null);
  const [notFound, setNotFound] = React.useState(false);
  const [loadingOlder, setLoadingOlder] = React.useState(false);
  const [olderError, setOlderError] = React.useState<string | null>(null);
  // The document this page shows; a page that arrives after navigating to
  // another document is dropped.
  const current = React.useRef("");
  current.current = `${apiBase} ${resource} ${name}`;

  React.useEffect(() => {
    let active = true;
    setDoc(null);
    setError(null);
    setNotFound(false);
    setLoadingOlder(false);
    setOlderError(null);
    getDocument(apiBase, resource, name)
      .then((d) => { if (active) setDoc(d); })
      .catch((e: Error) => {
        if (!active) return;
        if (e instanceof ApiError && e.status === 404) setNotFound(true);
        else setError(e.message);
      });
    return () => { active = false; };
  }, [apiBase, resource, name]);

  // loadOlder appends the next page of history. Skipped and missing counts
  // are per page, so they add up.
  const loadOlder = React.useCallback(() => {
    const before = doc?.nextBefore;
    if (!before || loadingOlder) return;
    const forDoc = current.current;
    setLoadingOlder(true);
    setOlderError(null);
    getDocument(apiBase, resource, name, before)
      .then((page) => {
        if (current.current !== forDoc) return;
        setDoc((d) =>
          d && d.nextBefore === before
            ? {
                ...d,
                revisions: [...d.revisions, ...page.revisions.filter((r) => r.revision < before)],
                skipped: (d.skipped ?? 0) + (page.skipped ?? 0),
                missing: (d.missing ?? 0) + (page.missing ?? 0),
                nextBefore: page.nextBefore,
              }
            : d,
        );
      })
      .catch((e: Error) => { if (current.current === forDoc) setOlderError(e.message); })
      .finally(() => { if (current.current === forDoc) setLoadingOlder(false); });
  }, [apiBase, resource, name, doc?.nextBefore, loadingOlder]);

  return (
    <DetailPage
      title={<span className="font-mono">{resource} / {name}</span>}
      backRoute={{ type: "view", view: "documents" }}
      tabs={TABS}
      activeTab={activeTab}
      onTab={(t) => navigate({ type: "detail", entity: "document", id, tab: t })}
    >
      {error ? (
        <Alert variant="destructive">
          <AlertDescription>Could not load document: {error}</AlertDescription>
        </Alert>
      ) : notFound ? (
        <p className="text-sm text-muted-foreground">Document {name} on {resource} not found.</p>
      ) : !doc ? (
        <p className="text-sm text-muted-foreground">Loading…</p>
      ) : (
        <div className="space-y-3">
          <SkippedNotice skipped={doc.skipped} />
          <MissingNotice missing={doc.missing} from={doc.nextBefore ?? 1} latest={latestOf(doc)} />
          {activeTab === "revisions" ? (
            <Revisions doc={doc} onLoadOlder={loadOlder} loadingOlder={loadingOlder} olderError={olderError} />
          ) : (
            <Current doc={doc} />
          )}
        </div>
      )}
    </DetailPage>
  );
}

// latestOf is the document's highest revision: what the API says, or the
// newest revision it sent when it does not say.
function latestOf(doc: DocumentResponse): number | undefined {
  return doc.latest ?? doc.revisions[0]?.revision;
}

// MissingNotice says some revisions in the loaded range (from up to the
// latest) are not in the store at all, so the history (and any diff across the
// gap) is incomplete.
function MissingNotice({ missing, from, latest }: { missing?: number; from: number; latest?: number }) {
  if (!missing) return null;
  return (
    <Alert>
      <AlertDescription>
        {missing} {missing === 1 ? "revision" : "revisions"}
        {latest ? ` between ${from} and ${latest}` : ""} {missing === 1 ? "is" : "are"} missing from the store.
      </AlertDescription>
    </Alert>
  );
}

function Meta({ rev }: { rev: DocumentRevision }) {
  return (
    <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted-foreground">
      <span className="font-mono">Revision {rev.revision}</span>
      <span>{new Date(rev.createdAt).toLocaleString()}</span>
      <Author author={rev.author} />
    </div>
  );
}

function Current({ doc }: { doc: DocumentResponse }) {
  const latest = doc.revisions[0];
  if (!latest) return <p className="text-sm text-muted-foreground">No revisions.</p>;
  return (
    <div className="space-y-3">
      <Meta rev={latest} />
      {latest.summary && <p className="text-sm text-muted-foreground">{latest.summary}</p>}
      <div className="rounded border border-border p-3 text-sm">
        <Markdown noImages>{latest.text}</Markdown>
      </div>
    </div>
  );
}

function Revisions({ doc, onLoadOlder, loadingOlder, olderError }: {
  doc: DocumentResponse;
  onLoadOlder: () => void;
  loadingOlder: boolean;
  olderError: string | null;
}) {
  const [selected, setSelected] = React.useState<number | null>(null);
  const revs = doc.revisions;
  if (revs.length === 0) return <p className="text-sm text-muted-foreground">No revisions.</p>;

  const shown = revs.find((r) => r.revision === selected) ?? revs[0];
  return (
    <div className="space-y-4">
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead className="text-right">Rev</TableHead>
            <TableHead>When</TableHead>
            <TableHead>Author</TableHead>
            <TableHead>Summary</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {revs.map((r) => (
            <TableRow key={r.revision} className={r.revision === shown.revision ? "bg-muted/40" : undefined}>
              <TableCell className="text-right font-mono text-xs">
                <button
                  type="button"
                  className="text-link hover:underline"
                  aria-pressed={r.revision === shown.revision}
                  aria-label={`Show revision ${r.revision}`}
                  onClick={() => setSelected(r.revision)}
                >
                  {r.revision}
                </button>
              </TableCell>
              <TableCell className="whitespace-nowrap text-xs text-muted-foreground">
                {new Date(r.createdAt).toLocaleString()}
              </TableCell>
              <TableCell>
                <Author author={r.author} />
                {!r.signed && <Badge variant="destructive" className="mt-1">unsigned</Badge>}
              </TableCell>
              <TableCell className="text-sm text-foreground">{r.summary || "—"}</TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
      {doc.nextBefore ? (
        <div className="flex flex-wrap items-center gap-3 text-xs text-muted-foreground">
          <span>
            Showing revisions {doc.nextBefore} to {latestOf(doc)}. Older revisions are loaded on request.
          </span>
          <Button variant="outline" size="sm" disabled={loadingOlder} onClick={onLoadOlder}>
            {loadingOlder ? "Loading…" : "Load older revisions"}
          </Button>
          {olderError && <span className="text-destructive">Could not load older revisions: {olderError}</span>}
        </div>
      ) : null}
      <RevisionDetail
        rev={shown}
        previous={revs.find((r) => r.revision === shown.revision - 1)}
        previousNotLoaded={doc.nextBefore !== undefined && shown.revision - 1 < doc.nextBefore}
      />
    </div>
  );
}

// RevisionDetail shows a revision's changes against its immediate predecessor.
// Revision 1 is diffed against nothing. Any other revision whose predecessor
// is missing or unreadable is not diffed against an older one, which would
// pass off several revisions' changes as one; it says so and shows the text.
// A predecessor in a page not loaded yet is said to be that, not unavailable.
function RevisionDetail({ rev, previous, previousNotLoaded }: {
  rev: DocumentRevision;
  previous?: DocumentRevision;
  previousNotLoaded?: boolean;
}) {
  const first = rev.revision === 1;
  const comparable = first || previous !== undefined;
  const diff = React.useMemo(
    () => (comparable ? lineDiff(previous?.text ?? "", rev.text) : []),
    [comparable, previous, rev],
  );
  return (
    <div className="space-y-3">
      <h3 className="text-sm font-semibold">
        Revision {rev.revision}
        {first
          ? ", first revision"
          : previous
            ? `, changes since revision ${previous.revision}`
            : previousNotLoaded
              ? ", previous revision not loaded"
              : ", previous revision unavailable"}
      </h3>
      {comparable && <DiffView lines={diff} />}
      <h3 className="text-sm font-semibold">Text</h3>
      <div className="rounded border border-border p-3 text-sm">
        <Markdown noImages>{rev.text}</Markdown>
      </div>
    </div>
  );
}

const PREFIX: Record<DiffLine["kind"], string> = { same: " ", added: "+", removed: "-" };
const LINE_CLASS: Record<DiffLine["kind"], string> = {
  same: "text-muted-foreground",
  added: "bg-emerald-500/15 text-foreground",
  removed: "bg-red-500/15 text-foreground",
};

// DiffView renders each line as a plain text node; document text is untrusted.
// Only the changed lines (with context) are rendered, and at most MAX_DIFF_ROWS
// rows, so a rewrite of a very large document cannot hang the page.
function DiffView({ lines }: { lines: DiffLine[] }) {
  const { rows, truncated } = React.useMemo(() => viewDiff(lines), [lines]);
  if (lines.length === 0) return <p className="text-sm text-muted-foreground">Empty document.</p>;
  return (
    <div className="space-y-2">
      <div className="overflow-x-auto rounded border border-border font-mono text-xs" data-testid="diff">
        {rows.map((r, i) =>
          r.kind === "gap" ? (
            <div key={i} data-kind="gap" className="px-2 italic text-muted-foreground">
              … {r.count} unchanged {r.count === 1 ? "line" : "lines"}
            </div>
          ) : (
            <div key={i} className={`whitespace-pre-wrap px-2 ${LINE_CLASS[r.kind]}`} data-kind={r.kind}>
              <span aria-hidden="true" className="select-none pr-2">{PREFIX[r.kind]}</span>
              {r.text}
            </div>
          ),
        )}
      </div>
      {truncated && (
        <p className="text-xs text-muted-foreground">
          Diff too large to show in full; showing the first {MAX_DIFF_ROWS} lines. The revision's full text is below.
        </p>
      )}
    </div>
  );
}
