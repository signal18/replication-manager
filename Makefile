VERSION = $(shell git describe --abbrev=0 --tags)
FULLVERSION = $(shell git describe --tags)
BUILD = $(shell date +%FT%T%z)
OS = $(shell uname -s | tr '[A-Z]' '[a-z]')
ARCH ?= amd64
BIN = replication-manager
BINDIR = build/binaries
BIN-OSC = $(BIN)-osc
BIN-TST = $(BIN)-tst
BIN-PRO = $(BIN)-pro
BIN-CLI = $(BIN)-cli
BIN-ARB = $(BIN)-arb
BIN-EMBED = $(BIN)

PROTO_DIR = signal18/replication-manager/v3
WITH_REACT = ON

# One build (#2444, doc/implementation/build/ONE_BUILD.md): the server is linked ONCE, as
# $(BINDIR)/$(BIN), with everything compiled in. The old flavour targets (osc, tst, pro,
# emb, *-basedir) are symlinks to that binary, named after the install profile they select
# at run time (replication-manager-osc -> osc defaults, -pro -> pro defaults, -emb -> pro
# defaults + embedded layout, -basedir -> tarball layout; the program name is the symlink's).
# No -X server.With... linker flag exists any more.
SERVER_LDFLAGS = -X github.com/signal18/replication-manager/server.Version=$(VERSION) -X github.com/signal18/replication-manager/server.FullVersion=$(FULLVERSION) -X github.com/signal18/replication-manager/server.Build=$(BUILD) $(if $(PLUGIN_RELEASE_LINE),-X github.com/signal18/replication-manager/server.ReleaseLine=$(PLUGIN_RELEASE_LINE))

.PHONY: all bin server non-cgo tar react osc osc-bin osc-basedir \
        tst tst-basedir pro pro-bin pro-basedir cli arb emb \
        plugins plugin-keys plugin-sigs plugins-enterprise plugin-push plugin-repo-init plugins-clean \
        clean proto repos modulesets modulesets-check

all: cli bin arb

bin: osc tst pro emb

non-cgo: cli bin arb plugins

tar: osc-basedir tst-basedir pro-basedir

react:
	$(Building react frontend $(REACT))
	@if [ $(WITH_REACT) = "ON" ]; then rm -rf ./share/dashboard/assets; npm --prefix=./share/dashboard_react install; npm --prefix=./share/dashboard_react run build; cp -rp ./share/dashboard_react/dist/* ./share/dashboard/; fi

# repos regenerates share/repo/repos.json (the embedded docker image tag catalog
# used as the fallback when no back-office repos.json has been pushed). It is
# network-dependent (Docker Hub) and needs jq, so it is NOT part of the default
# build — run it in CI/release or manually. Mirrors the BO generate-docker-repos.sh.
repos:
	./scripts/updaterepo.sh

# modulesets decompiles the collector's exports share/opensvc/moduleset_<name>.json (never edited
# here) into their read-only copy share/opensvc/modulesets/<name>, and writes the links and the
# manifest of the configurator overlay share/configurator/overlay (tools/moduleset,
# doc/implementation/cluster/configurator/OVERLAY.md); modulesets-check fails when either is not
# what modulesets writes.
modulesets:
	go run ./tools/moduleset decompile

modulesets-check:
	go run ./tools/moduleset check

# The one server binary. The dashboard is embedded, so react comes first.
server: react
	env CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH) go build -v --tags "server" --ldflags "-extldflags '-static' -w -s $(SERVER_LDFLAGS)" $(LDFLAGS) -o $(BINDIR)/$(BIN)

# The flavour names: relative symlinks to the one binary in the same directory. A process
# started through one carries the symlink's name in its argv[0] (the profile) and in ps.
emb: server
	ln -sfn $(BIN) $(BINDIR)/$(BIN)-emb

osc: osc-bin plugins

osc-bin: server
	ln -sfn $(BIN) $(BINDIR)/$(BIN-OSC)

osc-basedir: server
	ln -sfn $(BIN) $(BINDIR)/$(BIN-OSC)-basedir

tst: server
	ln -sfn $(BIN) $(BINDIR)/$(BIN-TST)

tst-basedir: server
	ln -sfn $(BIN) $(BINDIR)/$(BIN-TST)-basedir

pro: pro-bin plugins

pro-bin: server
	ln -sfn $(BIN) $(BINDIR)/$(BIN-PRO)

pro-basedir: server
	ln -sfn $(BIN) $(BINDIR)/$(BIN-PRO)-basedir

cli:
	env CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH)  go build -v --tags "clients" --ldflags "-w -s -X github.com/signal18/replication-manager/clients.Version=$(VERSION) -X github.com/signal18/replication-manager/clients.FullVersion=$(FULLVERSION) -X github.com/signal18/replication-manager/clients.Build=$(BUILD)"  $(LDFLAGS) -o $(BINDIR)/$(BIN-CLI)
	mkdir -p ./share/dashboard/static/configurator/bin
	cp $(BINDIR)/$(BIN-CLI) ./share/dashboard/static/configurator/bin/$(BIN-CLI)

arb:
	env CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH)  go build -v --tags "arbitrator" --ldflags "-w -s -X github.com/signal18/replication-manager/arbitrator.Version=$(VERSION) -X github.com/signal18/replication-manager/arbitrator.FullVersion=$(FULLVERSION) -X github.com/signal18/replication-manager/arbitrator.Build=$(BUILD)"   $(LDFLAGS) -o $(BINDIR)/$(BIN-ARB)

# ---- External log-tailer plugins --------------------------------------------
# Each subdirectory under plugins/logs/ that contains a main.go
# is built as a standalone plugin binary under build/plugins/.
#
# Usage:  make plugins
#         make plugins GOOS=linux GOARCH=amd64

PLUGIN_SRC_DIRS := $(shell find plugins/logs -mindepth 2 -maxdepth 2 -name "main.go" -exec dirname {} \; 2>/dev/null)
# plugin-licence carries one seat's licence URI: built per seat by `make plugin-licence`, never
# by `make plugins` (a build without a URI raises ERR00122).
PLUGIN_NAMES    := $(filter-out plugin-licence,$(notdir $(PLUGIN_SRC_DIRS)))
# Common sources shared by all plugins — any change here triggers a full rebuild.
PLUGIN_COMMON_SRCS := $(wildcard plugins/logs/*.go) $(wildcard plugins/logs/wire/*.go)
PLUGIN_BINDIR   := build/plugins

# Replication plugins (#2015): long-running, supervised by replication-manager; each one a Go
# module of its own under plugins/replication/<name>/, built as replplugin-<name>.
REPLPLUGIN_SRC_DIRS := $(shell find plugins/replication -mindepth 2 -maxdepth 2 -name "go.mod" ! -path "plugins/replication/cdc/*" -exec dirname {} \; 2>/dev/null)
REPLPLUGIN_NAMES    := $(addprefix replplugin-,$(notdir $(REPLPLUGIN_SRC_DIRS)))

# Archive plugins (#2091): an archive engine embedded (archiveplugin-plakar: plakar's kloset),
# run once per operation; each one a Go module of its own under plugins/archives/<name>/,
# built as archiveplugin-<name>, so its dependencies never enter replication-manager's go.mod.
ARCHPLUGIN_SRC_DIRS := $(shell find plugins/archives -mindepth 2 -maxdepth 2 -name "go.mod" -exec dirname {} \; 2>/dev/null)
ARCHPLUGIN_NAMES    := $(addprefix archiveplugin-,$(notdir $(ARCHPLUGIN_SRC_DIRS)))

# Every public plugin the build signs and publishes, all families: log, replication, archive. One
# list for plugin-sigs and plugin-push, so a family built is a family published (v4.0.3 published
# the log plugins only); share/scripts/plugin_publish_set.sh checks the published set against the
# built one.
PLUGIN_SIGNED_NAMES := $(PLUGIN_NAMES) $(REPLPLUGIN_NAMES) $(ARCHPLUGIN_NAMES)

# Wire protocol version — read directly from source so it never drifts.
# Bump WireVersion in wire.go only when the stdin/stdout JSON protocol changes.
WIRE_VERSION := $(shell grep -m1 'WireVersion = ' plugins/logs/wire/wire.go | awk '{print $$NF}')
# The orchestrator executables' contract version (OrchestratorWireVersion, plugins/signature), read
# from source the same way: the build signs an orchestrator executable only for this wire.
ORCHESTRATOR_WIRE_VERSION := $(shell sed -n 's/^const OrchestratorWireVersion = \([0-9][0-9]*\).*/\1/p' plugins/signature/pluginsig.go 2>/dev/null)
# The plugin set's wire (PluginSetWireVersion, plugins/signature), read from source: it names the
# published set, wire-v<N>/. One number for the whole set, raised by one whenever ANY family's wire
# goes up (log, replication, archive, snapshot, orchestrator, assistant), never a second set name
# beside it: every release of a line and set wire shares one set directory, replaced at each publish,
# so the releases of the older set wire keep their set and their release symlinks, and a release of
# the newer set wire publishes beside it with its symlink pointing there; the nightly too (the
# signer's release-lines.json embeddedWires entry of the line names the first nightly build of each
# set wire: update it with the bump, the back office delivers each instance the set of its own
# wire). Empty (a branch without the constant): the log wire alone, as before. A source that
# declares the constant and gives no number here stops every target that names the set
# (PLUGIN_SET_WIRE_GUARD).
PLUGIN_SET_WIRE_VERSION := $(shell sed -n 's/^const PluginSetWireVersion = \([0-9][0-9]*\).*/\1/p' plugins/signature/pluginsig.go 2>/dev/null)
PLUGIN_SET_WIRE := wire-v$(if $(PLUGIN_SET_WIRE_VERSION),$(PLUGIN_SET_WIRE_VERSION),$(WIRE_VERSION))
PLUGIN_SET_WIRE_GUARD = if grep -q 'PluginSetWireVersion' plugins/signature/pluginsig.go 2>/dev/null && ! printf '%s\n' "$(PLUGIN_SET_WIRE_VERSION)" | grep -qx '[0-9][0-9]*'; then \
	echo "ERROR: no plugin set wire read from plugins/signature/pluginsig.go (const PluginSetWireVersion = N): the plugin set has no name" >&2; exit 1; fi

