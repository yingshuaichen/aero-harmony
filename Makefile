BINARY := bin/aero-harmony
VERSION ?= 0.3.0
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all build test test-race cross-build clean

all: build

build:
	@mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/aero-harmony

test:
	go test ./...

test-race:
	go test -race -count=1 ./...

cross-build:
	@mkdir -p dist
	@for target in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64 windows/arm64; do \
		GOOS=$${target%/*}; GOARCH=$${target#*/}; EXT=""; \
		if [ "$$GOOS" = "windows" ]; then EXT=".exe"; fi; \
		echo "Building $$GOOS/$$GOARCH..."; \
		CGO_ENABLED=0 GOOS="$$GOOS" GOARCH="$$GOARCH" go build -trimpath -ldflags "$(LDFLAGS)" -o "dist/aero-harmony-$$GOOS-$$GOARCH$$EXT" ./cmd/aero-harmony; \
	done

clean:
	rm -rf bin dist
