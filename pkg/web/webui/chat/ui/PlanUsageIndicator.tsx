import { useEffect, useState } from "react";
import { sessionPath } from "./sessionMessage";
import type { SessionDetail } from "./types";

// MANAGE_USAGE_URL is where OpenAI's guidelines send "Manage usage".
export const MANAGE_USAGE_URL = "https://chatgpt.com/settings/usage";

// PlanUsageIndicator is OpenAI's required "Using ChatGPT plan" statement, shown
// beside a composer whose requests use the signed-in user's ChatGPT plan, with
// the "Manage usage" link to ChatGPT's usage settings. Copy and placement are
// exactly those in https://developers.openai.com/siwc/ui-ux-guidelines ("Show
// when the ChatGPT plan is in use": "display Using ChatGPT plan near the
// composer or model selector. Include a Manage usage link").
export function PlanUsageIndicator() {
  return (
    <div data-testid="chatgpt-plan-indicator" className="flex items-center gap-2 px-4 pt-2 text-xs text-muted-foreground bg-card">
      <span>Using ChatGPT plan</span>
      <a className="underline hover:text-foreground" href={MANAGE_USAGE_URL} target="_blank" rel="noopener noreferrer">
        Manage usage
      </a>
    </div>
  );
}

// useChatGPTPlan reports whether the session's requests use the user's ChatGPT
// plan, from the chat data plane's session detail (chatgptPlan, derived
// server-side from the resolved provider). For surfaces that do not already
// load that detail; ChatView reads the flag from the detail it fetches anyway.
// A failed read is logged and shows nothing: the indicator is a disclosure,
// not something a page should fail to render over. enabled=false skips the
// read for a page that shows no composer (and may lack the interact standing
// the detail route requires).
export function useChatGPTPlan(ns: string, name: string, enabled = true): boolean {
  const [plan, setPlan] = useState(false);
  useEffect(() => {
    let cancelled = false;
    setPlan(false);
    if (!enabled) return;
    void (async () => {
      try {
        const resp = await fetch(`${sessionPath(ns, name)}/detail`);
        if (!resp.ok) {
          console.error("chat: load session detail for plan indicator failed", { ns, name, status: resp.status });
          return;
        }
        const detail = (await resp.json()) as SessionDetail;
        if (!cancelled) setPlan(detail.chatgptPlan === true);
      } catch (err) {
        console.error("chat: load session detail for plan indicator errored", { ns, name, err });
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [ns, name, enabled]);
  return plan;
}
