SHELL := /usr/bin/env bash

ROOT_DIR := $(abspath $(dir $(lastword $(MAKEFILE_LIST))))
TOOLS_DIR := $(ROOT_DIR)/tools
PORTAL_DIR := $(ROOT_DIR)/portal
VNC_PORTAL_DIR := $(PORTAL_DIR)/server
BUILD_DIR := $(ROOT_DIR)/build
INSTALLERS_DIR := $(PORTAL_DIR)/installers
VM_MANAGER_CONFIG ?= $(ROOT_DIR)/config/portal.yaml
GO ?= go

NAME ?=
SOURCE ?=
ISO ?=
ROLE ?= default
VM_ARGS ?=

.DEFAULT_GOAL := help

.PHONY: help init preflight portal-deps build ntpilot-mcp ntpilot-cli installers busbip-sample test test-portal \
	test-mcp-unit test-mcp-external test-mcp \
	fmt fmt-go fmt-js fmt-cpp fmt-check vet clean portal-start portal-stop portal-restart \
	portal-status network-up network-down network-status vm-create vm-clone

help:
	@echo "NTPilot monorepo targets:"
	@echo "  init                 Prepare a fresh clone: submodules, portal deps, installers"
	@echo "  build                Build MCP, guest installers, and CLIs"
	@echo "  ntpilot-mcp          Build the NTPilot MCP server for Linux"
	@echo "  ntpilot-cli          Build the config-aware NTPilot command-line client"
	@echo "  installers           Build and stage unattended guest installer ZIPs"
	@echo "  test                 Run portal and all MCP tests"
	@echo "  test-portal          Run portal syntax and snapshot tests"
	@echo "  test-mcp-unit        Run offline MCP tests"
	@echo "  test-mcp-external    Reset the lab and run live MCP tests"
	@echo "  test-mcp             Run offline and live MCP tests"
	@echo "  portal-{start,stop,restart,status}"
	@echo "    optional: VM_MANAGER_CONFIG=/path/to/portal.yaml"
	@echo "  network-{up,down,status}"
	@echo "  vm-create NAME=name ISO=ISOs/windows.iso ROLE=debugger [VM_ARGS='...']"
	@echo "  vm-clone SOURCE=existing NAME=clone"

# Host tools init itself needs, and the ones the lab needs at run time. Neither
# set can be installed from here (they are distro packages, and QEMU wants
# root), so init names what is missing: the build set up front rather than
# failing partway through, the runtime set as a warning, since building and
# testing the repo does not need QEMU.
INIT_BUILD_TOOLS := git npm node $(GO) cmake x86_64-w64-mingw32-g++-posix curl python3
INIT_RUNTIME_TOOLS := qemu-img qemu-system-x86_64

.PHONY: preflight
preflight:
	@missing=""; \
	for tool in $(INIT_BUILD_TOOLS); do \
		command -v "$$tool" >/dev/null 2>&1 || missing="$$missing $$tool"; \
	done; \
	if [ -n "$$missing" ]; then \
		echo "error: these tools are needed to build the project but are not on PATH:$$missing" >&2; \
		exit 1; \
	fi; \
	missing=""; \
	for tool in $(INIT_RUNTIME_TOOLS); do \
		command -v "$$tool" >/dev/null 2>&1 || missing="$$missing $$tool"; \
	done; \
	if [ -n "$$missing" ]; then \
		echo "-> [WARNING] not on PATH:$$missing — needed to create and run VMs, not to build or test"; \
	fi

# Everything a fresh clone needs before the portal can create a VM or the tests
# can run. The guest installer ZIPs matter here: vm-create attaches them as the
# unattended install drive, and the portal calls vm-create directly, so a
# missing ZIP silently produces a VM with no agents on it. The busbip sample is
# the USB simulator the live MCP tests look for in tools/build. ISOs/ and vms/
# are gitignored, so a clone starts without them.
init: preflight
	git submodule update --init --recursive
	npm ci --prefix "$(VNC_PORTAL_DIR)"
	mkdir -p "$(ROOT_DIR)/ISOs" "$(ROOT_DIR)/vms" "$(BUILD_DIR)"
	$(MAKE) installers-ensure
	$(MAKE) busbip-sample
	@echo ""
	@echo "init complete. What it deliberately leaves to you:"
	@echo "  - make network-up            creates the lab bridge; run as the lab user with sudo rights (docs/network.md)"
	@echo "  - ISOs/                      drop a Windows ISO in here"
	@echo "  - config/portal.yaml         seeded on the first portal start, then edit the credentials"
	@echo "  - config/live.yaml           only for live MCP runs; copy docs/configs/ntpilot-mcp-config-sample.yaml and fill in the lab"

portal-deps: $(VNC_PORTAL_DIR)/node_modules

$(VNC_PORTAL_DIR)/node_modules: $(VNC_PORTAL_DIR)/package-lock.json $(VNC_PORTAL_DIR)/package.json
	npm ci --prefix "$(VNC_PORTAL_DIR)"

build:
	$(MAKE) -C "$(TOOLS_DIR)" GO="$(GO)" build
	$(MAKE) installers-sync
	$(MAKE) busbip-sample

ntpilot-mcp:
	$(MAKE) -C "$(TOOLS_DIR)" GO="$(GO)" ntpilot-mcp-linux-x64 ntpilot-mcp-linux-arm64

ntpilot-cli:
	$(MAKE) -C "$(TOOLS_DIR)" GO="$(GO)" ntpilot-cli

installers:
	$(MAKE) -C "$(TOOLS_DIR)" GO="$(GO)" installers
	$(MAKE) installers-sync

# init has to be re-runnable, and building the installers cross-compiles and
# downloads ~35 MB, so only build when a ZIP is actually missing. Rebuild
# explicitly with `make installers` after changing the guest agents.
.PHONY: installers-ensure
installers-ensure:
	@if [[ -f "$(INSTALLERS_DIR)/debugger-installer.zip" && -f "$(INSTALLERS_DIR)/debuggee-installer.zip" ]]; then \
		echo "-> guest installer ZIPs already staged in $(INSTALLERS_DIR) (make installers rebuilds them)"; \
	else \
		$(MAKE) installers; \
	fi

.PHONY: installers-sync
installers-sync:
	mkdir -p "$(INSTALLERS_DIR)"
	install -m 0644 "$(TOOLS_DIR)/build/debugger-installer.zip" "$(INSTALLERS_DIR)/debugger-installer.zip"
	install -m 0644 "$(TOOLS_DIR)/build/debuggee-installer.zip" "$(INSTALLERS_DIR)/debuggee-installer.zip"

# tools/build is where tests.sh and the live Go tests look for the simulator
# (NTPILOT_SIMULATOR_PATH overrides it).
busbip-sample:
	mkdir -p "$(TOOLS_DIR)/build"
	cd "$(ROOT_DIR)/external/busbip" && GOOS=windows GOARCH=amd64 "$(GO)" build -buildvcs=false -o "$(TOOLS_DIR)/build/usbip-bulk.exe" ./cmd/bulk

test:
	$(MAKE) test-portal
	$(MAKE) test-mcp

test-portal:
	node --check "$(VNC_PORTAL_DIR)/server.js"
	npm test --prefix "$(VNC_PORTAL_DIR)"
	@while IFS= read -r file; do if head -n 1 "$$file" | grep -q bash; then bash -n "$$file" || exit 1; else node --check "$$file" || exit 1; fi; done < <(find portal/bin -type f | sort)

test-mcp-unit:
	"$(TOOLS_DIR)/scripts/tests.sh" --unit
	@while IFS= read -r file; do bash -n "$$file" || exit 1; done < <(find tools/scripts -type f -name '*.sh' | sort)