# Standalone plugin signing tool — no repman-server dependency.
PLUGIN_SIGNER_BIN := build/tools/plugin-signer

# Every plugin build is reproducible (#2519): no absolute build path, no VCS stamp and no Go build ID
# (-ldflags -buildid=, it hashes build-environment inputs) in the binary. Each plugin carries its
# own signature (embedded by plugin-sigs, plugins/signature), so an instance runs a plugin of any
# build of the same wire; reproducible builds still let anyone check a binary against its source.
PLUGIN_BUILD_FLAGS := -trimpath -buildvcs=false
# ... and the same Go toolchain: the exact version of go.mod's go line, whatever Go the builder
# has (the package runner's setup-go and the images' golang:1.26 can be two patch releases apart);
# Go downloads it when it differs (GOTOOLCHAIN, golang.org/toolchain).
# (keep go.mod's go line a full release, go 1.26.10: GOTOOLCHAIN needs a release name)
PLUGIN_GO_TOOLCHAIN := go$(shell awk '/^go /{print $$2; exit}' go.mod)

# ---- Plugin signing keys & distribution repo --------------------------------
# PLUGIN_SIGNER_REPO layout (per OS/arch, per wire protocol version):
#
#   replication-manager-plugin-signer/
#   ├── plugin-signing.key                        (private — never leaves CI)
#   ├── plugin-signing.pub                        (public  — deployed to repman servers)
#   ├── plugins/
#   │   ├── linux-amd64/
#   │   │   └── wire-v1/
#   │   │       ├── plugin-connection-storm        (signature embedded in the binary)
#   │   │       └── plugin-slow-query-regression ...
#   │   ├── linux-arm64/
#   │   │   └── wire-v1/ ...
#   │   └── darwin-arm64/
#   │       └── wire-v1/ ...
#   └── linux-amd64/
#       └── replication-manager-v3.2.1 -> ../plugins/linux-amd64/wire-v1/
#
# The back office reads the repman version and OS/arch of the server, resolves
# the symlink, and downloads the entire wire-v<N>/ directory into
# .pull/<cluster>/plugins/.
#
# Set PLUGIN_SIGNER_USER + PLUGIN_SIGNER_TOKEN (GitHub PAT, repo:read+write)
# in the environment to fetch keys AND push built binaries (not on the make command line:
# a command line is readable by every local user in ps).
# Without credentials a fresh local keypair is generated — dev builds still
# get signed plugins, just with a local key.

