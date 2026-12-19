.PHONY: verify fmt-check vet test build golden fakesut

# verify is the one command that proves a change: formatting, vet, unit tests
# and the end-to-end tests that run rapide against fakesut.
verify: fmt-check vet test

fmt-check:
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "gofmt needed on:"; echo "$$out"; exit 1; fi

vet:
	go vet ./...

test:
	go test -race ./...

build:
	go build -o bin/rapide ./cmd/rapide

# golden rewrites the expected terminal output of the end-to-end tests.
# Review the diff: it is the user-visible output.
golden:
	go test ./e2e -update

# fakesut runs the fakesut scenarios by hand, e.g. make fakesut BUGS=wrong-total
fakesut:
	cd fakesut && FAKESUT_BUGS=$(BUGS) go run ../cmd/rapide run
