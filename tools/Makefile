GO ?= /usr/local/go/bin/go
BUILD_DIR ?= build

# The rules for these write real files but list no prerequisites, so without
# .PHONY make calls them up to date the moment the file exists and hands back a
# binary built from older sources. Declaring them phony runs the recipe every
# time; `go build` and cmake do their own staleness checks, so a rebuild with
# nothing to do stays cheap.
BINARIES := \
	$(BUILD_DIR)/ntpilot-mcp-linux-arm64 \
	$(BUILD_DIR)/ntpilot-mcp-linux-x64 \
	$(BUILD_DIR)/winexec-cli \
	$(BUILD_DIR)/windbg-cli \
	$(BUILD_DIR)/ntpilot-cli \
	$(BUILD_DIR)/windbgremote.exe \
	$(BUILD_DIR)/winexecutor.exe

.PHONY: all build test fmt vet clean installers \
	ntpilot-mcp-linux-arm64 ntpilot-mcp-linux-x64 winexec-cli windbg-cli \
	ntpilot-cli windbgremote-windows-x64 winexecutor-windows-x64 \
	$(BINARIES)

all: fmt test build

fmt:
	$(GO) fmt ./...

vet:
	$(GO) vet ./...

test:
	./scripts/tests.sh

build: installers ntpilot-mcp-linux-arm64 ntpilot-mcp-linux-x64 ntpilot-cli winexec-cli windbg-cli windbgremote-windows-x64 winexecutor-windows-x64

installers:
	./scripts/build-installers.sh

ntpilot-mcp-linux-arm64: $(BUILD_DIR)/ntpilot-mcp-linux-arm64

ntpilot-mcp-linux-x64: $(BUILD_DIR)/ntpilot-mcp-linux-x64
winexec-cli: $(BUILD_DIR)/winexec-cli
windbg-cli: $(BUILD_DIR)/windbg-cli
ntpilot-cli: $(BUILD_DIR)/ntpilot-cli
windbgremote-windows-x64: $(BUILD_DIR)/windbgremote.exe
winexecutor-windows-x64: $(BUILD_DIR)/winexecutor.exe

$(BUILD_DIR)/ntpilot-mcp-linux-arm64:
	mkdir -p $(BUILD_DIR)
	GOOS=linux GOARCH=arm64 $(GO) build -buildvcs=false -o $@ ./cmd/ntpilot-mcp

$(BUILD_DIR)/ntpilot-mcp-linux-x64:
	mkdir -p $(BUILD_DIR)
	GOOS=linux GOARCH=amd64 $(GO) build -buildvcs=false -o $@ ./cmd/ntpilot-mcp

$(BUILD_DIR)/winexec-cli:
	mkdir -p $(BUILD_DIR)
	$(GO) build -buildvcs=false -o $@ ./cmd/winexec-cli

$(BUILD_DIR)/windbg-cli:
	mkdir -p $(BUILD_DIR)
	$(GO) build -buildvcs=false -o $@ ./cmd/windbg-cli

$(BUILD_DIR)/ntpilot-cli:
	mkdir -p $(BUILD_DIR)
	$(GO) build -buildvcs=false -o $@ ./cmd/ntpilot-cli

$(BUILD_DIR)/windbgremote.exe:
	mkdir -p $(BUILD_DIR)
	GOOS=windows GOARCH=amd64 $(GO) build -buildvcs=false -o $@ ./cmd/windbgremote

$(BUILD_DIR)/winexecutor.exe:
	mkdir -p $(BUILD_DIR)
	GOOS=windows GOARCH=amd64 $(GO) build -buildvcs=false -o $@ ./cmd/winexecutor

clean:
	mkdir -p $(BUILD_DIR)
	find "$(BUILD_DIR)" -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +
