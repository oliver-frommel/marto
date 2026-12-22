BINARY := bin/marto
PKG := ./cmd/marto
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
UNAME_S := $(shell uname -s)
ifeq ($(UNAME_S),Darwin)
GO_LDFLAGS ?= -linkmode=external
endif
BUILD_LDFLAGS := $(GO_LDFLAGS) -X main.version=$(VERSION) -X main.commit=$(COMMIT)

.PHONY: all build build-agent build-sim build-iso test test-race vet fmt run clean

all: vet test build build-agent build-sim

build:
	@mkdir -p bin
	go build -ldflags="$(BUILD_LDFLAGS)" -o $(BINARY) $(PKG)

build-agent:
	@mkdir -p bin
	go build -ldflags="$(BUILD_LDFLAGS)" -o bin/marto-agent ./cmd/marto-agent

build-sim:
	@mkdir -p bin
	go build -ldflags="$(BUILD_LDFLAGS)" -o bin/idrac-sim ./cmd/idrac-sim

build-iso:
	@mkdir -p bin
	docker build --output type=local,dest=./bin -f deploy/ramdisk/Containerfile.iso .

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
