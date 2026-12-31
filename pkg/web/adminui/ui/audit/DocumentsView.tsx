import * as React from "react";
import {
  Alert, AlertDescription,
  Table, TableBody, TableCell, TableHead, TableHeader, TableRow,
} from "@ap/design";
import { getDocuments, type DocumentAuthor, type DocumentsResponse } from "../lib/api";
import { decodeSubject } from "../lib/decodeSubject";
import { EntityLink } from "../lib/EntityLink";
import { fmtRelative } from "../lib/fmt";

// documentRouteId is the detail route id for a document: "<type>:<id>/<name>".
// Each half is URL-encoded (a resource id may hold characters a path cannot)
// but ':' is kept literal so the common URL reads /admin/document/dossier:acme/lore.
export function documentRouteId(resource: string, name: string): string {
  return `${encodeURIComponent(resource).replace(/%3A/gi, ":")}/${encodeURIComponent(name)}`;
}

// parseDocumentRouteId inverts documentRouteId. A resource never contains '/'
// (the server refuses it), so the first slash splits the two halves exactly.
export function parseDocumentRouteId(id: string): { resource: string; name: string } {
  const i = id.indexOf("/");
  const [r, n] = i < 0 ? [id, ""] : [id.slice(0, i), id.slice(i + 1)];
  try {
    return { resource: decodeURIComponent(r), name: decodeURIComponent(n) };
  } catch {
    return { resource: r, name: n };
  }
}

// SkippedNotice tells the admin some revisions could not be read, so the page
// is knowingly incomplete rather than silently so.
export function SkippedNotice({ skipped }: { skipped?: number }) {
  if (!skipped) return null;
  return (
    <Alert>
      <AlertDescription>
        {skipped} {skipped === 1 ? "revision" : "revisions"} could not be read.
      </AlertDescription>
    </Alert>
  );
}

// Author shows who wrote a revision: the agent class, the principal that
// session acted for, and the session itself. The subject is shown as stored —
// user, service or agentsession — with a user's encoded email decoded for
// reading. The session is the one part the memory server verified, and it is
// what tells apart two classes of the same name in different namespaces, so
// it links to that session's page.
export function Author({ author }: { author: DocumentAuthor }) {
  return (
    <span className="flex flex-col">
      <span className="text-sm text-foreground">{author.agentClass || "—"}</span>
      <span className="font-mono text-[11px] text-muted-foreground" title={author.subject}>
        {author.subject ? decodeSubject(author.subject) : "—"}
      </span>
      <span className="font-mono text-[11px] text-muted-foreground">
        {author.session ? (
          <EntityLink entity="session" id={author.session} className="text-link hover:underline">
            {author.session}
          </EntityLink>
        ) : (
          "—"
        )}
      </span>
    </span>
  );
}

// DocumentsView is the Audit › Documents list: one row per named document on a
// resource, with its latest revision. Text is not in the list; a row opens the
// document's page for its full history.
export function DocumentsView({ apiBase }: { apiBase: string }) {
  const [data, setData] = React.useState<DocumentsResponse | null>(null);
  const [error, setError] = React.useState<string | null>(null);

  React.useEffect(() => {
    let active = true;
    getDocuments(apiBase)
      .then((d) => { if (active) { setData(d); setError(null); } })
      .catch((e: Error) => { if (active) setError(e.message); });
    return () => { active = false; };
  }, [apiBase]);

  if (error) {
    return (
      <Alert variant="destructive">
        <AlertDescription>Could not load documents: {error}</AlertDescription>
      </Alert>
    );
  }
  if (!data) return <p className="text-sm text-muted-foreground">Loading…</p>;

  const docs = data.documents ?? [];
  return (
    <div className="space-y-3">
      {data.truncated && (
        <Alert>
          <AlertDescription>
            Results truncated — only the most recently written revisions were scanned, so older documents may be missing.
          </AlertDescription>
        </Alert>
      )}
      <SkippedNotice skipped={data.skipped} />
      {docs.length === 0 ? (
        <p className="text-sm text-muted-foreground">No documents yet.</p>
      ) : (
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Resource</TableHead>
              <TableHead>Name</TableHead>
              <TableHead className="text-right">Rev</TableHead>
              <TableHead>Last written</TableHead>
              <TableHead>By</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {docs.map((d) => (
              <TableRow key={`${d.resource}/${d.name}`}>
                <TableCell className="font-mono text-xs text-foreground">{d.resource}</TableCell>
                <TableCell className="font-mono text-xs">
                  <EntityLink
                    entity="document"
                    id={documentRouteId(d.resource, d.name)}
                    className="text-link hover:underline"
                  >
                    {d.name}
                  </EntityLink>
                </TableCell>
                <TableCell className="text-right font-mono text-xs text-muted-foreground">{d.revision}</TableCell>
                <TableCell
                  className="whitespace-nowrap text-xs text-muted-foreground"
                  title={new Date(d.updatedAt).toLocaleString()}
                >
                  {fmtRelative(d.updatedAt)}
                </TableCell>
                <TableCell><Author author={d.author} /></TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      )}
    </div>
  );
}