PLUGIN_SIGNER_REPO  ?= https://github.com/signal18/replication-manager-plugin-signer
PLUGIN_SIGNER_USER  ?=
PLUGIN_SIGNER_TOKEN ?=
# The credentials reach git through the environment only, never a command line or a URL: a
# value expanded into a recipe is readable by every local user in ps during the build, and a
# token inside a clone URL stays in .git/config. SIGNER_GIT hands them to git through a
# credential helper that reads the environment: its text holds the variable names, not values.
export PLUGIN_SIGNER_USER PLUGIN_SIGNER_TOKEN
SIGNER_GIT = git -c credential.helper= -c 'credential.helper=!f() { test "$$1" = get || exit 0; echo "username=$$PLUGIN_SIGNER_USER"; echo "password=$$PLUGIN_SIGNER_TOKEN"; }; f'
PLUGIN_PUSH         ?= OFF
PLUGIN_KEY_DIR      ?= $(HOME)/.replication-manager
PLUGIN_SIGNING_KEY  ?= $(PLUGIN_KEY_DIR)/plugin-signing.key
PLUGIN_SIGNING_PUB  ?= $(PLUGIN_KEY_DIR)/plugin-signing.pub
PLUGIN_SIG_DIR      := share/plugins

# Combined OS-arch string used as the per-platform subdirectory in the signer repo.
PLUGIN_PLATFORM     := $(OS)-$(ARCH)

# Temporary clone of the signer repo — populated by plugin-keys, reused by plugin-push.
PLUGIN_SIGNER_CLONE := $(abspath $(PLUGIN_KEY_DIR)/signer-repo)

# ---- Publishing channel -----------------------------------------------------
# release (default): binaries → plugins/<platform>/<line>/wire-v<N>/, version symlink
#                    keyed by the base tag (VERSION). Cut on tagged release builds.
# nightly          : binaries → plugins/<platform>/<line>/nightly/wire-v<N>/, OVERWRITTEN
#                    every develop build — one "latest" set per wire version. No
#                    per-commit dirs and no version symlink. The back office delivers
#                    a nightly image exactly like a release, but instead of resolving
#                    the exact version it picks the nightly set (the newest
#                    nightly/wire-v<N>/). The :nightly image is a moving tag, so a
#                    nightly container is expected to run the latest image. Never
#                    clobbers release wire-v<N>/.
#
# Release line: each line publishes under its own directory, plugins/<platform>/<line>/, so a
# build of one line never overwrites (rm -rf) the set another line's instances receive, even
# at the same wire version (3.1.53 and 4.0.1 both publish log-plugin wire 4). The 3.1 line
# (develop) keeps the original paths, plugins/<platform>/[nightly/]wire-v<N>/; this branch is
# the 4.0 line. The release symlink and the signer's release-lines.json point at the line's dir,
# which the back office follows. Change it with the branch, never per build.
PLUGIN_RELEASE_LINE  ?= 4.0
PLUGIN_LINE_PREFIX   := $(if $(PLUGIN_RELEASE_LINE),$(PLUGIN_RELEASE_LINE)/)
# Embedded-signature sets (T34): a plugin that carries its signature is refused by every build of
# repman before it (they verify the .sig their own release shipped), so these sets are published in
# their own directories, <line>/embedded/[nightly/]wire-v<N>/, never in a directory an older instance
# resolves to (<line>/[nightly/]wire-v<N>/, the release symlinks of the releases before). The back
# office resolves an instance to them only when its build reads the embedded signature
# (dbaas-portal inject_plugins.sh).
PLUGIN_SIGNATURE_DIR := embedded/
PLUGIN_CHANNEL       ?= release
ifeq ($(PLUGIN_CHANNEL),nightly)
  PLUGIN_PUBLISH_SUBDIR  := $(PLUGIN_LINE_PREFIX)$(PLUGIN_SIGNATURE_DIR)nightly/$(PLUGIN_SET_WIRE)
  PLUGIN_SYMLINK_VERSION :=
else
  PLUGIN_PUBLISH_SUBDIR  := $(PLUGIN_LINE_PREFIX)$(PLUGIN_SIGNATURE_DIR)$(PLUGIN_SET_WIRE)
  PLUGIN_SYMLINK_VERSION := $(VERSION)
endif

# The set directory this build publishes into, under plugins/<platform>/ (share/scripts/tests/plugin_publish_set).
.PHONY: plugin-set-dir
plugin-set-dir:
	@$(PLUGIN_SET_WIRE_GUARD); echo $(PLUGIN_PUBLISH_SUBDIR)

# plugins is always rebuilt unconditionally (.PHONY).
# Incremental builds are handled by Go's own build cache, which is more
# reliable than Make timestamp tracking (Docker COPY flattens all mtimes).
.PHONY: plugins
plugins: $(PLUGIN_SIGNER_BIN)
	@if [ "$(PLUGIN_PUSH)" = "ON" ] && [ "$(PLUGIN_ENTERPRISE)" != "ON" ]; then \
		echo "ERROR: PLUGIN_PUSH=ON publishes the plugin set: set PLUGIN_ENTERPRISE=ON too, or the"; \
		echo "  published set has no enterprise plugins and every subscriber loses them (#2519)"; \
		exit 1; \
	fi
	@mkdir -p $(PLUGIN_BINDIR)
	@for name in $(PLUGIN_NAMES); do \
		echo "Building plugin: $$name"; \
		env CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH) GOTOOLCHAIN=$(PLUGIN_GO_TOOLCHAIN) \
		  go build -v $(PLUGIN_BUILD_FLAGS) \
		    --ldflags "-extldflags '-static' -w -s -buildid=" \
		    -o $(PLUGIN_BINDIR)/$$name \
		    ./plugins/logs/$$name/... || exit 1; \
	done
	@for dir in $(REPLPLUGIN_SRC_DIRS); do \
		name=replplugin-$$(basename $$dir); \
		echo "Building replication plugin: $$name"; \
		(cd $$dir && env CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH) GOTOOLCHAIN=$(PLUGIN_GO_TOOLCHAIN) \
		  go build $(PLUGIN_BUILD_FLAGS) \
		    --ldflags "-extldflags '-static' -w -s -buildid=" \
		    -o $(CURDIR)/$(PLUGIN_BINDIR)/$$name .) || exit 1; \
	done
	@for dir in $(ARCHPLUGIN_SRC_DIRS); do \
		name=archiveplugin-$$(basename $$dir); \
		echo "Building archive plugin: $$name"; \
		(cd $$dir && env CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH) GOTOOLCHAIN=$(PLUGIN_GO_TOOLCHAIN) \
		  go build $(PLUGIN_BUILD_FLAGS) \
		    --ldflags "-extldflags '-static' -w -s -buildid=" \
		    -o $(CURDIR)/$(PLUGIN_BINDIR)/$$name .) || exit 1; \
	done
	$(MAKE) plugin-sigs plugins-enterprise
	@if [ "$(PLUGIN_PUSH)" = "ON" ]; then \
		$(MAKE) plugin-push || { echo "ERROR: plugin-push failed: the plugin set of this build is not published"; exit 1; }; \
	else \
		echo "PLUGIN_PUSH not ON -- skipping publish. Publishing is opt-in and single-owner:"; \
		echo "  only the tagged release build sets PLUGIN_PUSH=ON. All other builds skip."; \
	fi

