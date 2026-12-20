BINARY := bin/sarcastic
PKG := ./cmd/sarcastic
UNAME_S := $(shell uname -s)
ifeq ($(UNAME_S),Darwin)
GO_LDFLAGS ?= -linkmode=external
endif

.PHONY: all build test test-race vet fmt run clean

all: vet test build

build:
	@mkdir -p bin
	go build -ldflags="$(GO_LDFLAGS)" -o $(BINARY) $(PKG)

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
