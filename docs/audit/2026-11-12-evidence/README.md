# Evidence for the 2026-11-12 audit

Raw round-1 and round-2 write-ups from each auditor, the gate log, and the remaining non-Go probe
scripts and result files. The write-ups cite paths under `/tmp/rex-audit-20261112/`; those scratch
directories were removed after the audit. Non-Go scripts and small result files from
`/tmp/rex-audit-20261112/probe-<agent>/X` are kept here under `probes/probe-<agent>/X` (generated
state and large logs were not kept). The Go probe sources were removed from the working tree and
remain pinned at the pre-removal commit
[`10bc82160f3103b1fbb9a8d66cf84ba45d082059`](https://github.com/loaful/corex/tree/10bc82160f3103b1fbb9a8d66cf84ba45d082059/docs/audit/2026-11-12-evidence/probes)
(distinct from the audited base commit `f86e7a195b3442c381434220f737b8d0561e61f5` below).

| File | Author | Content |
|---|---|---|
| sec-perf-scal.md | codex-01 | round 1: security, performance, scalability |
| arch-maint-doc.md | claude-04 | round 1: architecture, maintainability, documentation |
| test-auto-a11y.md | codex-02 | round 1: testing, automation, accessibility |
| agy-all.md | agy-01 | round 1: all nine dimensions, blind to the others |
| gates.md | codex-02 | gate commands, exit codes, durations, coverage |
| verify-claude-04.md, verify-codex-01.md | | round 2 on Medium findings |
| verify2-codex-01.md, verify2-codex-02.md | | round 2 on agy-01's High/Critical findings |
| crew-friction.md | orchestrator | friction in the crew/goal path observed during the run |

## Re-running a probe

The archived Go probe sources were removed from the tree — `probe-claude-04/funclen` (which had no
`go.mod` and was picked up by root-module `go list ./...`) and the three standalone Go probe modules
(`probe-codex-01`, `probe-codex-02/screen-probe`, and `probe-codex-02/round2b`, which carried
broken machine-local `replace` paths). To inspect or retrieve those Go probe sources, use the
pre-removal commit
[`10bc82160f3103b1fbb9a8d66cf84ba45d082059`](https://github.com/loaful/corex/tree/10bc82160f3103b1fbb9a8d66cf84ba45d082059/docs/audit/2026-11-12-evidence/probes)
(note: that commit holds the archived probe sources, whereas
`f86e7a195b3442c381434220f737b8d0561e61f5` below is the audited target revision).

Scripts that drive the CLI (`probe-cli.py`, `cli-parser-probe.py`) take a built candidate binary:
`go build -o /tmp/rex-amq-adapter ./cmd/rex-amq-adapter` in a base worktree
(`git worktree add /tmp/audit-base f86e7a195b3442c381434220f737b8d0561e61f5`), and pass or edit the
binary path at the top of each script. Every probe needs `REX_AMQ_ADAPTER_HOME` set to a scratch
directory; never run a candidate build against the real state directory.

`probe-codex-02/gate-6-summary.tsv` condenses the e2e JSON log (24 pass events, 20 top-level, 0
skips); the full 39 KB JSON log was not kept.
