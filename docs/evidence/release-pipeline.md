# Tiered CI and the way to a release: what was run

Measured on 2026-12-27 on commit `ce9ee9c`, before the merge. The full suite ran on GitHub from the temporary branch `ci-probe/corex-tiered-ci`, whose `full.yml` starts on a push, takes the push for the candidate `v1.9.2-rc.1`, and runs each part five times. No tag was made or pushed, and nothing was published.

## In short

| Question | Answer |
| --- | --- |
| How long is `make check`, all that a land waits for? | 147 s on a Mac with 15 cores and other work on it; 154 to 201 s in the five jobs of the final run on GitHub |
| Is the full suite green on GitHub? | yes: [run 52109849299](https://github.com/loaful/corex/actions/runs/52109849299), all 30 jobs of the suite and of `make check` |
| Does it run amq itself? | yes, amq 0.299.0: 1122 tests of `internal/app` and 746 of the other packages passed with it, 17 and 2 skipped |
| Which version does a candidate's file report? | the final one, `v1.9.2`, not `v1.9.2-rc.1` |
| Does the promotion check tell commits apart? | 1 eligible case allowed, 9 ineligible ones refused, each for its own reason |
| Does `make hil` pass? | yes, 69 s on a Mac in a Rex terminal |

Not shown here: `release.yml` on a real tag. That needs a tag, which is the owner's to give.

## The candidate's files

The job `candidate` of run 52109849299 built them. Downloaded and checked on a Mac:

```console
$ gh run download 52109849299 -R loaful/corex -n candidate -D files && cd files
$ shasum -a 256 -c SHA256SUMS
corex_1.9.2_darwin_amd64.tar.gz: OK
corex_1.9.2_darwin_arm64.tar.gz: OK
corex_1.9.2_linux_amd64.tar.gz: OK
corex_1.9.2_linux_arm64.tar.gz: OK
$ tar -tzf corex_1.9.2_darwin_arm64.tar.gz
corex
README.md
LICENSE
$ tar -xzf corex_1.9.2_darwin_arm64.tar.gz && ./corex version | jq -c .data
{"version":"v1.9.2"}
```

All four archives hold the same three names, and the five files are named as those of v1.9.1 are. `release.yml` publishes these files and builds none.

The run is of commit `ecc9a92` on the temporary branch. It differs from `ce9ee9c` in `full.yml` alone:

```console
$ git diff --name-only ecc9a92 ce9ee9c
.github/workflows/full.yml
```

`release.yml` finds the files by the id of the upload that it checked. That step ran by hand against real runs: it took the green run 52100972327, and it refused a red run and a run without files. The temporary branch also has a job with the same download steps, and it got that run's files with matching checksums.

## The promotion check

`scripts/verify-promote.sh v1.9.2` ran in a throwaway clone with an `origin` of its own and a `gh` that answers from files. So the tags, the runs and the `hil` status below are made up; the script, the workflows and the commits are the real ones. `ce9ee9c` is the candidate, `25df79a` is `main` from before these workflows.

| Case | Exit | What it said |
| --- | --- | --- |
| `rc.1` is green, its files are there, `hil` succeeded | 0 | `ok: v1.9.2 may publish the files of v1.9.2-rc.1 (run 7)` |
| no `hil` status | 1 | `refused: ce9ee9cd… needs a successful hil status and has: none` |
| `hil` failed | 1 | `refused: ce9ee9cd… needs a successful hil status and has: failure rc.1, the Rex tests` |
| `full.yml` was red | 1 | `refused: full.yml run 7 for v1.9.2-rc.1 is failure` |
| the files have expired | 1 | `refused: run 7 has no candidate artifact left; tag the same commit as the next rc` |
| the tag has no release notes | 1 | `refused: the message of v1.9.2 has no body to use as release notes` |
| no candidate was pushed | 1 | `refused: origin has no v1.9.2-rc.N` |
| the tag is on another commit than `rc.1` | 1 | `refused: v1.9.2-rc.1, the highest candidate, is on ce9ee9cd2c26, but v1.9.2 is on 66e2d47a84e7` |
| `rc.2` and `rc.10` exist, `rc.10` on another commit | 1 | `refused: v1.9.2-rc.10, the highest candidate, is on 25df79a1e7a7, but v1.9.2 is on ce9ee9cd2c26` |
| a commit from before these workflows, all else green | 1 | `refused: pushing v1.9.2-rc.1 would also start release.yml at 25df79a1e7a7; its tag trigger is too wide` |

## The full suite on GitHub

Each part of `make gate` is a job of its own. What the final run counted, the same in all five jobs of a part:

| Part | What it is | Passed | Skipped |
| --- | --- | --- | --- |
| `gate-app` | `internal/app` with amq itself | 1122 | 17 |
| `gate-packages` | the other packages with amq itself | 746 | 2 |
| | `internal/e2e` without Rex | 1 | 40 |
| `gate-race` | `internal/app` under the race detector, with `amq.Fake` | 1121 | 18 |
| | the other packages, the same way | 746 | 2 |
| | `internal/e2e` without Rex, the same way | 1 | 40 |

These are whole tests; a subtest that skips is not counted. `static` and `contract` are the two parts that run no Go test.

### What skips with amq itself, and where it runs instead

| Tests | Why | Runs in |
| --- | --- | --- |
| 12 tests of `internal/app` that retire an agent, and 6 subtests | they watch what is done to a waker, which only `amq.Fake` shows | `gate-race` |
| `TestCloseEpicLeavesAWakerThatWillNotRetireToCollection`, `TestALookOutOfBudgetAtTheWakersIsLoggedOnce` | they make amq fail or stall, which only `amq.Fake` can | `gate-race` |
| `TestACollectTellsAWakerThatHangs` | on Linux amq asks the kernel about a waker and not the waker, so it sees no hanging one | `gate-race`, with the fake |
| `TestPanelDeepCallerHelper`, `TestKilledOpenChild` | they are the child processes of two other tests | those tests |
| `TestRealCodexListsTheHooksSetupInstalls` | GitHub's machine has no Codex | a Mac that has it, with `COREX_REAL=1` |
| `TestLiveClient` | needs a Rex terminal | `make hil` |
| 40 tests of `internal/e2e` | need the Rex app | `make hil` |

The other way round, `gate-race` skips 16 whole tests that need what `amq.Fake` does not do (`read`, `drain`, `thread`, `trace`, reminders), and `gate-app` runs those.

### What the repeated runs found

Green jobs of all jobs, and the seconds the green ones took. Between two runs the branch got the fixes below.

| Run | `make check` | `static` | `contract` | `gate-app` | `gate-packages` | `gate-race` |
| --- | --- | --- | --- | --- | --- | --- |
| 52100225461 | 3/3, 177 to 228 | 2/2, 23 to 29 | 2/2, 18 to 23 | 1/2, 166 | 2/2, 51 to 63 | 2/2, 179 to 241 |
| 52100972327 | 3/3, 148 to 178 | 3/3, 30 to 36 | 3/3, 18 to 22 | 3/3, 153 to 205 | 3/3, 53 to 64 | 3/3, 231 to 238 |
| 52103106276 | 3/3, 154 to 195 | 3/3, 37 to 42 | 3/3, 24 to 26 | 3/3, 140 to 267 | 3/3, 51 to 66 | 3/3, 191 to 245 |
| 52103470396 | 3/3, 154 to 185 | 3/3, 31 to 32 | 3/3, 25 to 27 | 2/3, 162 to 215 | 3/3, 54 to 70 | 3/3, 198 to 239 |
| 52104631107 | 5/5, 147 to 224 | 5/5, 28 to 39 | 5/5, 18 to 24 | 5/5, 141 to 191 | 4/5, 45 to 68 | 5/5, 182 to 188 |
| 52105357837 | 5/5, 154 to 234 | 5/5, 27 to 40 | 5/5, 24 to 28 | 4/5, 193 to 214 | 5/5, 49 to 65 | 5/5, 184 to 245 |
| 52107563540 | 4/5, 146 to 184 | 5/5, 32 to 40 | 5/5, 24 to 29 | 5/5, 140 to 188 | 5/5, 50 to 67 | 5/5, 188 to 248 |
| 52109849299 | 5/5, 154 to 201 | 5/5, 32 to 36 | 5/5, 23 to 45 | 5/5, 185 to 223 | 5/5, 52 to 67 | 5/5, 186 to 248 |

The first run, 52099002488, had one job of each part. `make check` was green three times; `gate-app`, `gate-packages` and `gate-race` were red. On Linux amq answers a retire in a way that corex took for a failure (#121), amq crashed once (#122), and one test wanted Codex installed.

No time limit of a test was raised. The cause of each unsteady test, on GitHub or on a Mac, was found and fixed:

| What failed | Cause | Where |
| --- | --- | --- |
| `TestPiExtensionArmsInboxWhenAdmittedLater`, on a busy Mac: Pi heard of new mail up to 30 s late | the extension relied on file events that macOS can drop; it looks at the inbox every 500 ms now | product, #120 |
| a retire failed, although amq had stopped the waker | amq reported files that were left behind, or a state it was still writing | product, #121 |
| a look at a waker failed because `amq wake check` crashed | amq 0.299.0 reads a nil pointer when a waker's target file is replaced at that moment. corex asks again when that file was replaced. With the file replaced every 25 ms, 11 of 1344 looks failed before and none of 1271 after | product, #122; the crash itself is amq's |
| `TestCLIHubInboxWaitProgressHumanVsMachine` | it gave the command 250 ms, and on a busy machine the first look took longer | test, #123 |
| `TestDelegatedRunIsRefusedEverywhereAndChangesNothing` | it compared the state directory while a waker was still starting | test, #124 |
| `TestHubInboxCostDoesNotGrowWithHistory` | the race detector makes allocation counts vary, and an average over 20 runs was too coarse | test, #125 |
| `TestACPCancelKeepsTheEpic` | it expected the two messages of a cancel in one order, and the protocol sets none | test, this branch |

One green run of five is no proof that nothing unsteady is left. The nightly run goes on looking.

## `make hil`

```console
$ make hil
ok  	github.com/loaful/corex/internal/rex	1.957s
ok  	github.com/loaful/corex/internal/e2e	63.772s
```

A release needs it once more, on the candidate's commit, recorded as the commit status `hil`. README has the command.
