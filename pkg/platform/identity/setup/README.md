# `pkg/platform/identity/setup`

The credential-acquisition engine. Given a set of prefix-typed targets
(`cli:<toolkit>`, `mcp:<server>`, `toolspec:<spec>`), it resolves each through
[`authkind`](../authkind/), asks that target for its credential requirements,
picks a provider, runs a flow to obtain the credential, verifies it live against
the provider, and stores it.

Two flow implementations sit behind one contract: hand-written Go flows for
curated providers, and an LLM-driven agent for everything else. When that agent
cannot start because no LLM provider is configured, a credential that is a
single pasted value is asked for directly instead.

## Subpackages

| Package                 | What it is                                                                                 |
| ----------------------- | ------------------------------------------------------------------------------------------ |
| [`builtins`](builtins/) | The `Flow` contract, the flow registry, live token verification, and the curated Go flows. |
| [`llmagent`](llmagent/) | The LLM-driven setup agent used for any requirement with no builtin flow.                  |

## Files

| File        | What it holds                                                                                                                                      |
| ----------- | -------------------------------------------------------------------------------------------------------------------------------------------------- |
| `engine.go` | `Run` — the per-requirement loop, provider selection, the decline→re-prompt cycle (bounded by `maxVerifyAttempts`), and the builtin-vs-LLM branch. |
| `store.go`  | `Store` — **the single chokepoint** that writes credential bytes and mutates the `AgentIdentity`.                                                  |
| `paste.go`  | The ask-for-the-value flow the engine falls back to when a requirement has no builtin flow and the LLM-driven agent has no LLM provider.           |

## Constraints

- **`Store` is the only writer.** Builtin flows call it; the engine wraps every
  per-requirement run in it. Do not add a second write path — a flow that
  persists its own Secret bypasses idempotency and verification.
- **Verification is live, and a rejected token is not silently kept.** When the
  provider rejects a token the user is shown the rejection and may decline to
  store it; the engine then re-runs the flow so they can correct it.
- **Credential material is masked in operator-visible output** via
  `pkg/x/credmask` (vendor prefix + last 4), never printed raw.
- **The paste fallback is for single values only.** It runs for a bearer-shaped
  provider or an inline-prompt requirement, and only on
  `llmagent.ErrNoLLMProvider`. An OAuth bundle or a kubeconfig is never taken
  from one pasted line, and a run told not to prompt is refused before either
  the agent or the fallback is reached.
- **A value nothing describes is not stored flattened without being asked
  about.** The fallback's field is hidden and holds one line, so a multi-line
  paste arrives with its line breaks turned into spaces. A provider's declared
  format catches that; an inline-prompt requirement has none. There, a value
  containing whitespace is followed by one question — keep it as one line, or
  enter it again in a multi-line field, which shows the value on screen — and
  `pasteFlow.Result` refuses to store such a value without that answer. The
  question defaults to re-entering, which cannot store anything unnoticed. A
  re-entered value keeps its interior line breaks and ends in exactly one
  newline. Off a terminal the re-entry is not offered, because a multi-line
  field reads a single line there: the value is stored as the one line it
  arrived on.
- The engine describes flows as screens and lets `pkg/cli/tui` present them — no
  flow owns terminal I/O.
