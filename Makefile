# aphelion-pr-bot test and check targets. Same tools and pins as the Makefile of
# aphelion-labs/aphelion. POSIX make (tested with GNU make).
.POSIX:

GO = go

# Tool pin: a dependency version, not a tunable value. Keep it equal to the pin in
# aphelion-labs/aphelion.
GOLANGCI_LINT_VERSION = v2.15.0

GOLANGCI_LINT = $(GO) run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

.PHONY: all build test lint fmt fmt-check vet check-file-length check clean

all: build

# Static binary with cgo off (ADR 0002).
build:
	CGO_ENABLED=0 $(GO) build -o bin/aphelion-pr-bot .

# The race detector needs cgo, so tests do not set CGO_ENABLED=0.
test:
	$(GO) test -race -coverprofile=coverage.out ./...

lint:
	$(GOLANGCI_LINT) run ./...

# Rewrites files with the formatters enabled in .golangci.yml (gofmt, gofumpt).
fmt:
	$(GOLANGCI_LINT) fmt

# Fails if any file would be reformatted.
fmt-check:
	@out=$$($(GOLANGCI_LINT) fmt --diff) || exit 1; \
	if [ -n "$$out" ]; then printf '%s\n' "$$out"; echo "fmt-check: run make fmt" >&2; exit 1; fi

vet:
	$(GO) vet ./...

check-file-length:
	scripts/check-file-length.sh

# Everything CI runs, except shellcheck. Run it before pushing.
check: fmt-check vet lint test check-file-length

clean:
	rm -rf bin coverage.out
