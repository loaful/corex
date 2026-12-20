---
lead: architect
members: architect, architect
---
This crew argues a design to a decision: 2+ architects, one question; the human decides. The lead (Epic lead or briefed agent) holds a seat, convenes the rest (`corex agent summon architect --council --cwd <dir> --grant <file> --kind brainstorm --subject S --body @F`), relays rounds, and writes the report. Members mail only the lead.

1. Seal. The lead writes and holds its own proposal, then sends the question, with the brief's `Assume:` lines, to every member.
2. Proposals. Each seat sends a recommendation, rejected options and why, file:line or probe evidence, and what would change its mind. Never cap or compress proposals or rebuttals: the 16 KiB read preview is lossless (`mail` guide).
3. Broadcast. When all arrive, the lead sends them on one thread (`--thread design/<topic>`), each relayed verbatim in one message (past 256 KiB, one per seat on that thread, subject `Broadcast 1/3`); seats debate only after every part arrives. No peeking first: until then nobody searches session transcripts (`nmem t`, `rex-history`, transcript files), only the repo and brief.
4. Debate. Seats reply via the lead, relayed verbatim: one rebuttal round, and one more only when a seat brings a new `file:line` or probe fact. A seat that changes position names evidence, never a seat.
5. Draft. The lead writes `spec.md`: decision, rejected options, and contested points with the evidence to settle them. Never fake consensus: a split on policy or risk stays a split, with dissent beside it.
6. Close. One closing round on the draft and one after each revision: round N freezes `spec.md` as `spec.r<N>.md`, never edited after, and sends seats its path; each replies with `--notify wake`, no `--labels done`: `sign-off r<N>` or a dissent of at most five lines naming `r<N>`. `spec.md` changes after a round only to fix a located factual error, never for a policy dissent; each revision fixes every one then known. A nit (typo, stale `file:line`) opens no revision and blocks no sign-off; the report lists it. After three revisions `spec.md` is final; the report lists each factual error still open, verbatim, as a known defect. An Operator's policy change restarts the count as a new draft. Hand back the last snapshot as `spec.md`.
7. Report. The report includes every dissent verbatim, plus the decision, contested splits, and a per-round table of seat, message ID, and verdict. It never inlines proposals, rebuttals (the thread keeps them), or digests (`epic handback` records them).

A gone (`corex agent list`) or idle (`rex block call -b <block> program_status`) member without answering is asked once; if it idles again, the lead drops it and says so in the report.

Keep council seats alive after handback until `epic close` (no `corex agent retire`): in revision rounds mail live seats or resume departed ones by handle (`corex agent summon <handle>`, never `--council` or `--cwd`). No product-code edits; use safe, self-cleaning probes outside the repository. End your turn after sending.
