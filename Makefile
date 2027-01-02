.PHONY: build check check-app check-packages check-callers gate gate-parts static contract gate-app gate-packages gate-race amq hil dist

# The contract script needs Bash 4.2+, which macOS's /bin/bash is not.
BASH ?= $(shell for b in /opt/homebrew/bin/bash /usr/local/bin/bash "$$(command -v bash)"; do [ -x "$$b" ] && "$$b" -c '(( BASH_VERSINFO[0] > 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] >= 2) ))' 2>/dev/null && echo "$$b" && break; done)

# The tests of internal/app run one after the other and mostly wait, so they
# go into several processes. internal/e2e needs the Rex app (hil).
APP := ./internal/app
OTHERS = $$(go list ./... | grep -v -e '/internal/app$$' -e '/internal/e2e$$')

build:
	go build -o bin/corex ./cmd/corex

# check is the commit stage, run before every land and by ci.yml: build,
# format, vet, the home directories in the files, the CLI contract, and the
# short tests under the race detector, with amq.Fake in place of amq and no
# flush to the disk (internal/fsutil).
CHECK_SHARDS ?= 8
check: static contract
	$(MAKE) -j3 check-app check-packages check-callers

check-app:
	scripts/test-shards.sh $(CHECK_SHARDS) "$(APP)" -tags nosync -short -race -timeout 10m

# check-callers is the black-box check of who may call corex, by real processes.
check-callers:
	bash scripts/check-caller-fence.sh

check-packages:
	scripts/test-shards.sh 1 "$(OTHERS) ./internal/e2e" -tags nosync -short -race -timeout 10m

# gate is every test that needs no Rex, with amq itself, and again under the
# race detector with amq.Fake: some tests need the one, some the other.
# full.yml runs its parts on a release candidate and at night, each on a
# machine of its own, and learns them from gate-parts.
GATE_PARTS := static contract gate-app gate-packages gate-race
gate: $(GATE_PARTS)

gate-parts:
	@printf '%s\n' $(GATE_PARTS) | jq -Rnc '[inputs]'

static:
	test -z "$$(gofmt -l .)"
	go vet ./...
	scripts/check-home-paths.sh

# contract is the black-box check of the CLI's output against a fresh build.
contract: build
	@test -n "$(BASH)" || { echo "the CLI contract needs Bash 4.2+ (install Homebrew bash, or pass BASH=)" >&2; exit 2; }
	$(BASH) scripts/verify-cli-contract.sh --profile tests/corex.env bin/corex

GATE_SHARDS ?= 6
gate-app: amq
	COREX_REAL=1 scripts/test-shards.sh $(GATE_SHARDS) "$(APP)" -timeout 30m

# Of internal/e2e, -short leaves the tests that need no Rex.
gate-packages: amq
	COREX_REAL=1 scripts/test-shards.sh 1 "$(OTHERS)" -timeout 30m
	scripts/test-shards.sh 1 ./internal/e2e -short -timeout 10m

gate-race:
	scripts/test-shards.sh $(GATE_SHARDS) "$(APP)" -race -timeout 30m
	scripts/test-shards.sh 1 "$(OTHERS)" -race -timeout 30m
	scripts/test-shards.sh 1 ./internal/e2e -short -race -timeout 10m

# Some tests skip when amq is missing, so the gate asks for it first.
amq:
	@amq --no-update-check --version || { echo "the gate runs amq itself and finds none on PATH: scripts/install-amq.sh DIR installs it on Linux" >&2; exit 2; }

# hil runs what needs the Rex app, in a Rex terminal on a Mac: the end-to-end
# tests, each on a Rex server of its own, and the rex client against the
# server of this terminal, where it opens one tab and closes it. A release
# needs it (the status hil on the commit).
hil: amq
	@command -v rex >/dev/null || { echo "hil: no rex on PATH" >&2; exit 2; }
	@test -n "$$REX_BLOCK" || { echo "hil: run it in a Rex terminal" >&2; exit 2; }
	COREX_LIVE=1 go test -count=1 -run '^TestLiveClient$$' ./internal/rex
	go test -count=1 -timeout 30m ./internal/e2e

# dist builds the release archives and SHA256SUMS: make dist VERSION=vX.Y.Z
dist:
	VERSION="$(VERSION)" scripts/dist.sh
