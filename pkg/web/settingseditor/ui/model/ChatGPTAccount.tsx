import * as React from "react";
import {
  Button, Label, Alert, AlertDescription,
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@ap/design";
import { ChatGPTLogo } from "./ChatGPTLogo";

// Copy and placement follow OpenAI's Sign in with ChatGPT guidelines:
// https://developers.openai.com/siwc/ui-ux-guidelines (the "Using ChatGPT
// plan" indicator near the model selector, and the first-sign-in welcome) and
// https://developers.openai.com/siwc/website (the button).
export const MANAGE_USAGE_URL = "https://chatgpt.com/settings/usage";

type Account = { id: string; label: string; signedIn: boolean; planNoticeAcknowledged?: boolean };
type Model = { slug: string; display_name: string };

async function request<T>(path: string, account?: string, signal?: AbortSignal): Promise<T> {
  const response = await fetch(path, account === undefined ? { signal } : {
    method: "POST", headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ account }), signal,
  });
  if (!response.ok) throw new Error(await response.text());
  return response.json() as Promise<T>;
}

export function ChatGPTAccount({ account, onAccount, model, onModel }: {
  account: string; onAccount: (value: string) => void;
  model: string; onModel: (value: string) => void;
}) {
  const [accounts, setAccounts] = React.useState<Account[]>([]);
  const [models, setModels] = React.useState<Model[]>([]);
  const [error, setError] = React.useState("");
  const [busy, setBusy] = React.useState(false);
  const [generation, reload] = React.useReducer((n: number) => n + 1, 0);
  const loginAbort = React.useRef<AbortController | null>(null);
  React.useEffect(() => () => loginAbort.current?.abort(), []);
  React.useEffect(() => {
    const abort = new AbortController();
    request<Account[]>("/accounts", undefined, abort.signal).then(setAccounts).catch((e: Error) => {
      if (!abort.signal.aborted) setError(e.message);
    });
    return () => abort.abort();
  }, [generation]);
  React.useEffect(() => {
    const abort = new AbortController(); setModels([]);
    if (account) request<Model[]>("/accounts/models?account=" + encodeURIComponent(account), undefined, abort.signal)
      .then(setModels).catch((e: Error) => { if (!abort.signal.aborted) setError(e.message); });
    return () => abort.abort();
  }, [account, generation]);

  async function authenticate(signOut: boolean) {
    const abort = new AbortController(); loginAbort.current = abort;
    setBusy(true); setError("");
    try {
      const result = await request<{ account?: string }>("/accounts/" + (signOut ? "logout" : "login"), account, abort.signal);
      if (!abort.signal.aborted) { onAccount(result.account || ""); onModel(""); reload(); }
    } catch (e) {
      if (abort.signal.aborted) return;
      setError(e instanceof Error ? e.message : String(e));
      // Sign-out clears local tokens before revocation can fail, so a failed
      // response still changed the account: refresh the list and drop the
      // model chosen for it, keeping the error visible.
      if (signOut) { onModel(""); reload(); }
    }
    finally { if (!abort.signal.aborted) setBusy(false); }
  }

  // The welcome shows once per account: when the selected account is signed in
  // and its "Got it" has not been recorded. The record lives in the desktop's
  // credential store (POST /accounts/acknowledge-plan), not browser storage,
  // so the setup window — a different loopback origin — honors it too, and
  // clearing webview data does not bring it back.
  const selected = accounts.find((a) => a.id === account);
  const showWelcome = !!selected && selected.signedIn && !selected.planNoticeAcknowledged;
  async function acknowledgeWelcome() {
    try {
      await request<unknown>("/accounts/acknowledge-plan", account);
      setAccounts((prev) => prev.map((a) => (a.id === account ? { ...a, planNoticeAcknowledged: true } : a)));
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
      // Close it anyway so the user is not trapped; it shows again next time,
      // since nothing was recorded.
      setAccounts((prev) => prev.map((a) => (a.id === account ? { ...a, planNoticeAcknowledged: true } : a)));
    }
  }

  return <section className="flex flex-col gap-2">
    <Dialog open={showWelcome} onOpenChange={(open) => { if (!open) void acknowledgeWelcome(); }}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>You’re using your ChatGPT plan</DialogTitle>
          <DialogDescription>Eligible usage in this app uses your ChatGPT plan. Manage usage in your ChatGPT settings.</DialogDescription>
        </DialogHeader>
        <DialogFooter>
          <Button onClick={() => void acknowledgeWelcome()}>Got it</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
    <Label htmlFor="chatgpt-account">ChatGPT account</Label>
    <select id="chatgpt-account" className="rounded border p-2 bg-background" value={account} disabled={busy} onChange={(e) => { onAccount(e.target.value); onModel(""); setError(""); }}>
      <option value="">Add an account</option>
      {accounts.map((a) => <option key={a.id} value={a.id}>{a.label}{a.signedIn ? "" : " (signed out)"}</option>)}
    </select>
    {/* The approved black/white button formats: black with the white logo, or
        white with the black logo in dark mode, where black would not read. */}
    <Button data-oai-siwc-button disabled={busy} onClick={() => void authenticate(false)}
      className="gap-2 bg-black text-white hover:bg-black/90 dark:bg-white dark:text-black dark:hover:bg-white/90">
      <ChatGPTLogo />{busy ? "Waiting for sign-in…" : "Continue with ChatGPT"}
    </Button>
    <Button variant="outline" disabled={busy || !account} onClick={() => void authenticate(true)}>Sign out of selected account</Button>
    <Label htmlFor="chatgpt-model">Available model</Label>
    <select id="chatgpt-model" className="rounded border p-2 bg-background" value={model} onChange={(e) => onModel(e.target.value)}>
      <option value="">Select a model</option>
      {models.map((m) => <option key={m.slug} value={m.slug}>{m.display_name}</option>)}
    </select>
    <p className="text-sm text-muted-foreground" data-testid="chatgpt-plan-indicator">
      Using ChatGPT plan <a className="underline" href={MANAGE_USAGE_URL} target="_blank" rel="noopener noreferrer">Manage usage</a>
    </p>
    {error && <Alert variant="destructive"><AlertDescription>{error}</AlertDescription></Alert>}
  </section>;
}
