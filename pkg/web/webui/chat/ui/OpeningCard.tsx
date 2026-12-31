import { Clock } from "lucide-react";
import type { SessionOpening, SessionOpeningDetails } from "./types";

// Every string here is producer-authored and may contain untrusted goal or
// trigger content. Render it literally, including the exact instruction
// whitespace.
export function OpeningCard({ opening }: { opening: SessionOpening }) {
  return (
    <div className="mx-auto w-full max-w-[85%] rounded-lg border border-border bg-card/60 px-3 py-2.5" data-testid="opening-card">
      <div className="flex items-start gap-2 text-xs text-card-foreground">
        <Clock className="mt-0.5 h-3.5 w-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
        <div className="min-w-0">
          <div className="break-words font-medium">{opening.summary}</div>
          {opening.body ? <p className="mt-1 whitespace-pre-wrap break-words" data-testid="opening-body">{opening.body}</p> : null}
        </div>
      </div>
      {opening.details ? <OpeningDetails details={opening.details} /> : null}
      <details className="mt-2 text-xs">
        <summary className="cursor-pointer text-muted-foreground hover:text-card-foreground">View exact instructions</summary>
        <pre className="mt-2 max-h-96 overflow-auto whitespace-pre-wrap break-words rounded-md border border-border bg-background p-3 text-card-foreground">{opening.instructions}</pre>
      </details>
    </div>
  );
}

// OpeningDetails is the run's details, collapsed by default: what the goal is,
// why the run started, what it may do, its limits, and the identifiers.
function OpeningDetails({ details }: { details: SessionOpeningDetails }) {
  return (
    <details className="mt-2 text-xs" data-testid="opening-details">
      <summary className="cursor-pointer text-muted-foreground hover:text-card-foreground">Show details</summary>
      <div className="mt-2 space-y-2 text-card-foreground">
        {(details.sections ?? []).map((section, i) => (
          <section key={i}>
            <h4 className="font-medium">{section.heading}</h4>
            <dl className="mt-1 space-y-1">
              {(section.items ?? []).map((item, j) => (
                <div key={j}>
                  {item.label ? <dt className="text-muted-foreground">{item.label}</dt> : null}
                  <dd className="whitespace-pre-wrap break-words">{item.text}</dd>
                </div>
              ))}
            </dl>
          </section>
        ))}
        {details.references?.length ? (
          <p className="break-words text-muted-foreground">
            {details.references.map((ref, i) => (
              <span key={i}>
                {i > 0 ? " · " : null}
                {ref.label}: <code>{ref.text}</code>
              </span>
            ))}
          </p>
        ) : null}
      </div>
    </details>
  );
}
