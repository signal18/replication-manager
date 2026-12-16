VERSION = $(shell git describe --abbrev=0 --tags)
FULLVERSION = $(shell git describe --tags)
BUILD = $(shell date +%FT%T%z)
OS = $(shell uname -s | tr '[A-Z]' '[a-z]')
ARCH ?= amd64
TAR = -X github.com/signal18/replication-manager/server.WithTarball=ON
BIN = replication-manager
BINDIR = build/binaries
BIN-OSC = $(BIN)-osc
BIN-OSC-CGO = $(BIN)-osc-cgo
BIN-TST = $(BIN)-tst
BIN-PRO = $(BIN)-pro
BIN-CLI = $(BIN)-cli
BIN-ARB = $(BIN)-arb
BIN-EMBED = $(BIN)

PROTO_DIR = signal18/replication-manager/v3
EMBED = -X github.com/signal18/replication-manager/server.WithEmbed=ON
WITH_REACT = ON

.PHONY: all bin non-cgo tar react osc osc-bin osc-basedir osc-cgo osc-cgo-basedir \
        tst tst-basedir pro pro-bin pro-basedir cli arb emb \
        plugins plugin-keys plugin-sigs plugin-push plugin-repo-init plugins-clean \
        clean proto repos

all: cli bin tar arb

bin: osc tst pro osc-cgo emb

non-cgo: cli osc tst pro arb emb plugins

tar: osc-basedir tst-basedir pro-basedir osc-cgo-basedir

pro osc emb pro-basedir : react