# The licence plugin of one seat (#2309), its URI <company>.<expiry YYYYMM>.<seat> set at build
# time so the signature covers it, then signed with the key resolved by plugin-keys.
# Usage:  make plugin-licence LICENCE_URI=company.202612.1 [GOOS=linux GOARCH=amd64]
.PHONY: plugin-licence
plugin-licence: $(PLUGIN_SIGNER_BIN) plugin-keys
	@if [ -n "$(LICENCE_EXPIRY)" ]; then \
		echo "$(LICENCE_URI)" | grep -Eq '^[a-z0-9][a-z0-9-]*(\.[a-z0-9][a-z0-9-]*)+$$' || { echo "ERROR: with LICENCE_EXPIRY set, LICENCE_URI must be a lowercase dotted URI (domain.subdomain.zone)"; exit 1; }; \
		echo "$(LICENCE_EXPIRY)" | grep -Eq '^[0-9]{4}-[0-9]{2}-[0-9]{2}$$|^[0-9]{6}$$' || { echo "ERROR: LICENCE_EXPIRY must be YYYY-MM-DD or YYYYMM"; exit 1; }; \
	elif ! echo "$(LICENCE_URI)" | grep -Eq '^[a-z0-9][a-z0-9-]*\.[0-9]{6}\.[0-9]+$$'; then \
		echo "ERROR: set LICENCE_URI=<company>.<YYYYMM>.<seat>  (or, for a registered instance, LICENCE_URI=<domain.subdomain.zone> LICENCE_EXPIRY=<YYYY-MM-DD>)"; exit 1; \
	fi
	@mkdir -p $(PLUGIN_BINDIR) $(PLUGIN_SIG_DIR)
	env CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH) GOTOOLCHAIN=$(PLUGIN_GO_TOOLCHAIN) \
	  go build $(PLUGIN_BUILD_FLAGS) \
	    --ldflags "-extldflags '-static' -w -s -buildid= -X main.licenceURI=$(LICENCE_URI) -X main.licenceExpiry=$(LICENCE_EXPIRY)" \
	    -o $(PLUGIN_BINDIR)/plugin-licence \
	    ./plugins/logs/plugin-licence/...
	$(PLUGIN_SIGNER_BIN) sign --build-version "$(FULLVERSION)" --private-key "$(PLUGIN_SIGNING_KEY)" $(PLUGIN_BINDIR)/plugin-licence

# Rebuilt at every make, like plugins: Go's build cache makes it cheap. Built only when missing,
# a signer left by an older checkout stayed in a source tree and failed the new commands
# (check-key, --build-version): plugin-sigs failed after the plugins were rebuilt, so every
# public plugin of the build was left unsigned and refused, and no enterprise plugin was built.
# It runs on the build machine: built for that machine's system, never for the package's target
# (an arm64 package built on an x86 runner could not run it: Exec format error).
.PHONY: $(PLUGIN_SIGNER_BIN)
$(PLUGIN_SIGNER_BIN):
	@mkdir -p $(dir $(PLUGIN_SIGNER_BIN))
	env CGO_ENABLED=0 GOOS=$$(go env GOHOSTOS) GOARCH=$$(go env GOHOSTARCH) \
	  go build -v -o $(PLUGIN_SIGNER_BIN) ./tools/plugin-signer/...

# Bootstrap an empty signer repo: generate keypair, commit both keys, push.
# Run once before the first 'make plugins' with credentials.
plugin-repo-init: $(PLUGIN_SIGNER_BIN)
	@if [ -z "$$PLUGIN_SIGNER_USER" ] || [ -z "$$PLUGIN_SIGNER_TOKEN" ]; then \
		echo "ERROR: set PLUGIN_SIGNER_USER and PLUGIN_SIGNER_TOKEN"; exit 1; \
	fi
	@mkdir -p $(PLUGIN_KEY_DIR)
	@if [ ! -d "$(PLUGIN_SIGNER_CLONE)/.git" ]; then \
		echo "Cloning signer repo..."; \
		$(SIGNER_GIT) clone --quiet "$(PLUGIN_SIGNER_REPO)" "$(PLUGIN_SIGNER_CLONE)" 2>/dev/null || \
		  { mkdir -p "$(PLUGIN_SIGNER_CLONE)" && cd "$(PLUGIN_SIGNER_CLONE)" \
		    && git init && git remote add origin "$(PLUGIN_SIGNER_REPO)"; }; \
	fi; \
	if [ ! -f "$(PLUGIN_SIGNING_KEY)" ]; then \
		echo "Generating keypair..."; \
		$(PLUGIN_SIGNER_BIN) keygen \
			--private-key "$(PLUGIN_SIGNING_KEY)" \
			--public-key  "$(PLUGIN_SIGNING_PUB)"; \
	else \
		echo "Keys already present — reusing $(PLUGIN_KEY_DIR)"; \
	fi; \
	cp "$(PLUGIN_SIGNING_KEY)" "$(PLUGIN_SIGNER_CLONE)/plugin-signing.key"; \
	cp "$(PLUGIN_SIGNING_PUB)" "$(PLUGIN_SIGNER_CLONE)/plugin-signing.pub"; \
	cd "$(PLUGIN_SIGNER_CLONE)" && \
	git config user.email "ci@signal18.io" && \
	git config user.name  "replication-manager CI" && \
	git add plugin-signing.key plugin-signing.pub && \
	git diff --cached --quiet || \
	  git commit -m "init: add plugin signing keypair" && \
	$(SIGNER_GIT) -c http.postBuffer=104857600 push "$(PLUGIN_SIGNER_REPO)" HEAD:main && \
	echo "Signer repo initialised with keypair."