test-mcp-external:
	"$(TOOLS_DIR)/scripts/tests.sh" --external --reset

test-mcp:
	$(MAKE) test-mcp-unit
	$(MAKE) test-mcp-external


fmt: fmt-go fmt-cpp fmt-js

fmt-go:
	$(MAKE) -C "$(TOOLS_DIR)" GO="$(GO)" fmt

# clang-format has no ignore file before v18, so the vendored third_party
# sources are excluded by not being named rather than by configuration. Each
# recipe line is its own shell, so the guard and the work share one.
CPP_SOURCES = find "$(TOOLS_DIR)/native/dbgeng-rest/src" "$(TOOLS_DIR)/native/dbgeng-rest/include" \
	"$(TOOLS_DIR)/native/dbgeng-rest/tests" -type f \( -name '*.cpp' -o -name '*.h' \) -print0

fmt-cpp:
	@if command -v clang-format >/dev/null; then \
		$(CPP_SOURCES) | xargs -0 clang-format -i --style=file; \
	else \
		echo "clang-format is not installed; skipping fmt-cpp" >&2; \
	fi

fmt-js: portal-deps
	npm run format --prefix "$(VNC_PORTAL_DIR)"

# What CI should run: reports drift instead of rewriting the tree. Unlike
# fmt-cpp this refuses to pass when clang-format is missing, a check that
# silently skips is worse than no check.
fmt-check: portal-deps
	npm run format:check --prefix "$(VNC_PORTAL_DIR)"
	@command -v clang-format >/dev/null || { echo "clang-format is required for fmt-check" >&2; exit 1; }
	$(CPP_SOURCES) | xargs -0 clang-format --dry-run --Werror --style=file

vet:
	$(MAKE) -C "$(TOOLS_DIR)" GO="$(GO)" vet

clean:
	$(MAKE) -C "$(TOOLS_DIR)" clean
	mkdir -p "$(BUILD_DIR)"
	find "$(BUILD_DIR)" -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +

portal-start: portal-deps
	NTPILOT_ROOT="$(ROOT_DIR)" "$(PORTAL_DIR)/bin/vm-server" start --config "$(abspath $(VM_MANAGER_CONFIG))"

portal-stop:
	NTPILOT_ROOT="$(ROOT_DIR)" "$(PORTAL_DIR)/bin/vm-server" stop

portal-restart: portal-deps
	NTPILOT_ROOT="$(ROOT_DIR)" "$(PORTAL_DIR)/bin/vm-server" restart --config "$(abspath $(VM_MANAGER_CONFIG))"

portal-status:
	NTPILOT_ROOT="$(ROOT_DIR)" "$(PORTAL_DIR)/bin/vm-server" status

network-up:
	"$(PORTAL_DIR)/bin/net-manager" create

network-down:
	"$(PORTAL_DIR)/bin/net-manager" delete

network-status:
	"$(PORTAL_DIR)/bin/net-manager" status

vm-create:
	@test -n "$(NAME)" || { echo "error: NAME is required" >&2; exit 2; }
	@test -n "$(ISO)" || { echo "error: ISO is required" >&2; exit 2; }
	@if [[ "$(ROLE)" == debugger || "$(ROLE)" == debuggee ]]; then $(MAKE) installers; fi
	NTPILOT_ROOT="$(ROOT_DIR)" "$(PORTAL_DIR)/bin/vm-create" "$(NAME)" "$(ISO)" --role "$(ROLE)" $(VM_ARGS)

vm-clone:
	@test -n "$(SOURCE)" || { echo "error: SOURCE is required" >&2; exit 2; }
	@test -n "$(NAME)" || { echo "error: NAME is required" >&2; exit 2; }
	NTPILOT_ROOT="$(ROOT_DIR)" "$(PORTAL_DIR)/bin/vm-clone" $(VM_ARGS) "$(SOURCE)" "$(NAME)"
