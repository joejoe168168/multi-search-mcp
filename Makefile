GO ?= go
VERSION ?= 0.1.0
LDFLAGS := -s -w -X main.version=$(VERSION)

build:
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/searchhub ./cmd/searchhub

test:
	$(GO) test -race ./...

# Cross-compile release binaries (pure Go, no cgo).
release:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/searchhub-linux-amd64 ./cmd/searchhub
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/searchhub-linux-arm64 ./cmd/searchhub
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/searchhub-darwin-arm64 ./cmd/searchhub
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/searchhub-windows-amd64.exe ./cmd/searchhub

.PHONY: build test release