# Fetch or generate the plugin signing keypair.
# Leaves the repo clone in PLUGIN_SIGNER_CLONE for plugin-push to reuse.
#
# Priority:
#   1. Credentials set — clone/pull signer repo, copy keys.
#      Fails with a clear message if the repo is empty (run plugin-repo-init first).
#   2. Keys already present locally — reuse.
#   3. No credentials — generate a fresh local keypair (dev build).
plugin-keys: $(PLUGIN_SIGNER_BIN)
	@mkdir -p $(PLUGIN_KEY_DIR)
	@if [ -n "$$PLUGIN_SIGNER_USER" ] && [ -n "$$PLUGIN_SIGNER_TOKEN" ]; then \
		if [ ! -d "$(PLUGIN_SIGNER_CLONE)/.git" ]; then \
			echo "Cloning plugin signer repo..."; \
			$(SIGNER_GIT) clone --depth 1 --quiet "$(PLUGIN_SIGNER_REPO)" "$(PLUGIN_SIGNER_CLONE)"; \
		else \
			echo "Updating plugin signer repo..."; \
			cd "$(PLUGIN_SIGNER_CLONE)" && \
			  $(SIGNER_GIT) fetch --quiet "$(PLUGIN_SIGNER_REPO)" main && \
			  git merge --ff-only FETCH_HEAD --quiet 2>/dev/null || true; \
		fi; \
		if [ ! -f "$(PLUGIN_SIGNER_CLONE)/plugin-signing.key" ]; then \
			echo "ERROR: signer repo contains no keys yet."; \
			echo "  Run: make plugin-repo-init PLUGIN_SIGNER_USER=$(PLUGIN_SIGNER_USER) PLUGIN_SIGNER_TOKEN=<token>"; \
			exit 1; \
		fi; \
		cp "$(PLUGIN_SIGNER_CLONE)/plugin-signing.key" "$(PLUGIN_SIGNING_KEY)"; \
		cp "$(PLUGIN_SIGNER_CLONE)/plugin-signing.pub" "$(PLUGIN_SIGNING_PUB)"; \
		chmod 600 "$(PLUGIN_SIGNING_KEY)"; \
		echo "Keys fetched from signer repo [wire-v$(WIRE_VERSION)]"; \
	elif [ -f "$(PLUGIN_SIGNING_KEY)" ] && [ -f "$(PLUGIN_SIGNING_PUB)" ]; then \
		echo "Plugin signing keys already present — reusing $(PLUGIN_KEY_DIR)"; \
	else \
		echo "No credentials — generating local keypair with $(PLUGIN_SIGNER_BIN)"; \
		echo "Set PLUGIN_SIGNER_USER + PLUGIN_SIGNER_TOKEN to use the official Signal18 key."; \
		$(PLUGIN_SIGNER_BIN) keygen \
			--private-key "$(PLUGIN_SIGNING_KEY)" \
			--public-key  "$(PLUGIN_SIGNING_PUB)"; \
	fi

# Sign all built plugin binaries using the key resolved by plugin-keys: the signature, the
# plugin's name and its family's wire version are embedded in each binary (plugins/signature,
# doc/implementation/cluster/PLUGIN_EMBEDDED_SIGNATURE.md); no .sig file is written.
# The public key is copied into share/plugins/ so it is included in every
# package/Docker image and can be used for runtime signature verification.
plugin-sigs: plugin-keys
	@mkdir -p $(PLUGIN_SIG_DIR)
	@echo "Signing plugins (embedded signature) [log wire-v$(WIRE_VERSION), orchestrator wire $(ORCHESTRATOR_WIRE_VERSION)]"
	@for name in $(PLUGIN_SIGNED_NAMES); do \
		bin=$(PLUGIN_BINDIR)/$$name; \
		if [ -f $$bin ]; then \
			$(PLUGIN_SIGNER_BIN) sign --build-version "$(FULLVERSION)" --private-key "$(PLUGIN_SIGNING_KEY)" $$bin || exit 1; \
		fi; \
	done
	@cp "$(PLUGIN_SIGNING_PUB)" "$(PLUGIN_SIG_DIR)/plugin-signing.pub"
	@echo "Public key → $(PLUGIN_SIG_DIR)/plugin-signing.pub"
	@# A key that is not the official one is loud (a banner), never silent: the instance would refuse
	@# every delivered plugin. A dev build goes on; a publishing build refuses it.
	@$(PLUGIN_SIGNER_BIN) check-key --public-key "$(PLUGIN_SIG_DIR)/plugin-signing.pub"; rc=$$?; \
	case $$rc in \
		0) ;; \
		3) if [ "$(PLUGIN_PUSH)" = "ON" ]; then \
			echo "ERROR: a publishing build (PLUGIN_PUSH=ON) signs with the official Signal18 key only"; exit 1; fi ;; \
		*) echo "ERROR: plugin-signer check-key failed (rc $$rc): the key this build ships is unchecked"; exit 1 ;; \
	esac

# The names of the public plugins this build signs, one per line (share/scripts/tests/plugin_publish_set).
.PHONY: plugin-signed-names
plugin-signed-names:
	@for name in $(PLUGIN_SIGNED_NAMES); do echo $$name; done

