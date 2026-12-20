# Consult live acceptance (OWL-29, Goal 02)

Status: **not run: blocked on an installation the contract reserves for est9.**

## Why it cannot run yet

Live acceptance means opening a consult tab per installed harness in real Rex,
two typed turns, one summary mailed, one question answered, close. Every
installed harness's hooks call the Homebrew binary, which is v0.31.0 (`main`
at f7382c1) and has no consultant role:

| Harness | Version | Hook command |
|---|---|---|
| claude | 2.1.332 | `/opt/homebrew/opt/rex-amq-adapter/bin/rex-amq-adapter hook … --agent claude` (`~/.claude/settings.json`) |
| codex | codex-cli 0.172.0 | same binary (`~/.codex/hooks.json`) |
| agy | 1.5.21 | same binary (`~/.gemini/config/hooks.json`) |
| pi | 1.7.0 | same binary (`~/.pi/agent/extensions/rex-amq-adapter.js`) |

With the S2 build's `consult open` and the v0.31.0 hook, the consult tab's
first hook would be judged by v0.31.0: its `consultant | …` label in a Hub
session is refused (`personal_session_pure`), so the consultant gets no
identity and the run would show a refusal, not the feature. Making the hooks
call the S2 build means editing `/opt/homebrew`, the Homebrew tap, or the
user's global harness config, which the goal's BOUNDARIES forbid (installing
and releasing are reserved).

## What stands in for it until then

- `TestConsultInRex` (`internal/e2e/consult_test.go`): a private Rex server
  with real amq wakers, a Hub session with two personal tabs, two consult tabs
  opened by `consult open`, typed input, summary, question, reply, a draft
  surviving the doorbell, one closed by `consult close`, one by its harness
  exiting, no new Rex session. Harnesses are scripted agents, not the real CLIs.
- `TestConsultBootstrapFence` (`cmd/corex/consult_fence_test.go`):
  the real `__internal consult-exec` bootstrap on macOS.

## Not verified

- Native approval prompts per harness when the consultant runs `mail send`
  (agy is expected to ask before each `amq`-backed command without
  `--dangerously-skip-permissions`; R6/R13 accept this as an observed pending
  state).
- Whether a real harness reparents a child out of the bootstrap's process tree
  (Codex's shared daemon, Claude Code's background supervisor), which would put
  that child outside the fence.
- The Linux process-level fence.

## How to run it after merging and installing

```bash
brew install loaful/tap/corex   # or: go build -o /opt/homebrew/opt/corex/bin/corex ./cmd/corex
corex install setup             # refresh hooks (and remove pre-rename hooks/stubs)
# in the ~/me Hub, from a personal agent's pane, per harness H in claude codex agy pi:
corex consult open live-$H --cwd ~/me --harness $H --asked "live acceptance $H" --op-id live:$H
# type two turns into the tab; ask it to summarize to the opener; from the
# personal agent: mail send --to <consultant> --kind question; observe reply;
corex consult close <block>
```
