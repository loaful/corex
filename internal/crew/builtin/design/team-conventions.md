---
lead: architect
members: architect, architect
---
This crew argues a design to a decision. 2+ architects work one question; the human decides. The lead (Epic lead or briefed agent) convenes (`corex agent summon architect --council --cwd <dir> --grant <file> --kind brainstorm`, holding its seat), relays rounds, and writes the report. Members mail only the lead so every round shares inputs.

1. Seal. The lead writes and holds its own proposal, then sends the question, with the brief's `Assume:` lines, to every member.
2. Proposals. Each seat sends its proposal: recommendation, rejected options and why, file:line or probe evidence, and what would change its mind. Never cap or compress proposals or rebuttals to dodge 16 KiB (send limit is 256 KiB; 16 KiB is a lossless read preview: read `full_path` or `mail read --max-body-bytes 262144`; see `mail` guide).
3. Broadcast. When all arrive, the lead sends them via `mail send --to <members> --thread design/<topic>`, each relayed verbatim: one combined message up to 256 KiB, or one per seat on the same `--thread` with round and part count in the subject (e.g. `Broadcast 1/3`); seats start debate only after all parts arrive. No peeking first: until then nobody searches session transcripts (`nmem t`, `rex-history`, transcript files), only the repo and brief.
4. Debate. Seats reply via the lead, relayed verbatim: one rebuttal round, and one more only when a seat brings a new `file:line` or probe fact. A seat changing position names the evidence, never another seat.
5. Draft. The lead writes `spec.md`: decision, rejected options and why, and contested points with evidence to settle them. Never fake consensus or trade soundness for assent: a split on policy or risk stays a split, with dissent beside it.
6. Close. One closing round on the draft and one after each revision: the lead sends every seat the spec's path and its sha256, and each answers `sign-off <sha256>` or a dissent of at most five lines naming that path and sha256. The report includes every dissent verbatim. `spec.md` changes after a round only to fix a located factual error, never for a policy dissent: each revision fixes every located factual error then known, and needs a new round on its new sha256. After three revisions `spec.md` is final; the report lists each factual error still open, verbatim, as a known defect.

A gone (`corex agent list`) or idle (`rex block call -b <block> program_status`) member without answering is asked once; if it idles again, the lead drops it and notes that in the report.

Keep council seats alive after handback until `epic close` (no `corex agent retire`): in revision rounds mail live seats or resume departed ones by handle (`corex agent summon <handle>`, never `--council` or `--cwd`). No product-code edits; use safe, self-cleaning probes outside the repository. An Epic lead drafts `spec.md` and goals outside the repo, runs `lint_goal.py`, and hands back via `corex epic handback --artifact` (else writes a doc if asked). End your turn after sending.
