BINARY  := flycode
VERSION ?= 0.1.0
LDFLAGS := -X main.Version=$(VERSION)

.PHONY: all build install run test test-all vet fmt fmt-check smoke clean

all: build

## build: compile ./flycode with the version stamped in
build:
	go build -buildvcs=false -ldflags "$(LDFLAGS)" -o $(BINARY) .

## install: go install into $GOBIN (module: github.com/zzfly256/flycode)
install:
	go install -buildvcs=false -ldflags "$(LDFLAGS)" .

## run: build then start the TUI; pass a prompt via ARGS="..."
run: build
	./$(BINARY) $(ARGS)

## test: unit tests, skipping tests that call real model APIs
test:
	go test -count=1 -skip 'TestLive' ./...

## test-all: includes live API tests (requires a real ~/.flycode/config.json)
test-all:
	go test -count=1 ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

fmt-check:
	@test -z "$$(gofmt -l .)" || { echo "gofmt required:"; gofmt -l .; exit 1; }

## smoke: hermetic PTY smoke test (no network)
smoke: build
	python3 test/tui_smoke.py --binary ./$(BINARY)

clean:
	rm -f $(BINARY)