# ---- Enterprise plugins, built from the signer repo source (#2475) ------------
# The enterprise plugins are closed source: each one is a Go module of the private signer
# repo, source/<name>/ (main.go, <name>.manifest.json, go.mod). With PLUGIN_ENTERPRISE=ON and
# the signer credentials set, plugin-keys has cloned that repo into PLUGIN_SIGNER_CLONE, and
# every source/<name>/ holding a go.mod and a main.go is built as build/plugins/<name> against
# THIS checkout, signed with the same key as the public plugins (signature embedded), its
# <name>.manifest.json copied next to the binary (where repman reads it).
#
# On in every official build (#2519): the package build, the release images and the nightly
# image set PLUGIN_ENTERPRISE=ON (the binaries are never in the package or image, the back office
# delivers them by subscription; check_no_enterprise_binaries.sh reads their list to make sure),
# and the publishing build pushes the enterprise binaries of that same build, each signed.
# A publishing build (PLUGIN_PUSH=ON) without the switch, without credentials, or with an
# enterprise plugin that fails to build or sign, fails. The dev image and the dev scripts
# (docker/dev) set it too. A local build without the switch or without credentials: public
# plugins only, one line says so.
#
# A plugin whose source holds a build.sh (assistantplugin-rag: cgo, llama.cpp linked in it) is built
# by that script instead (OS, ARCH, OUT, REPO, VERSION set), which may make several binaries (one per
# processor build: assistantplugin-rag and assistantplugin-rag-avx on amd64); it lists its binaries in
# OUT/.<name>.built, each one signed and listed as enterprise. (Vigie's model and index are data of
# their own git repository, linked as a submodule of the -pull repositories: never built here.)
#
# A plugin's go.mod points at the sibling checkout (replace ... => ../../../replication-manager),
# and at a shared module of the signer source when it has one (replace ... => ../cdc-formats, a
# directory without main.go, built into the plugins that import it, never as a plugin).
# The source is copied to build/plugins-enterprise-src/source/ (a fixed place in this checkout) and
# each copied go.mod points at this checkout by the relative path ../../../.. : the build info
# records replace paths as written, so a relative, fixed path keeps the enterprise binaries
# reproducible wherever the checkout sits (#2519); ../cdc-formats stays as it is. -mod=mod lets Go
# resolve the dependencies of this checkout. Nothing is ever written in the clone: plugin-push
# commits it with git add -A.
# -mod=mod may download modules: an offline build fails that plugin only.
# A plugin that fails to build or sign is reported (ERROR), its outputs removed, and skipped:
# the other enterprise plugins and the public set are unaffected (a publishing build then fails).
# An orchestrator executable (source/orchestrator-<type>/) whose manifest declares another
# orchestrator wire ("wire", none = 1) than this build signs (ORCHESTRATOR_WIRE_VERSION) is refused
# the same way (share/scripts/orchestrator_wire_check.sh): never signed for a contract its source
# does not speak, so a publishing build fails rather than ship it to the instances of this wire.
# A source/<name>/ named like a public plugin is refused (ERROR), so it can never overwrite or
# remove the public one, and so is a module that requires replication-manager without a replace
# the rewrite turns into this checkout. An enterprise plugin removed from the signer source stays
# in build/plugins and share/plugins until `make plugins-clean` (a dev tree mounted by restart.sh keeps it).
PLUGIN_ENTERPRISE         ?= OFF
PLUGIN_ENTERPRISE_SRC_DIR  = $(PLUGIN_SIGNER_CLONE)/source
# The signer branch the enterprise source comes from: the release line (release/X) this checkout
# contains, by ancestry (a detached HEAD or a local merge on top of it included), when the signer
# has that branch, else main (share/scripts/signer_source_branch.sh; plugins-enterprise prints the
# branch and why). A release
# line builds against the plugin source of its own cdc API; develop, 3.1 and the nightly keep
# main. The clone itself stays on main (its keys, plugin-push); the source built (the branch's,
# extracted, or main's, copied) is under build/plugins-enterprise-src/source/
PLUGIN_SIGNER_SOURCE_BRANCH ?= $(shell sh share/scripts/signer_source_branch.sh 2>/dev/null || echo main)
PLUGIN_ENTERPRISE_BRANCH_DIR := build/plugins-enterprise-src
PLUGIN_PUBLIC_NAMES       := plugin-licence $(PLUGIN_NAMES) $(REPLPLUGIN_NAMES) $(ARCHPLUGIN_NAMES)
# The names of the enterprise plugins of this build (#2519), shipped in share/plugins: the public
# artifacts never carry their binaries, and share/scripts/check_no_enterprise_binaries.sh
# reads this list to fail an image or a package that would hold one.
PLUGIN_ENTERPRISE_LIST    := $(PLUGIN_SIG_DIR)/enterprise-plugins.list