react:
	$(Building react frontend $(REACT))
	@if [ $(WITH_REACT) = "ON" ]; then rm -rf ./share/dashboard/assets; npm --prefix=./share/dashboard_react install; npm --prefix=./share/dashboard_react run build; cp -rp ./share/dashboard_react/dist/* ./share/dashboard/; fi

# repos regenerates share/repo/repos.json (the embedded docker image tag catalog
# used as the fallback when no back-office repos.json has been pushed). It is
# network-dependent (Docker Hub) and needs jq, so it is NOT part of the default
# build — run it in CI/release or manually. Mirrors the BO generate-docker-repos.sh.
repos:
	./scripts/updaterepo.sh

osc: osc-bin plugins

osc-bin:
	env CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH) go build -v --tags "server" --ldflags "-extldflags '-static' -w -s -X github.com/signal18/replication-manager/server.Version=$(VERSION) -X github.com/signal18/replication-manager/server.FullVersion=$(FULLVERSION) -X github.com/signal18/replication-manager/server.Build=$(BUILD) -X github.com/signal18/replication-manager/server.WithProvisioning=OFF "  $(LDFLAGS) -o $(BINDIR)/$(BIN-OSC)

osc-basedir:
	env CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH)  go build -v --tags "server"  --ldflags "-extldflags '-static' -w -s $(TAR) -X github.com/signal18/replication-manager/server.Version=$(VERSION) -X github.com/signal18/replication-manager/server.FullVersion=$(FULLVERSION) -X github.com/signal18/replication-manager/server.Build=$(BUILD) -X github.com/signal18/replication-manager/server.WithProvisioning=OFF "  $(LDFLAGS) -o $(BINDIR)/$(BIN-OSC)-basedir

osc-cgo:
ifeq ($(ARCH),amd64)
	env CGO_ENABLED=1 GOOS=$(OS) GOARCH=$(ARCH) go build -v --tags "server" --ldflags "-extldflags '-static' -w -s -X github.com/signal18/replication-manager/server.Version=$(VERSION) -X github.com/signal18/replication-manager/server.FullVersion=$(FULLVERSION) -X github.com/signal18/replication-manager/server.Build=$(BUILD) -X github.com/signal18/replication-manager/server.WithProvisioning=OFF "  $(LDFLAGS) -o $(BINDIR)/$(BIN-OSC-CGO)
endif

osc-cgo-basedir:
ifeq ($(ARCH),amd64)
	env CGO_ENABLED=1 GOOS=$(OS) GOARCH=$(ARCH)  go build -v --tags "server" --ldflags "-extldflags '-static' -w -s $(TAR) -X github.com/signal18/replication-manager/server.Version=$(VERSION) -X github.com/signal18/replication-manager/server.FullVersion=$(FULLVERSION) -X github.com/signal18/replication-manager/server.Build=$(BUILD) -X github.com/signal18/replication-manager/server.WithProvisioning=OFF "  $(LDFLAGS) -o $(BINDIR)/$(BIN-OSC-CGO)-basedir
endif

tst:
	env CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH)  go build -v --tags "server" --ldflags "-w -s -X github.com/signal18/replication-manager/server.Version=$(VERSION) -X github.com/signal18/replication-manager/server.FullVersion=$(FULLVERSION) -X github.com/signal18/replication-manager/server.Build=$(BUILD)   -X github.com/signal18/replication-manager/server.WithDeprecate=OFF"  $(LDFLAGS) -o $(BINDIR)/$(BIN-TST)

tst-basedir:
	env CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH)  go build -v --tags "server"  --ldflags "-w -s $(TAR) -X github.com/signal18/replication-manager/server.Version=$(VERSION) -X github.com/signal18/replication-manager/server.FullVersion=$(FULLVERSION) -X github.com/signal18/replication-manager/server.Build=$(BUILD)   -X github.com/signal18/replication-manager/server.WithDeprecate=OFF"  $(LDFLAGS) -o $(BINDIR)/$(BIN-TST)-basedir

pro: pro-bin plugins

pro-bin:
	env CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH)  go build -v --tags "server" --ldflags " -w -s -X 'github.com/signal18/replication-manager/server.Version=$(VERSION)' -X 'github.com/signal18/replication-manager/server.FullVersion=$(FULLVERSION)' -X 'github.com/signal18/replication-manager/server.Build=$(BUILD)' -X github.com/signal18/replication-manager/server.WithOpenSVC=ON  "  $(LDFLAGS) -o $(BINDIR)/$(BIN-PRO)

pro-basedir:
	env CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH)  go build -v --tags "server" --ldflags "-w -s $(TAR) -X github.com/signal18/replication-manager/server.Version=$(VERSION) -X github.com/signal18/replication-manager/server.FullVersion=$(FULLVERSION) -X github.com/signal18/replication-manager/server.Build=$(BUILD) -X github.com/signal18/replication-manager/server.WithOpenSVC=ON  "  $(LDFLAGS) -o $(BINDIR)/$(BIN-PRO)-basedir

cli:
	env CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH)  go build -v --tags "clients" --ldflags "-w -s $(EMBED) -X github.com/signal18/replication-manager/clients.Version=$(VERSION) -X github.com/signal18/replication-manager/clients.FullVersion=$(FULLVERSION) -X github.com/signal18/replication-manager/clients.Build=$(BUILD)"  $(LDFLAGS) -o $(BINDIR)/$(BIN-CLI)
	mkdir -p ./share/dashboard/static/configurator/bin
	cp $(BINDIR)/$(BIN-CLI) ./share/dashboard/static/configurator/bin/$(BIN-CLI)

arb:
	env CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH)  go build -v --tags "arbitrator" --ldflags "-w -s -X github.com/signal18/replication-manager/arbitrator.Version=$(VERSION) -X github.com/signal18/replication-manager/arbitrator.FullVersion=$(FULLVERSION) -X github.com/signal18/replication-manager/arbitrator.Build=$(BUILD)"   $(LDFLAGS) -o $(BINDIR)/$(BIN-ARB)

emb:
	env CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH)  go build -v --tags "server" --ldflags "-w -s $(EMBED) -X 'github.com/signal18/replication-manager/server.Version=$(VERSION)' -X 'github.com/signal18/replication-manager/server.FullVersion=$(FULLVERSION)' -X 'github.com/signal18/replication-manager/server.Build=$(BUILD)' -X github.com/signal18/replication-manager/server.WithOpenSVC=ON  "  $(LDFLAGS) -o $(BINDIR)/$(BIN)

# ---- External log-tailer plugins --------------------------------------------
# Each subdirectory under cluster/logplugin/plugins/ that contains a main.go
# is built as a standalone plugin binary under build/plugins/.
#
# Usage:  make plugins
#         make plugins GOOS=linux GOARCH=amd64

PLUGIN_SRC_DIRS := $(shell find cluster/logplugin/plugins -mindepth 2 -maxdepth 2 -name "main.go" -exec dirname {} \; 2>/dev/null)
# plugin-licence carries one seat's licence URI: built per seat by `make plugin-licence`, never
# by `make plugins` (a build without a URI raises ERR00122).
PLUGIN_NAMES    := $(filter-out plugin-licence,$(notdir $(PLUGIN_SRC_DIRS)))
# Common sources shared by all plugins — any change here triggers a full rebuild.
PLUGIN_COMMON_SRCS := $(wildcard cluster/logplugin/*.go) $(wildcard cluster/logplugin/plugins/wire/*.go)
PLUGIN_BINDIR   := build/plugins

# Replication plugins (#2015): long-running, supervised by replication-manager; each one a Go
# module of its own under cluster/replplugin/plugins/<name>/, built as replplugin-<name>.
REPLPLUGIN_SRC_DIRS := $(shell find cluster/replplugin/plugins -mindepth 2 -maxdepth 2 -name "go.mod" -exec dirname {} \; 2>/dev/null)
REPLPLUGIN_NAMES    := $(addprefix replplugin-,$(notdir $(REPLPLUGIN_SRC_DIRS)))

# Archive plugins (#2091): an archive engine embedded (archiveplugin-plakar: plakar's kloset),
# run once per operation; each one a Go module of its own under cluster/archiveplugin/plugins/<name>/,
# built as archiveplugin-<name>, so its dependencies never enter replication-manager's go.mod.
ARCHPLUGIN_SRC_DIRS := $(shell find cluster/archiveplugin/plugins -mindepth 2 -maxdepth 2 -name "go.mod" -exec dirname {} \; 2>/dev/null)
ARCHPLUGIN_NAMES    := $(addprefix archiveplugin-,$(notdir $(ARCHPLUGIN_SRC_DIRS)))

# Every plugin the build signs and publishes, all families: log, replication, archive. One list
# for plugin-sigs and plugin-push, so a family built is a family published (3.1.55 published the
# log plugins only); share/scripts/plugin_publish_set.sh checks the published set against the
# built one.
PLUGIN_SIGNED_NAMES := $(PLUGIN_NAMES) $(REPLPLUGIN_NAMES) $(ARCHPLUGIN_NAMES)

# Wire protocol version — read directly from source so it never drifts.
# Bump WireVersion in wire.go only when the stdin/stdout JSON protocol changes.
WIRE_VERSION := $(shell grep -m1 'WireVersion = ' cluster/logplugin/plugins/wire/wire.go | awk '{print $$NF}')

# Standalone plugin signing tool — no repman-server dependency.
PLUGIN_SIGNER_BIN := build/tools/plugin-signer

# Every plugin build is reproducible (#2519): no absolute build path, no VCS stamp and no Go build ID
# (-ldflags -buildid=) in the binary, and the exact toolchain of go.mod's go line. Each plugin
# carries its own signature (embedded by plugin-sigs, cluster/pluginsig, #2526), so an instance runs a
# plugin of any build of the same wire; reproducible builds still let anyone check a binary against
# its source.
PLUGIN_BUILD_FLAGS := -trimpath -buildvcs=false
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
# to fetch keys AND push built binaries.
# Without credentials a fresh local keypair is generated — dev builds still
# get signed plugins, just with a local key.

PLUGIN_SIGNER_REPO  ?= https://github.com/signal18/replication-manager-plugin-signer
PLUGIN_SIGNER_USER  ?=
PLUGIN_SIGNER_TOKEN ?=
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
# release (default): binaries → plugins/<platform>/wire-v<N>/, version symlink
#                    keyed by the base tag (VERSION). Cut on tagged release builds. Each
#                    plugin carries its signature (#2526): one set per wire version serves
#                    every release of that wire.
# nightly          : binaries → plugins/<platform>/nightly/wire-v<N>/, OVERWRITTEN
#                    every develop build — one "latest" set per wire version. No
#                    per-commit dirs and no version symlink. The back office delivers
#                    a nightly image exactly like a release, but instead of resolving
#                    the exact version it picks the nightly set (the newest
#                    nightly/wire-v<N>/). The :nightly image is a moving tag, so a
#                    nightly container is expected to run the latest image. Never
#                    clobbers release wire-v<N>/.
# Embedded-signature sets (T34): a plugin that carries its signature is refused by every build of
# repman before 3.1.55 (they verify the .sig their own release shipped), so these sets are published
# in their own directory, 3.1/embedded/[nightly/]wire-v<N>/, never in wire-v<N>/, nightly/wire-v<N>/
# or releases/<version>/ that older instances resolve to. The back office resolves an instance to them
# only when its build reads the embedded signature (dbaas-portal inject_plugins.sh).
PLUGIN_EMBEDDED_PREFIX ?= 3.1/embedded/
PLUGIN_CHANNEL       ?= release
ifeq ($(PLUGIN_CHANNEL),nightly)
  PLUGIN_PUBLISH_SUBDIR  := $(PLUGIN_EMBEDDED_PREFIX)nightly/wire-v$(WIRE_VERSION)
  PLUGIN_SYMLINK_VERSION :=
else
  PLUGIN_PUBLISH_SUBDIR  := $(PLUGIN_EMBEDDED_PREFIX)wire-v$(WIRE_VERSION)
  PLUGIN_SYMLINK_VERSION := $(VERSION)
endif
# The signer branch plugin-push publishes to: main for every official build, a test branch for a
# delivery test (created from main first). The keys always come from main.
PLUGIN_SIGNER_PUBLISH_BRANCH ?= main

# plugins is always rebuilt unconditionally (.PHONY).
# Incremental builds are handled by Go's own build cache, which is more
# reliable than Make timestamp tracking (Docker COPY flattens all mtimes).
.PHONY: plugins
plugins: $(PLUGIN_SIGNER_BIN)
	@mkdir -p $(PLUGIN_BINDIR)
	@for name in $(PLUGIN_NAMES); do \
		echo "Building plugin: $$name"; \
		env CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH) GOTOOLCHAIN=$(PLUGIN_GO_TOOLCHAIN) \
		  go build -v $(PLUGIN_BUILD_FLAGS) \
		    --ldflags "-extldflags '-static' -w -s -buildid=" \
		    -o $(PLUGIN_BINDIR)/$$name \
		    ./cluster/logplugin/plugins/$$name/... || exit 1; \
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
	$(MAKE) plugin-sigs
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
	env CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH) \
	  go build \
	    --ldflags "-extldflags '-static' -w -s -X main.licenceURI=$(LICENCE_URI) -X main.licenceExpiry=$(LICENCE_EXPIRY)" \
	    -o $(PLUGIN_BINDIR)/plugin-licence \
	    ./cluster/logplugin/plugins/plugin-licence/...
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
	@if [ -z "$(PLUGIN_SIGNER_USER)" ] || [ -z "$(PLUGIN_SIGNER_TOKEN)" ]; then \
		echo "ERROR: set PLUGIN_SIGNER_USER and PLUGIN_SIGNER_TOKEN"; exit 1; \
	fi
	@mkdir -p $(PLUGIN_KEY_DIR)
	@AUTH_URL=$$(echo "$(PLUGIN_SIGNER_REPO)" | sed "s|https://|https://$(PLUGIN_SIGNER_USER):$(PLUGIN_SIGNER_TOKEN)@|"); \
	if [ ! -d "$(PLUGIN_SIGNER_CLONE)/.git" ]; then \
		echo "Cloning signer repo..."; \
		git clone --quiet "$$AUTH_URL" "$(PLUGIN_SIGNER_CLONE)" 2>/dev/null || \
		  { mkdir -p "$(PLUGIN_SIGNER_CLONE)" && cd "$(PLUGIN_SIGNER_CLONE)" \
		    && git init && git remote add origin "$$AUTH_URL"; }; \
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
	git -c http.postBuffer=104857600 push "$$AUTH_URL" HEAD:main && \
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
	@if [ -n "$(PLUGIN_SIGNER_USER)" ] && [ -n "$(PLUGIN_SIGNER_TOKEN)" ]; then \
		AUTH_URL=$$(echo "$(PLUGIN_SIGNER_REPO)" | sed "s|https://|https://$(PLUGIN_SIGNER_USER):$(PLUGIN_SIGNER_TOKEN)@|"); \
		if [ ! -d "$(PLUGIN_SIGNER_CLONE)/.git" ]; then \
			echo "Cloning plugin signer repo..."; \
			git clone --depth 1 --quiet "$$AUTH_URL" "$(PLUGIN_SIGNER_CLONE)"; \
		else \
			echo "Updating plugin signer repo..."; \
			cd "$(PLUGIN_SIGNER_CLONE)" && \
			  git fetch --quiet "$$AUTH_URL" main && \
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
# plugin's name and its family's wire version are embedded in each binary (cluster/pluginsig,
# doc/implementation/cluster/PLUGIN_EMBEDDED_SIGNATURE.md); no .sig file is written.
# The public key is copied into share/plugins/ so it is included in every
# package/Docker image and can be used for runtime signature verification.
plugin-sigs: plugin-keys
	@mkdir -p $(PLUGIN_SIG_DIR)
	@echo "Signing plugins (embedded signature) [log wire-v$(WIRE_VERSION)]"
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

# The names of the plugins this build signs, one per line (share/scripts/tests/plugin_publish_set).
.PHONY: plugin-signed-names
plugin-signed-names:
	@for name in $(PLUGIN_SIGNED_NAMES); do echo $$name; done

# Push built plugins back to the signer repo under (channel-dependent):
#   release: plugins/$(PLUGIN_PLATFORM)/wire-v$(WIRE_VERSION)/          + symlink replication-manager-$(VERSION)
#   nightly: plugins/$(PLUGIN_PLATFORM)/nightly/wire-v$(WIRE_VERSION)/  (overwritten, no symlink — one latest set per wire)
# Signed binaries only: each one carries its signature (plugin-sigs), the only proof Signal18
# built it, and runs on every release of the same wire; no .sig is published. Every plugin of
# this build is published (log, replication, archive: PLUGIN_SIGNED_NAMES), then the published set
# must equal the built set or the push fails (share/scripts/plugin_publish_set.sh, #2549).
#
# Only runs when PLUGIN_SIGNER_USER + TOKEN are set (i.e. CI builds).
# Skipped silently for dev/source builds.
plugin-push:
	@if [ -n "$(PLUGIN_SIGNER_USER)" ] && [ -n "$(PLUGIN_SIGNER_TOKEN)" ] && [ -d "$(PLUGIN_SIGNER_CLONE)/.git" ]; then \
		echo "Publishing plugins to signer repo [$(PLUGIN_CHANNEL) → $(PLUGIN_PLATFORM)/$(PLUGIN_PUBLISH_SUBDIR), branch $(PLUGIN_SIGNER_PUBLISH_BRANCH)]"; \
		AUTH_URL=$$(echo "$(PLUGIN_SIGNER_REPO)" | sed "s|https://|https://$(PLUGIN_SIGNER_USER):$(PLUGIN_SIGNER_TOKEN)@|"); \
		publish() { \
		WIREDIR="$(PLUGIN_SIGNER_CLONE)/plugins/$(PLUGIN_PLATFORM)/$(PLUGIN_PUBLISH_SUBDIR)"; \
		echo "  into plugins/$(PLUGIN_PLATFORM)/$(PLUGIN_PUBLISH_SUBDIR)/"; \
		sh "$(CURDIR)/share/scripts/plugin_publish_set.sh" publish "$(CURDIR)/$(PLUGIN_BINDIR)" "$$WIREDIR" "" "" $(PLUGIN_SIGNED_NAMES) || return 1; \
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
			git fetch --quiet "$$AUTH_URL" "$(PLUGIN_SIGNER_PUBLISH_BRANCH)" && git reset --quiet --hard FETCH_HEAD || { echo "plugin-push: attempt $$attempt: cannot fetch the signer branch $(PLUGIN_SIGNER_PUBLISH_BRANCH)"; sleep 5; continue; }; \
			publish || { echo "ERROR: plugin-push could not publish the whole built set into the signer clone"; exit 1; }; \
			git add -A; \
			if git diff --cached --quiet; then echo "Signer repo already holds this set"; pushed=1; break; fi; \
			git commit --quiet -m "plugins($(PLUGIN_CHANNEL)) [$(PLUGIN_PLATFORM)] → $(PLUGIN_PUBLISH_SUBDIR) [$(FULLVERSION)]" && \
			if perr=$$(git -c http.postBuffer=104857600 push --quiet "$$AUTH_URL" "HEAD:$(PLUGIN_SIGNER_PUBLISH_BRANCH)" 2>&1); then pushed=1; break; fi; \
			case "$$perr" in *uthentication*|*" 403"*|*"403 "*|*"not found"*) echo "ERROR: plugin-push refused: $$(printf '%s' "$$perr" | sed -E 's#://[^@/ ]+@#://***@#g' | tail -2)"; break;; esac; \
			echo "plugin-push: attempt $$attempt refused: $$(printf '%s' "$$perr" | sed -E 's#://[^@/ ]+@#://***@#g' | tail -2), retrying on the latest $(PLUGIN_SIGNER_PUBLISH_BRANCH)"; sleep $$((attempt * 5)); \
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
	rm -rf $(PLUGIN_BINDIR)
	rm -f $(PLUGIN_SIGNER_BIN)
	rm -f $(PLUGIN_SIG_DIR)/plugin-*.sig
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
