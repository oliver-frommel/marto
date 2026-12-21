BINARY := bin/marto
PKG := ./cmd/marto
UNAME_S := $(shell uname -s)
ifeq ($(UNAME_S),Darwin)
GO_LDFLAGS ?= -linkmode=external
endif

.PHONY: all build build-agent build-sim test test-race vet fmt run clean

all: vet test build build-agent build-sim

build:
	@mkdir -p bin
	go build -ldflags="$(GO_LDFLAGS)" -o $(BINARY) $(PKG)

build-agent:
	@mkdir -p bin
	go build -ldflags="$(GO_LDFLAGS)" -o bin/marto-agent ./cmd/marto-agent

build-sim:
	@mkdir -p bin
	go build -ldflags="$(GO_LDFLAGS)" -o bin/idrac-sim ./cmd/idrac-sim

test:
	go test -ldflags="$(GO_LDFLAGS)" -v ./...

test-race:
	go test -race -count=1 ./...

vet:
	go vet ./...

fmt:
	gofmt -s -w .

run: build
	./$(BINARY) --listen :6385

clean:
	rm -rf bin coverage.out