# The keys (and the clone) only when the switch is on: off, the target prints its line only.
ifeq ($(PLUGIN_ENTERPRISE),ON)
plugins-enterprise: plugin-keys
endif
plugins-enterprise:
	@rm -f "$(PLUGIN_ENTERPRISE_LIST)"
	@if [ "$(PLUGIN_ENTERPRISE)" != "ON" ]; then \
		echo "PLUGIN_ENTERPRISE not ON -- enterprise plugins (signer repo source) skipped, public plugins only"; \
	elif [ -z "$$PLUGIN_SIGNER_USER" ] || [ -z "$$PLUGIN_SIGNER_TOKEN" ]; then \
		echo "No signer credentials (PLUGIN_SIGNER_USER + PLUGIN_SIGNER_TOKEN) -- enterprise plugins skipped, public plugins only"; \
		if [ "$(PLUGIN_PUSH)" = "ON" ]; then echo "ERROR: a publishing build (PLUGIN_PUSH=ON) needs the enterprise plugins"; exit 1; fi; \
	elif [ ! -d "$(PLUGIN_ENTERPRISE_SRC_DIR)" ]; then \
		echo "ERROR: the signer repo clone has no source/ directory -- enterprise plugins skipped"; \
		if [ "$(PLUGIN_PUSH)" = "ON" ]; then exit 1; fi; \
	else \
		if [ "$(origin PLUGIN_SIGNER_SOURCE_BRANCH)" = "file" ]; then \
			echo "Signer source branch $$(sh share/scripts/signer_source_branch.sh --why)"; \
		else \
			echo "Signer source branch $(PLUGIN_SIGNER_SOURCE_BRANCH): set by PLUGIN_SIGNER_SOURCE_BRANCH ($(origin PLUGIN_SIGNER_SOURCE_BRANCH))"; \
		fi; \
		mkdir -p $(PLUGIN_BINDIR) $(PLUGIN_SIG_DIR); \
		bdir="$(CURDIR)/$(PLUGIN_ENTERPRISE_BRANCH_DIR)"; rm -rf "$$bdir"; mkdir -p "$$bdir"; \
		src=""; \
		if [ "$(PLUGIN_SIGNER_SOURCE_BRANCH)" != "main" ]; then \
			if (cd "$(PLUGIN_SIGNER_CLONE)" && $(SIGNER_GIT) fetch --quiet --depth 1 "$(PLUGIN_SIGNER_REPO)" "$(PLUGIN_SIGNER_SOURCE_BRANCH)" 2>/dev/null); then \
				(cd "$(PLUGIN_SIGNER_CLONE)" && git archive FETCH_HEAD source) | tar -x -C "$$bdir" && \
				src="$$bdir/source" && \
				echo "Enterprise plugin source: signer branch $(PLUGIN_SIGNER_SOURCE_BRANCH)"; \
			else \
				echo "Enterprise plugin source: signer main (it has no branch $(PLUGIN_SIGNER_SOURCE_BRANCH))"; \
			fi; \
		else \
			echo "Enterprise plugin source: signer main"; \
		fi; \
		if [ -z "$$src" ]; then cp -a "$(PLUGIN_ENTERPRISE_SRC_DIR)" "$$bdir/source" && src="$$bdir/source"; fi; \
		built=""; failed=""; : > "$(PLUGIN_ENTERPRISE_LIST)"; \
		for dir in "$$src"/*/; do \
			dir=$${dir%/}; name=$$(basename "$$dir"); \
			{ [ -f "$$dir/go.mod" ] && [ -f "$$dir/main.go" ]; } || continue; \
			case " $(PLUGIN_PUBLIC_NAMES) " in *" $$name "*) \
				failed="$$failed $$name"; \
				echo "ERROR: enterprise plugin $$name has the name of a public plugin -- skipped, the public one kept"; \
				continue;; esac; \
			case "$$name" in orchestrator-*) \
				if ! sh "$(CURDIR)/share/scripts/orchestrator_wire_check.sh" "$$dir/$$name.manifest.json" "$(ORCHESTRATOR_WIRE_VERSION)"; then \
					failed="$$failed $$name"; \
					echo "ERROR: enterprise plugin $$name does not speak this build's orchestrator wire $(ORCHESTRATOR_WIRE_VERSION) -- skipped, never signed for it"; \
					continue; fi;; esac; \
			echo "Building enterprise plugin: $$name"; \
			sed -E -e 's#=>[[:space:]]+(\.\./)+replication-manager(/|[[:space:]]|$$)#=> ../../../..\2#' "$$dir/go.mod" > "$$dir/go.mod.rel" && mv "$$dir/go.mod.rel" "$$dir/go.mod"; \
			if grep -q 'github.com/signal18/replication-manager' "$$dir/go.mod" && ! grep -q '=> \.\./\.\./\.\./\.\.' "$$dir/go.mod"; then \
				failed="$$failed $$name"; \
				echo "ERROR: enterprise plugin $$name requires replication-manager without a replace to ../replication-manager -- skipped"; \
				continue; fi; \
			[ -f "$$dir/go.sum" ] || : > "$$dir/go.sum"; \
			bins="$$name"; ok=1; \
			if [ -f "$$dir/build.sh" ]; then \
				rm -f "$(PLUGIN_BINDIR)/.$$name.built"; \
				if (cd "$$dir" && env OS=$(OS) ARCH=$(ARCH) OUT="$(CURDIR)/$(PLUGIN_BINDIR)" REPO="$(CURDIR)" VERSION="$(FULLVERSION)" \
				      GOTOOLCHAIN=$(PLUGIN_GO_TOOLCHAIN) GOFLAGS=-mod=mod sh build.sh) \
				   && [ -s "$(PLUGIN_BINDIR)/.$$name.built" ]; then \
					bins=$$(cat "$(PLUGIN_BINDIR)/.$$name.built"); \
				else ok=; fi; \
				rm -f "$(PLUGIN_BINDIR)/.$$name.built"; \
			elif ! (cd "$$dir" && env CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH) GOTOOLCHAIN=$(PLUGIN_GO_TOOLCHAIN) \
			      go build $(PLUGIN_BUILD_FLAGS) -tags enterprise -mod=mod \
			        --ldflags "-extldflags '-static' -w -s -buildid=" \
			        -o "$(CURDIR)/$(PLUGIN_BINDIR)/$$name" .); then ok=; fi; \
			for b in $$bins; do \
				[ -n "$$ok" ] || break; \
				echo "$$b" >> "$(PLUGIN_ENTERPRISE_LIST)"; \
				$(PLUGIN_SIGNER_BIN) sign --build-version "$(FULLVERSION)" --private-key "$(PLUGIN_SIGNING_KEY)" "$(PLUGIN_BINDIR)/$$b" || ok=; \
				rm -f "$(PLUGIN_BINDIR)/$$b.manifest.json"; \
				if [ -n "$$ok" ] && [ -f "$$dir/$$name.manifest.json" ]; then \
					cp "$$dir/$$name.manifest.json" "$(PLUGIN_BINDIR)/$$b.manifest.json"; \
				fi; \
			done; \
			if [ -n "$$ok" ]; then \
				built="$$built $$bins"; echo "  signed $$bins"; \
			else \
				echo "$$name" >> "$(PLUGIN_ENTERPRISE_LIST)"; \
				for b in $$bins; do rm -f "$(PLUGIN_BINDIR)/$$b" "$(PLUGIN_BINDIR)/$$b.manifest.json"; done; \
				failed="$$failed $$name"; \
				echo "ERROR: enterprise plugin $$name failed to build or sign -- skipped"; \
			fi; \
		done; \
		echo "Enterprise plugins built and signed:$${built:- none}"; \
		if [ -n "$$failed" ]; then echo "ERROR: enterprise plugins NOT built:$$failed"; fi; \
		if [ "$(PLUGIN_PUSH)" = "ON" ] && { [ -n "$$failed" ] || [ -z "$$built" ]; }; then \
			echo "ERROR: a publishing build (PLUGIN_PUSH=ON) publishes every enterprise plugin or fails (#2519)"; exit 1; \
		fi; \
	fi

# Push built plugins back to the signer repo under (channel-dependent):
#   release: plugins/$(PLUGIN_PLATFORM)/<line>/embedded/$(PLUGIN_SET_WIRE)/  + symlink replication-manager-$(VERSION)
#   nightly: plugins/$(PLUGIN_PLATFORM)/<line>/embedded/nightly/$(PLUGIN_SET_WIRE)/  (overwritten, no symlink)
#   ($(PLUGIN_SET_WIRE): wire-v<PluginSetWireVersion>, the set wire that goes up with any family wire)
#   enterprise plugins: the same dir + enterprise/
# Published: every public plugin of this build (log, replication, archive: PLUGIN_SIGNED_NAMES),
# and every enterprise plugin of this build in enterprise/; then the published set must equal the
# built set or the push fails (share/scripts/plugin_publish_set.sh); never plugin-licence (one per seat, the licence builder's). Signed binaries only: each one
# carries its signature (plugin-sigs), the only proof Signal18 built it, and runs on every
# release of the same wire; no .sig is published. The enterprise manifests are kept next to
# their binaries.
#
# Enterprise plugins go to their own directory, enterprise/ under the same dir: the BO copies
# the dir to every instance and its enterprise/ only to the instances whose plan includes the
# enterprise plugins; on the instance both land in the same plugins/ dir. Enterprise = named in this
# build's share/plugins/enterprise-plugins.list (plugins-enterprise, a signer branch's source
# included), in the clone's source/, or a <name>.manifest.json with "tier": "enterprise".
#
# Concurrent publishers (a release of each line, the nightly) write different directories: the
# push retries up to 5 times, each time on the latest main (reset, copy again, commit, push), so
# no workflow-wide concurrency group is needed and a tag build is never cancelled by a queued
# nightly (#2519).
#
# Only runs when PLUGIN_SIGNER_USER + TOKEN are set (i.e. CI builds).
# Skipped silently for dev/source builds.
plugin-push:
	@if [ -n "$$PLUGIN_SIGNER_USER" ] && [ -n "$$PLUGIN_SIGNER_TOKEN" ] && [ -d "$(PLUGIN_SIGNER_CLONE)/.git" ]; then \
		$(PLUGIN_SET_WIRE_GUARD); \
		echo "Publishing plugins to signer repo [$(PLUGIN_CHANNEL) → $(PLUGIN_PLATFORM)/$(PLUGIN_PUBLISH_SUBDIR)]"; \
		publish() { \
			WIREDIR="$(PLUGIN_SIGNER_CLONE)/plugins/$(PLUGIN_PLATFORM)/$(PLUGIN_PUBLISH_SUBDIR)"; \
			echo "  into plugins/$(PLUGIN_PLATFORM)/$(PLUGIN_PUBLISH_SUBDIR)/ (enterprise plugins in enterprise/)"; \
			sh "$(CURDIR)/share/scripts/plugin_publish_set.sh" publish "$(CURDIR)/$(PLUGIN_BINDIR)" "$$WIREDIR" \
				"$(CURDIR)/$(PLUGIN_ENTERPRISE_LIST)" "$(PLUGIN_ENTERPRISE_SRC_DIR)" $(PLUGIN_SIGNED_NAMES) || return 1; \
			if [ -n "$(PLUGIN_SYMLINK_VERSION)" ]; then \
				mkdir -p "$(PLUGIN_SIGNER_CLONE)/$(PLUGIN_PLATFORM)"; \
				ln -sfn "../plugins/$(PLUGIN_PLATFORM)/$(PLUGIN_PUBLISH_SUBDIR)" \
				        "$(PLUGIN_SIGNER_CLONE)/$(PLUGIN_PLATFORM)/replication-manager-$(PLUGIN_SYMLINK_VERSION)"; \
			fi; \
		}; \
		cd "$(PLUGIN_SIGNER_CLONE)" && \
		git config user.email "ci@signal18.io" && \
		git config user.name  "replication-manager CI" || exit 1; \
		pushed=""; \
		for attempt in 1 2 3 4 5; do \
			$(SIGNER_GIT) fetch --quiet "$(PLUGIN_SIGNER_REPO)" main && git reset --quiet --hard FETCH_HEAD || { echo "plugin-push: attempt $$attempt: cannot fetch the signer main"; sleep 5; continue; }; \
			publish || { echo "ERROR: plugin-push could not publish the whole built set into the signer clone"; exit 1; }; \
			git add -A; \
			if git diff --cached --quiet; then echo "Signer repo already holds this set"; pushed=1; break; fi; \
			git commit --quiet -m "plugins($(PLUGIN_CHANNEL)) [$(PLUGIN_PLATFORM)] → $(PLUGIN_PUBLISH_SUBDIR) [$(FULLVERSION)]" && \
			if perr=$$($(SIGNER_GIT) -c http.postBuffer=104857600 push --quiet "$(PLUGIN_SIGNER_REPO)" HEAD:main 2>&1); then pushed=1; break; fi; \
			case "$$perr" in *uthentication*|*" 403"*|*"403 "*|*"not found"*) echo "ERROR: plugin-push refused: $$(printf '%s' "$$perr" | sed -E 's#://[^@/ ]+@#://***@#g' | tail -2)"; break;; esac; \
			echo "plugin-push: attempt $$attempt refused: $$(printf '%s' "$$perr" | sed -E 's#://[^@/ ]+@#://***@#g' | tail -2), retrying on the latest main"; sleep $$((attempt * 5)); \
		done; \
		[ -n "$$pushed" ] || { echo "ERROR: plugin-push failed after 5 attempts"; exit 1; }; \
		echo "Pushed $(PLUGIN_CHANNEL) → $(PLUGIN_PLATFORM)/$(PLUGIN_PUBLISH_SUBDIR) to signer repo"; \
	else \
		if [ "$(PLUGIN_PUSH)" = "ON" ]; then \
			echo "ERROR: PLUGIN_PUSH=ON but no signer credentials or signer clone: the plugin set of this build would not be published"; exit 1; \
		fi; \
		echo "Skipping plugin-push (no credentials or dev build)"; \
	fi

# The .sig removed here are those of builds before the embedded signature (#2526): none is written now.
plugins-clean:
	rm -rf $(PLUGIN_BINDIR) $(PLUGIN_ENTERPRISE_BRANCH_DIR)
	rm -f $(PLUGIN_SIGNER_BIN)
	rm -f $(PLUGIN_SIG_DIR)/plugin-*.sig
	rm -f $(PLUGIN_ENTERPRISE_LIST)
	rm -rf $(PLUGIN_SIGNER_CLONE)


clean:
	find $(BINDIR) -type f | xargs rm

proto:
	@protoc/bin/protoc \
		-I ${PROTO_DIR} \
		-I googleapis/ \
		--go_opt=paths=source_relative \
		--go_out=repmanv3 \
		--go-grpc_opt=paths=source_relative \
		--go-grpc_out=repmanv3 \
		--grpc-gateway_opt logtostderr=true \
		--grpc-gateway_opt paths=source_relative \
		--grpc-gateway_out repmanv3 \
		--openapiv2_out repmanv3 \
		--openapiv2_opt logtostderr=true \
		--openapiv2_opt allow_merge=true \
		--openapiv2_opt merge_file_name=repmanv3 \
		-orepmanv3/service.desc \
		${PROTO_DIR}/cluster.proto ${PROTO_DIR}/messages.proto
