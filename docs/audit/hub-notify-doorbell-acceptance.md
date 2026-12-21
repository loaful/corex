# Hub notify, doorbell, and routing: acceptance

Each criterion of spec §8 (Goal 02, `hub-notify-doorbell-implementation`)
mapped to the test, model, or probe that shows it. Branches stack
`hub-bell/s1-feed-ref` → `s2-sender-taxonomy` → `s3-bell-policy` →
`s4-ring-store` → `s5-triage-body` → `s6-docs-acceptance`, from `main` at
`0d2fd86`. Test paths are relative to the repository root.

| # | Criterion | Shown by |
| --- | --- | --- |
| 1 | No self-echo: a personal agent's `epic amend` with two live personal agents gives 0 ring mails; a non-personal Operator's proposal gives 1, `from operator`. | `internal/app/hub_owner_ring_test.go` `TestHubDoorbellsRingTheEpicsOwnPersonalAgent` (proposal from a personal agent: 0 rings in either mailbox; from the user's terminal: 1, notice `AMQ: … from operator`); `internal/app/hubbell_test.go` `TestHubBellRowsThroughTheRingAndItsReplay` (the five proposal-provenance cases). Model: `formal/hub-bell` invariant `NoSelfEchoForPersonalProposal`. |
| 2 | Policy coverage: every §2 row gives the table's result immediately, on replay, and in a catch-up sweep; Silent rows never create an AMQ message. | `internal/app/hubbell_test.go` `TestHubBellPolicyTable` (independent table), `TestHubBellKnowsEveryDeclaredKindSubjectAndState` (every declared kind, subject, and state, by `go/ast`), `TestHubBellRowsThroughTheRingAndItsReplay` (ring and replay per row); `internal/app/lead_attention_watch_test.go` `TestWatcherCatchUpSweepsTheHub`, `TestSweepSettlesPastAnUnknownRowOnce` (sweep). Model: `QuietNeverAttempts`. |
| 3 | Token rendering: a Hub ring renders `from epic`, `hub notify` `from external`, nothing renders `from hub`. | `internal/app/mail_sentence_test.go` `TestAllTwelveProducersRenderExpectedSenderToken` (subtests `Hub ring -> epic`, `hub notify -> external`); `internal/core/mail_sentence_test.go` `TestNoSenderRendersHub`. |
| 4 | Width: every doorbell is at most 76 printable bytes or is not typed and records `doorbell_too_wide`, including a 19-digit handle, three or more senders, and the Homebrew absolute path. | `internal/core/mail_sentence_test.go` `TestDoorbellWidthLadder` (19-digit handle rows, 4 senders `+1`, the over-budget fallback); `internal/app/mail_sentence_test.go` `TestS7PathCommandResolutionInHookAndInject` (Homebrew absolute command that fits a form; an over-budget command fails inject with `doorbell_too_wide` and types nothing); `internal/e2e/mail_sentence_test.go` `TestS7PathCommandResolutionInRealHookAndWakerInject` (real hook and waker). |
| 5 | No early drop: with no live personal agent, a Bell entry is rung on the next adoption in the Hub or the watcher's next look (five-try bound); an unresolved `attempted` record is exempt with a retryable diagnostic; pre-cutoff entries and closed or closing Epics are not rung. | `internal/app/hubring_test.go` `TestAPersonalAgentsArrivalSweepsTheHub` (adoption), `TestHubRingUnresolvedAttemptIsNeverResent` (exempt, diagnostic each retry), `TestRingStoreCreatedByARetryOfHistoryCutsOffAtTheLastSeq` (cutoff); `internal/app/lead_attention_watch_test.go` `TestWatcherCatchUpSweepsTheHub` (watcher sweep, backoff and five tries, pre-store history, closing skipped, closed suppressed). Model: liveness `HeardWhileAPersonalLives`. |
| 6 | Exact Hub match: an internal ring never reaches a personal agent whose session policy is not the entry's exact `HubKey`. | `internal/app/hubring_test.go` `TestHubRingNeedsTheExactHubKey` (a policy-less agent in the Hub's directory and a same-directory Hub on another server are not rung; `hub notify --hub <dir>` still matches by directory). |
| 7 | Crash safety: a crash after the post and before `delivered`, then a recency change, leaves at most one target's mailbox holding the ring. | `internal/app/hubring_test.go` `TestHubRingCrashAfterPostReconcilesThePinnedTarget`, `TestHubRingCleanNegativeRepostsToThePinnedTarget`, `TestHubRingUnreadableMailboxIsNotACleanNegative`; `internal/app/hubbell_test.go` `TestHandBackRetryRingsItsBackfilledEntryOnce` (killed after delivery). Model: `NoSecondTargetWhileFirstLive`, `AtMostOncePerTarget`, `NoAutoResendWhenAmbiguous`; the negative control `HubBellNoAttempt.cfg` (no attempted record before `AMQ.Post`) violates `NoSecondTargetWhileFirstLive`. |
| 8 | Disjoint id spaces: an external `--event-id hub-inbox:*` neither settles nor conflicts an internal ring. | `internal/app/hubring_test.go` `TestExternalHubInboxEventIDsAreDisjoint`; `internal/app/lead_attention_watch_test.go` `TestWatcherCatchUpSweepsTheHub` (a forged `inbox:42` legacy record does not settle; the exact legacy identity does). |
| 9 | One-hop triage: an attention ring body holds the row's body, quoted, at most 2 KiB encoded, and the numeric `hub inbox` pointer; a hand-back ring holds no report text. | `internal/app/ringframe_test.go` `TestARingCarriesTheAttentionBodyQuoted`, `TestAHandBackRingCarriesNoReport`, `TestRingBodyCapCountsEncodedBytes` (16 KiB of C0 escapes cut on a whole escape inside 2 KiB). |
| 10 | `feed:` refs: `hub notify --ref feed:owlery:<128-byte instance>:<seq>` is accepted; `--ref hub:1` and a control byte are refused. | `internal/core/producer_ref_test.go` `TestCheckProducerRef`; `internal/app/notify_test.go` `TestNotifyParseRequest`; `internal/e2e/notify_test.go` `TestNotifyPersonalRingsOnlyTheLivePersonalAgent` (the built binary: a 128-byte instance accepted, `hub:1`, `\x01`, and U+2028 refused). |
| 11 | Contracts kept green: `go test -race ./...` passes with `TestFlockLockOrderAcyclic` and `TestCanExchangeExhaustive` unchanged; every `formal/*/check.sh` passes, the hub-bell negative control failing as designed. | `go vet ./...` and `go test -race -count=1 ./...` passed on `8208f39` (exit 0, 21 packages ok, no `DATA RACE`; the e2e package included); the commit after it changes only docs and is checked again by `check_goal.py` at hand-back; `internal/app/lock_order_test.go` and `internal/core/gateway_exhaustive_test.go` have no diff against `0d2fd86`, nor has `internal/core/gateway.go`'s `CanExchange` or `internal/store/hubinbox.go`. `./formal/hub-bell/check.sh`, `./formal/hub-inbox/check.sh`, `./formal/doorbell-confirm/check.sh`, `./formal/epic-lifecycle/check.sh`, `./formal/adopt-lease-fencing/check.sh`. |
| 12 | Downstream untouched: her and me-cli need no edit; their suites pass against the new binary. | Probe: fresh local clones of her (`bcb56c5`) and me-cli (`48fb680`), neither edited, with the new `corex` first on `PATH`: me-cli `go test -count=1 ./...` (33 packages ok), her `npm test` in `weixin/` (182 pass, 0 fail). Both suites mostly drive fakes of corex; spec §6 states why their contracts are unaffected (inbox schema, kinds, subjects, and `hub notify` statuses unchanged). |

## Re-run

```bash
go vet ./... && go test -race -count=1 ./...
./formal/hub-bell/check.sh
./formal/hub-inbox/check.sh && ./formal/doorbell-confirm/check.sh && ./formal/epic-lifecycle/check.sh && ./formal/adopt-lease-fencing/check.sh
```

Criterion 12, from scratch clones (nothing in either repository is edited):

```bash
go build -o /tmp/hb/bin/corex ./cmd/corex
git clone ~/projects/side/me-cli /tmp/hb/me-cli && (cd /tmp/hb/me-cli && PATH=/tmp/hb/bin:$PATH go test -count=1 ./...)
git clone ~/projects/side/her /tmp/hb/her && cd /tmp/hb/her/weixin && npm ci && PATH=/tmp/hb/bin:$PATH npm test
```
