.PHONY: verify checks tidy lint deadcode test vuln fix build golden fakesut

# Every tool runs at the version pinned in mise.toml, never a global one.
RUN := mise exec --

# Fail instead of downloading another Go when go.mod asks for a newer one. This
# is not in mise.toml because gopls needs a newer Go than rapide to build.
export GOTOOLCHAIN := local

# ./... skips folders that start with a dot, such as fakesut's capabilities.
PKGS := ./... $(sort $(dir $(addprefix ./,$(shell git ls-files -co --exclude-standard '*/.rapide/*.go'))))

# verify is the one command that proves a change.
verify:
	@$(MAKE) --no-print-directory -j4 --keep-going checks

checks: tidy lint deadcode test

tidy:
	$(RUN) go mod tidy -diff
	$(RUN) go mod verify

# lint also checks formatting. An exclusion in .golangci.yml that matches
# nothing fails too: the debt it listed is gone, so the entry must go.
lint:
	$(RUN) golangci-lint config verify
	@out="$$($(RUN) golangci-lint run $(PKGS) 2>&1)"; code=$$?; echo "$$out"; \
	if echo "$$out" | grep -q 'Skipped 0 issues by rules'; then \
		echo "Drop the exclusions reported above from .golangci.yml: they no longer match anything."; exit 1; \
	fi; exit $$code

deadcode:
	@out="$$($(RUN) deadcode $(PKGS))" || exit 1; \
	if [ -n "$$out" ]; then echo "$$out"; echo "Nothing reaches the functions above: drop them."; exit 1; fi

test:
	$(RUN) go test -race -shuffle=on $(PKGS)

# vuln needs the network, so CI runs it as its own job.
vuln:
	$(RUN) govulncheck $(PKGS)

fix:
	$(RUN) go mod tidy
	$(RUN) golangci-lint run --fix $(PKGS)

build:
	$(RUN) go build -o bin/rapide ./cmd/rapide

# golden rewrites the expected terminal output of the end-to-end tests.
# Review the diff: it is the user-visible output.
golden:
	$(RUN) go test ./e2e -update

# fakesut runs the fakesut scenarios by hand, e.g. make fakesut BUGS=wrong-total
fakesut:
	cd fakesut && FAKESUT_BUGS=$(BUGS) $(RUN) go run ../cmd/rapide run
