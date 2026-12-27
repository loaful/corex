# Working on corex

- Before a land, run `make check` (under 5 minutes), and the test that would catch your change when `-short` or `amq.Fake` leaves it out: `COREX_REAL=1 go test -run TestX ./internal/app`.
- `make gate` is the full suite with amq itself. GitHub runs it on release candidates and every night (`full.yml`); do not wait for it before a land.
- `make hil` needs the Rex app and a Rex terminal. A release needs it: with that target in the Makefile, `scripts/verify-promote.sh` asks for the commit status `hil`.
- A script that `make check` or `make gate` calls is in this repository. `scripts/verify-promote.sh` and `scripts/verify-cli-contract.sh` are unedited copies from the skills `cut-release` and `agent-cli-design`: change them there first.
- A file corex must not lose is flushed with `fsutil.Sync`, never with `f.Sync()`: `make check` leaves the flush out.

[README.md](README.md#development) has the details and the release steps.
