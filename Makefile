GO ?= go

.PHONY: build test test-js vet check clean

build:
	@mkdir -p bin
	$(GO) build -trimpath -ldflags "-s -w" -o bin/workspace-mcp ./cmd/workspace-mcp
	$(GO) build -trimpath -ldflags "-s -w" -o bin/review ./cmd/review

test:
	$(GO) test ./...

test-js:
	node userscripts/task-summary.test.js

vet:
	$(GO) vet ./...

check: vet test test-js build

clean:
	rm -rf bin
