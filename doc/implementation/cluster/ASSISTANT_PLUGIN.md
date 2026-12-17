# Vigie, the assistant plugin: answers about a cluster, written from its own state and docs

**Decided with Stéphane on 2026-12-17; implemented the same day:** the core side in
replication-manager (`cluster/assistantplugin`, `server/assistant.go`, `server/api_assistant.go`,
the GUI's Vigie panel), the plugin in the private signer repository
(`source/assistantplugin-rag`). An assistant in the replication-manager GUI that answers an
operator's question ("what does WARN0084 mean on my cluster?", "why is my replica in error 1236?",
"how do I configure the backup retention?") from two things only: the documentation of the running
release and the cluster's own tracked state. The prototype that measured the approach is kept at
the end (§ Prototype results).

**Product name: Vigie** (French for the lookout in the crow's nest; decided by Stéphane on
2026-12-17). The GUI, the docs and the API descriptions call the assistant "Vigie"; the code keeps
the technical names (`assistant` plugin family, `assistantplugin-rag`, the `assistant-*` settings).

## Decisions

1. **replication-manager stays pure Go** (`CGO_ENABLED=0`). The plugin is a separate executable,
   never a Go `plugin.Open` shared object: it is built with cgo and links llama.cpp (MIT, tag
   b13432) statically, one self-contained binary; it never depends on, downloads or launches
   another binary (no `llama-server`, no sidecar). A crash in C code stops the plugin only (F2).
2. **A commercial plugin in its own process.** Tier `enterprise`, built from the private signer
   repository, signed with the embedded signature, delivered by the back office like the other
   enterprise plugins. It never runs in the monitor loop or in the replication-manager process.
3. **The program chooses the context; the model only writes.** Retrieval is deterministic
   (SQLite FTS5/BM25 over an index built at release time, plus the live state of the cluster).
   The model never chooses a tool, never queries anything, never executes anything. The
   "I don't know" gate, the `Sources:` line and the states quoted verbatim come from the program.
4. **The fine-tuned Qwen2.5-0.5B (v2) by default, an AI API key can substitute for it.** Two
   quantizations travel with the plugin as its data (Q8_0, Q4_K_M); replication-manager starts the
   fastest variant that fits its memory. Anthropic, Mistral or any OpenAI-compatible endpoint
   replaces the local model when the administrator sets a key; the local model is then the fallback.
5. **Bounded** (F2, F3, F4, T18): one request at a time, a bounded queue, a timeout per answer, a
   memory cap, a thread cap, the lowest CPU priority, the OOM killer's first victim.
6. **Actions are never executed by the model.** An answer may carry a proposed action; it is a
   button, and replication-manager runs it only after the user's click, through the existing API
   endpoint, under that user's own ACL.
7. **No speculative decoding** (slower here: the time is in the prefill), **no GopherLLM** (slower
   and more often wrong than llama.cpp), **no embeddings** in the retrieval.
8. **On by default** (`assistant-enabled`, approved 2026-12-17): an enterprise user sees Vigie as
   soon as the plugin is delivered, without any configuration; a free or community instance has
   no plugin and shows nothing.

## Why this shape

- **Small models cannot be trusted to pick context or tools.** The prototype's 0.5B base model
  could not even write a correct answer from a correct context; a model that chooses its own
  retrieval would compound that. Deterministic retrieval makes every answer reproducible from its
  inputs (F11 in spirit: the context of an answer can be shown to the user).
- **The state machines are the truth (F7).** The live context is the cluster's tracked states,
  topology and server status, the data the MCP tools return. Logs are never sent to the model:
  they are debug output, they can carry secrets, and they are unbounded.
- **Its own process (F2).** A model needs 0.5 to 1.2 GB resident and every core it is given for
  seconds to minutes. In the replication-manager process an out-of-memory kill or a stalled
  inference would take the monitor with it. As a separate process at `oom_score_adj` 1000, the
  kernel kills the assistant first and the monitor keeps running.
- **llama.cpp, measured** (Apple M5 CPU, fine-tuned 0.5B v2, 30 questions of about 1,000 prompt
  tokens): Q8_0 repacked 2.2 s and 1.15 GB, Q8_0 3.2 s and 0.66 GB, Q4_K_M 4.6 s and 0.53 GB, against
  6.7 s for the pure-Go engine. On the AVX-only Xeon of 2012 (4 threads): Q8_0 22.6 s, Q4_K_M 14.3 s.

## Components

```
GUI panel ──HTTP──> replication-manager (core)                         assistant plugin process
                    ├─ API handlers (Swagger, ACL)                     (assistantplugin-rag)
                    ├─ queue (bounded) + one worker                    ├─ index: SQLite FTS5 (data file)
                    ├─ live context builder ─┐                         ├─ retrieval + "I don't know" gate
                    │   (cluster state,      │ redacted, bounded       ├─ prompt assembly (training format)
                    │    user's ACL)         └──── ask (stdin) ──────> ├─ writer: llama.cpp | provider
                    └─ runtime (build, variant, <── answer (stdout) ── └─ Sources, states verbatim, action
                       start, RSS, timeout)
```

### The core side (public repository)

Nothing in it depends on a model.

- **`cluster/pluginsig`**: the family `assistant`, binary prefix `assistantplugin-`,
  `AssistantWireVersion` (1), `FamilyOf` and `MinBuildVersion` extended. A plugin signed for another
  wire is refused by the signature check (WARN0206, the refusal names both versions).
- **`cluster/assistantplugin/wire`**: the contract (§ The wire), standard library and pluginsig
  only, imported by the plugin.
- **`cluster/assistantplugin`**: the runtime. `Runtime` holds the bounded queue (`QueueSize` 8), one
  worker, the requests (an answer kept 15 minutes, 4 per user, 64 in all), the plugin process and
  the start sequence: the build for this processor (`BinaryFor`: `assistantplugin-rag` on x86-64
  with AVX2 and FMA and on arm64, `assistantplugin-rag-avx` on x86-64 with AVX only; read with
  `golang.org/x/sys/cpu`), the signature, the licence, the `--manifest` (its wire), the index and the
  model checked against the sha256 the signed plugin carries (`Verifier`: hashed once per file
  content, the progress readable by the GUI), then the variant (`ChooseVariant`) and the bounds
  (`Limits`). `StartProcess` runs the plugin in its own process group at nice 19 and
  `oom_score_adj` 1000, with `GOMAXPROCS` and `GOMEMLIMIT` set, reads its frames bounded
  (`wire.MaxFrameBytes`), logs its stderr at debug level (bounded per line and per minute), reads
  its `VmRSS` every 500 ms and kills it above the cap. `Precheck` resolves a start without starting,
  once a minute in its own goroutine, so the state and the GUI say why Vigie cannot answer before
  anyone asks.
- **`utils/hostres`**: the memory replication-manager may still use (its cgroup's lowest limit in
  its hierarchy less what the cgroup holds, inactive file cache excepted, bounded by the host's
  `MemAvailable`; v2, v1, host), the CPU quota and the processor baseline. The SMT calibration's
  cgroup check reads the quota from it.
- **`server/assistant.go`**: the instance's side: the settings, where the plugins are looked for
  (`<datadir>/plugins`, then beside the binary), the signature and licence checks, the data
  directory, the live context of a question and the states.
- **`server/api_assistant.go`**: the API (§ API).
- **The GUI**: the Vigie panel of the cluster page and the Vigie card of the global settings
  (§ GUI).

### The plugin (private signer repository)

`source/assistantplugin-rag/`, built by `build.sh` (§ Build), signed in place by the Makefile's
`plugins-enterprise`, published under `enterprise/` and copied by the back office to the instances
whose plan includes the enterprise plugins.

- `engine/`: the thin cgo wrapper of `llama.h` (the bench's wrapper, speculative decoding
  removed), behind the `Engine` interface; a build without the `llama` tag has no local engine.
- `rag/`: the index reader, the question's analysis, the retrieval, the gate, the prompt in the
  training format, the states quoted verbatim, the action check, the French lists.
- `index/` and `cmd/assistant-index`: the index builder of a release (§ The index).
- `provider.go`: Anthropic (Messages API), Mistral and OpenAI-compatible (chat completions).
- `manifest.go`: the data files and their sha256, the variants of each build and their memory.
- `main.go`: the frames; tests: the retrieval checks, the providers against mock servers, the
  fallback, the wire and data refusals.

### The wire

Line-delimited JSON frames on the plugin's stdin and stdout (`wire.Frame`: a type and one payload),
at most `MaxFrameBytes` (1 MB) each, a longer line dropped whole. Any change to a frame or to the
manifest bumps `AssistantWireVersion`; each side refuses the other's version and says both.

| Frame | Direction | Content |
|---|---|---|
| `init` | core → plugin | wire, data directory, writer (`local` or a provider), the local variant chosen ("" when none), endpoint, model, API key (in this frame only: never argv or environment, which `ps` and `/proc/<pid>/environ` show), thread cap, token cap, provider timeout, payload cap |
| `ready` | plugin → core | wire, engine and variant loaded, index chunks, resident size, load time; `error` (cannot answer, exits), `localError` (no local model, the provider answers alone) |
| `ask` | core → plugin | request id, question, cluster, the redacted live state, the open states (code, severity, from, message), the actions the user may run |
| `progress` | plugin → core | request id, phase (retrieval, prefill, decode), tokens so far |
| `answer` | plugin → core | request id, text, `gated` and the unknown terms, the states quoted verbatim, `sources`, writer, fallback, provider error, proposed action, error, stats |
| `cancel` | core → plugin | request id |

`--manifest` prints the `Manifest`: wire, name, tier, build (`avx2`, `avx`, `arm64`), engine, the
index and the model files (`DataFile`: file, sha256, size), the variants (name, model file,
repack, resident memory needed, indicative seconds per answer) and the providers.

## Retrieval

### The index, built at release time

`cmd/assistant-index -repo <checkout> -docs <docs.signal18.io clone>` builds one SQLite file
(`assistant-index.db`, 13.5 MB and 9,214 chunks on 2026-12-17, about 1.4 s) from the release's
public sources only (T15):

| Source | Chunks |
|---|---|
| `config/error.go` (`ClusterError` and `GlobalError`) | one per state code: code, severity, message, and the comments at its first call sites in the Go tree |
| docs.signal18.io (`pages/`) | one per heading section, split by paragraphs at 1,400 characters, with its public URL |
| `doc/implementation/` | the same, with its GitHub URL |
| `docs/swagger.json` | one per endpoint, with its ACL grant (from `cluster/cluster_acl_rules.go`) |
| `server/server.go` flags and `config/config.go` tags | one per setting: description, type, default (none for a secret), scope |
| `mcp/tools_*.go` | one per MCP tool, with its parameters |

The builder is a Go port, chunk for chunk, of the prototype's indexer and of its extension (the
fine-tune scripts' `corpus2.py`): from the inputs of the v2 index (replication-manager `fd68e59b1`,
docs `cac3967`) it rebuilds the 8,362 chunks the model was trained on, identical and in the same
order (`index/parity_test.go`). Two changes: the instance's own states (GWARN, GERR, GINF) are
added; **the assistant's own pages are left out** (this file, any `ASSISTANT_*.md`, and the docs
folder of Vigie): they quote the evaluation questions, which then answered themselves, and the
out-of-domain example of the gate (a WAF), which was no longer gated.

Schema: `chunks(id, kind, url, title, body)`, `states(code, severity, message)`, and
`chunks_fts USING fts5(title, body, content='chunks', tokenize='porter unicode61')`, ranked with
`bm25(chunks_fts, 4.0, 1.0)`. The file is the plugin's data (§ The plugin's data); its sha256 and size
are compiled into the plugin (`-X main.indexSHA256`), so the signature covers it.

### Choosing the context (deterministic)

For a question, in order, up to `K` = 4 chunks:

1. the state chunk of every state code written in the question;
2. the chunk of every identifier the question names: a setting (`failover-limit`), an MCP tool, an
   API path (`/api/...`), pinned before any search;
3. the state chunks of the cluster's open states: first those that share the question's subject
   (two of its words in the state's message, on the cluster or in the catalogue, or one when the
   question has two words at most); then, when the question is about the cluster (it names a state
   code, says my/our or mon/ma/mes/notre/nos, asks why or pourquoi), the others, up to 3 state
   chunks in all with the first two steps when it names a code or only the cluster's condition ("why
   is my cluster not healthy"), up to 2 when it has a subject of its own (a Galera question keeps two
   documentation chunks); a question not about the cluster (how do I, what does a setting do) gets
   one related open state at most;
4. BM25 over the question's terms, their English words (French), the codes asked and the codes of
   the open states kept, best first, at most two chunks of one document among those it adds.

Step 3 was the prototype's without its condition: on a dev instance with two open topology errors
(its databases stopped), they took two of the four chunks and their codes went into the BM25 query,
and every how-to question was answered "I don't know"; one shared word was not enough either (its
"no logical backup" warnings took the retention question's context). The retrieval checks now run
each question that is not about the cluster a second time with that instance's open states, and
require the same context.

Each chunk is cut to 900 bytes in the prompt (a split character dropped, " ..." appended); the
live state follows, then the question: the exact format the model was fine-tuned on (`rag.BuildUser`,
`rag.System`), byte for byte. The live state goes into the prompt of a question about the cluster
only, never into a how-to's, as in the training's how-to prompts (on the dev instance, its cluster
in error, the backup retention question was answered without the live state and "I don't know"
with it); a related open state of a how-to stays in its context and is quoted verbatim.

**French questions.** French stop words (articles, pronouns, the auxiliary and modal verbs, the
question words; elisions `l'`, `qu'`; compounds such as `puis-je`, `est-ce`) are dropped, and the
French words of the domain are given their English words from a list written once for the domain
(high availability, backup, monitoring, security, proxies, settings, operations, plans), never from
the evaluation questions, matched with or without accents and by a crude stem (`conservées`,
`conserver`: `conserv`). An identifier with a dash (`backup-keep-daily`) is kept whole.

### The "I don't know" gate

A term of the question that no chunk of the index holds (a French term is known when one of its
English words is), with no state code in the question, means the documentation does not cover it:
the program answers `I don't know: the documentation does not cover <terms>.`, no model runs.

### Sources and the states quoted verbatim

The `Sources:` line is the state codes and document URLs of the chunks put in the prompt,
deduplicated, in prompt order. The model is asked to cite, but its citations are never trusted: a
`Sources:` line it writes is removed. Every state code asked, and every open state the context holds,
is quoted by the program: its message (the cluster's own message when the state is open, else the
catalogue's, its values shown as "…") and the comments of its call sites. The model never restates
a state. When the model answers "I don't know", no source is shown.

## The writer

### The local engine

llama.cpp b13432 linked in the plugin, flash attention on, a 4,096-token context, greedy decoding
with a repeat penalty of 1.1 on the last 64 tokens, at most 300 tokens (the settings the
fine-tuned model was evaluated with). The model file and the index are checked against the sha256
compiled in before they are opened.

**Variants, chosen by replication-manager from the memory it has** (the fastest that fits, in the
order decided on 2026-12-17), each declared by the plugin with the resident memory it needs (the
measured peak plus 64 MB for the plugin itself):

| Build | Variant | Model file | Memory needed | Measured (4 threads) |
|---|---|---|---|---|
| arm64 | `q8_0-repack` | Q8_0 | 1,214 MB | 2.2 s, Apple M5 |
| arm64 | `q8_0` (no repack) | Q8_0 | 724 MB | 3.2 s, Apple M5 |
| arm64 | `q4_k_m` (no repack) | Q4_K_M | 594 MB | 4.6 s, Apple M5 |
| avx2 | `q8_0` | Q8_0 | 726 MB | 3.6 to 6.8 s, AMD EPYC 8224P under load (peak 662 MB) |
| avx2 | `q4_k_m` | Q4_K_M | 599 MB | 4.2 to 5.2 s, the same (peak 535 MB) |
| avx | `q8_0` | Q8_0 | 725 MB | 22.6 s, Xeon E3-1245 v2 (peak 661 MB; 677 MB with this plugin) |
| avx | `q4_k_m` | Q4_K_M | 599 MB | 14.3 s, the same |

llama.cpp keeps a repacked, CPU-optimised copy of the Q8_0 weights on ARM only: on x86 the
"repacked" load measured the same memory and time as the plain one (an EPYC, AVX2), so the x86
builds declare no repacked variant.
The memory available is `hostres.ReadMemory().AvailableBytes` (the cgroup's limit less its use,
bounded by the host's available memory) less `ReserveBytes` (512 MB), kept for monitoring. A variant
whose need exceeds it is skipped without reading its model; one whose model is not delivered or does
not match is skipped too. None fits: the local model does not start, the state says why with the
smallest need and the memory available, and an external provider answers alone if one is set.

### External providers

When `assistant-llm-provider` is not `local`, the plugin sends the same system prompt and the same
user prompt to the provider:

| Provider | API | Endpoint |
|---|---|---|
| `anthropic` | Messages API (`x-api-key`, `anthropic-version`), no sampling parameter (the current models refuse them), the text blocks of the answer only (thinking blocks may precede them), `stop_reason` `refusal` a failure | `https://api.anthropic.com` unless `assistant-llm-endpoint` is set |
| `mistral` | chat completions | `https://api.mistral.ai` unless set |
| `openai-compatible` | `/v1/chat/completions` (an endpoint given with its path is completed, not doubled) | `assistant-llm-endpoint`, required |

`assistant-llm-model` names the provider's model; there is no default. Every call: one connection
and answer timeout (90 s, under the 120 s of an external answer, so the local fallback still fits in
the local timeout), the prompt cut to 32 KB (the context entries first, the question kept), at most
2 MB of answer read, never retried in a loop. A failure (connection, timeout, HTTP error, refusal,
malformed or empty answer) makes the local model write the answer when it is loaded, which says so
(`answered by the local model: <provider>: <reason>`); without it the failure is the answer. The key
is in a request header only: never logged, never in an error (an error body that echoes it is
redacted), never returned by the API.

## The plugin's data: the model and the index

The plugin's data is the retrieval index of the release and the model files. It is never in the
replication-manager binary or the plugin binary. Its place is
`<ShareDir>/plugins/data/assistant/`, the directory of the back office's plugin data, and it
reaches the instance the way the plugin does, **one path whatever the delivery**:

- **The plugin package** (the licence package tar.gz, `cluster/logplugin/package.go`) carries it as
  entries of the kind `data` (`data/assistant/<file>`, its sha256 and size in the manifest).
  `ExtractPackage` places it under `<ShareDir>/plugins/data/`: its size bounded (2 GB), the free space
  of the file system checked first (the file plus 256 MB, F3), written beside its destination then
  renamed over it once its bytes match the manifest's sha256 (atomic: never a part of a file, a
  failure keeps the file in place). `license-pull` maps the kind to that directory. The licence
  builder packages it, streamed from disk, for a seat whose plan includes Vigie (`Request.Assistant`:
  the assistant plugin of the release, the index it built, the model files of
  `LICENSE_BUILDER_ASSISTANT_DATA_DIR`); a rebuild with the same content is the same package (compared
  by sha256, never read into memory). The builder delivers a seat's package in the seat's -pull
  repository (`packages/<uri>.tar.gz`), as it does today.
- **The -pull repository** of a registered instance: `plugins/data/assistant/`, beside the
  `plugins/data/` files the back office already delivers, is copied by the pull's data sync
  (`logplugin.SyncDataDir` from `syncPluginDataFromPull`) with the same bounds: a file new or changed
  copied bounded and atomically, an unchanged one (same size and time) never read again, a file the
  pull no longer has removed: one version of each file is kept. Writing it in a -pull repository is
  the back office's side (not in this change).

Before loading, replication-manager checks each file against the sha256 the signed plugin carries
(`Verifier`), and the plugin checks it again before it maps it. A file that does not match is never
loaded (GWARN034 names it).

**What the model costs the -pull git delivery (measured 2026-12-17).** See § Open points 1: the
model does not fit the -pull repositories as they are kept today (both variants: 853 MB in git, a
clone of 85 s and 2.7 GB resident in the monitor, a model update over the 120 s timeout).

## Build

`source/assistantplugin-rag/build.sh` (run by the Makefile's `plugins-enterprise` instead of a plain
`go build` when a plugin source has one; it lists its binaries in `OUT/.<name>.built`, each one signed
and listed as enterprise):

1. llama.cpp fetched at tag b13432 and checked against its commit (34100709e7d8);
2. the index of the release built from the checkout and a docs.signal18.io clone, then the
   deterministic retrieval checks run on it (the build fails if they fail);
3. the binaries: on linux/amd64 `assistantplugin-rag` (AVX2, FMA, F16C, BMI2) and
   `assistantplugin-rag-avx` (AVX, F16C); linux/arm64 cross-compiled with `aarch64-linux-gnu-g++`
   (ARMv8.2 with the dot product); darwin/arm64 on a Mac (CPU only). Static (`-extldflags -static`,
   `netgo`, `osusergo`), reproducible (`-trimpath`, `-ffile-prefix-map`, no build id, a fixed work
   directory). 18.7 MB each.

It needs go, git, cmake and a C/C++ compiler for the target: `cmake` is added to the builder stages
of the images; the package build's runner needs `cmake` and `g++-aarch64-linux-gnu`.

## Settings

Server scope (`scope:"server"`, changed by the administrator in the global settings, API and GUI,
applied live; immutable when set under `/etc`, T16).

| Key | Values | Notes |
|---|---|---|
| `assistant-enabled` | `true` (default), `false` | **approved 2026-12-17, default true: enterprise users see Vigie at upgrade**; Vigie runs when the plugin is delivered and verified, the licence covers it and a variant fits the memory; off, nothing starts and the GUI does not show it (T14) |
| `assistant-llm-provider` | `local` (default), `anthropic`, `mistral`, `openai-compatible` | approved 2026-12-17 |
| `assistant-llm-endpoint` | URL | approved; required for `openai-compatible`, optional otherwise |
| `assistant-llm-model` | model name | approved; the provider's model, no default |
| `assistant-llm-api-key` | secret | approved; `secret:"true"`, `json:"-"`: encrypted with the instance key before it reaches a config file or the config git repository (F9), held in the credential stores like any other server secret, never in the API's JSON (the status says only whether one is set), masked in the change log, never logged (F10), given to the plugin in its `init` frame only |

There is no setting for the model's location: the model is the plugin's data, delivered with it
(the setting `assistant-llm-model-path` once proposed is dropped).

The bounds are constants (§ Bounds); none is a setting.

## Bounds (F2, F3, F4, T18)

| Bound | Value |
|---|---|
| Requests running | 1 (one worker, one process) |
| Queue | 8 waiting; a full queue refuses (HTTP 429), the refusals counted; refusals in 3 distinct minutes of the last 10 open GWARN035, closed when the queue drains |
| Answer timeout | 600 s with a local model, 120 s with an external provider alone; then `cancel`, 5 s, kill; the next question starts a fresh process |
| Start | 120 s from `init` to `ready` |
| Memory cap | the memory available less the reserve, at most 2 GB (512 MB for a plugin without a local model); `VmRSS` read every 500 ms, the process killed above it; `GOMEMLIMIT` set to it (a soft limit for the Go heap only: the model's memory is C++); `oom_score_adj` 1000. A burst between two reads can overshoot the cap: the kernel's OOM killer, which takes the plugin first, covers it (killed on the dev instance under a lowered container limit, the monitor running on) |
| Threads | half the CPUs the cgroup allows, at least 1, at most 8; nice 19 |
| Idle stop | 10 minutes without a question |
| Outputs | 300 tokens; a frame 1 MB; an answer kept 15 minutes, 4 per user, 64 in all; the plugin's stderr 4 KB per line, 120 lines a minute |
| External payload | 32 KB sent, 2 MB of answer read |
| Live context | 12 servers, 20 open states, 8 settings, 4 KB |

Nothing is written to the config repository (T17, T25). Questions, contexts and answers are never
logged at INFO (they describe a client's topology); the plugin's own lines are logged at debug
level and carry none of them.

## Proposed actions

With each `ask` the core sends the actions of the cluster's open states that this user may run,
each checked as its own REST call would be (an API token's narrowed grants included): today, starting
the replication of a replica whose threads stopped (`server-start-slave`). The plugin keeps a proposal
only if the model names one of them exactly, on a line `Action: <name> <target>` (the name alone
when one action only has it); anything else is dropped. The GUI renders it as a button that asks for
a confirmation and calls the existing endpoint with the user's session. The model was not trained to
propose actions: none is proposed until a fine-tune teaches it.

## API (T6)

Swagger annotations on every handler (tag `Assistant`), an ACL rule for each in
`cluster/cluster_acl_rules.go`. An answer takes seconds to minutes on a small CPU, longer than a
gateway keeps an idle request: asking is asynchronous, the GUI polls.

| Method and path | What | ACL |
|---|---|---|
| `POST /api/clusters/{clusterName}/assistant/actions/ask` | queue a question (`{"question": ...}`, 2 KB): 202 with the request (id, position), 429 when the queue is full, 409 when disabled, 404 when not installed | `cluster-analyze` (an analysis, no change, but heavy on CPU) |
| `GET /api/clusters/{clusterName}/assistant/requests/{requestId}` | the request's phase, position, tokens, detail of a start, and its answer once done | `cluster-analyze`, and the asking user only (404 for another) |
| `POST /api/clusters/{clusterName}/assistant/requests/{requestId}/actions/cancel` | cancel a queued or running request | `cluster-analyze`, the asking user only |
| `GET /api/assistant/status` | enabled, installed, available or why not, build, variant and memory, writer, endpoint and model (whether a key is set, never the key), process, queue, the verification in progress | any signed-in user |
| global settings `assistant-*` | the existing global settings endpoints | `global-settings` |

An MCP tool for the assistant is not planned: an MCP client is itself a model, and it has the MCP
tools.

## GUI (T6)

- **The Vigie panel** of the cluster page (`Pages/Dashboard/components/VigiePanel`), shown only on an
  instance that has the plugin with the switch on (and never for a cluster of a peer): a question box
  (Ctrl+Enter asks), the queue position and the phase while it runs (waiting, starting: verifying or
  loading the model, choosing the context, reading the context, writing with the tokens so far), a
  Cancel button, then the answer: the states quoted verbatim, the text (always as text, never HTML),
  a proposed action as a button with a confirmation, the Sources as state badges and links (new tab,
  no referrer), who wrote it, the time, and the fallback line when the local model answered for a
  failing provider. The last 4 questions of the page stay.
- **The external notice** above the question box whenever the writer is an external provider: the
  question and the redacted state of this cluster are sent to `<provider>` (`<endpoint>`), never a
  password or a key.
- **When Vigie cannot answer**, the panel shows why, in the words of the state the instance holds
  (GWARN034), instead of the question box, with the progress of the first verification of a model.
- **The Vigie card** of the global settings, AI Assistant tab, before the MCP card: the switch, the
  status (installed, the build, the variant and its memory, the memory available and the reserve, or
  why not), the writer, and for an external provider its endpoint, model and key (write-only: a set
  key shows as `********`).

## States

Instance-wide (one assistant per instance), never in a cluster's HA view (T3, T4):

| Code | Severity | When |
|---|---|---|
| WARN0206 (existing) | WARNING, on every cluster | the plugin's signature refused, or its manifest or ready frame of another wire (the refusal names both versions), as for every family |
| GWARN034 | WARNING | Vigie enabled, its plugin delivered, and it cannot answer: its build for this processor not delivered, the index or the model not delivered or not matching the plugin's sha256, not enough memory (the smallest need and the memory available), a processor without AVX and no provider, the plugin not starting. Without a licence GWARN031 already names it: not twice |
| GWARN035 | WARNING | questions refused for a full queue in 3 distinct minutes of the last 10, until the queue drains |
| GINF008 | INFO | the external provider failed and the local model answers in its place, until a provider answer succeeds |

## Documentation (T8)

- User: docs.signal18.io, the plugins chapter, page "Vigie, the assistant": what it answers and
  from what, the gate and the Sources, the hardware, an external provider and what leaves the
  instance then, the settings, the states.
- Technical: this file.

## Tests (T13)

- **Every build, no model, milliseconds** (the plugin's `rag` tests, run by `build.sh` on the index
  it just built): the ten prototype questions and four French ones (§ Prototype results): the state
  chunks first for a code asked, the open states of the fixtures, `failover-limit` pinned, the
  retention and MCP pages for their questions, question 4 and its French version gated; the prompt
  byte for byte in the training format; the Sources; the French lists; the action check.
- **Unit tests of the core**: the queue bound and the 429, the cancel of a waiting and of a running
  question, a stuck plugin killed after the cancel's grace, a real process killed above its memory
  cap (`VmRSS`), a manifest of another wire refused naming both versions, the variant by memory (a
  cgroup limit that forces Q4_K_M), the verifier (a modified model refused), the cgroup v1 and v2 and
  host memory readings, the CPU quota, the processor baseline, the data kind of the package (a file
  that does not match its sha256 refused, the file in place kept, no temporary file left), the pull's
  data sync (one version kept), the redaction of the live context (a secret setting named in the
  question never reaches it), the status of an instance without the plugin, the ACL rules.
- **Unit tests of the plugin**: the providers against mock servers (Anthropic's thinking blocks and
  refusal, an error body echoing the key redacted, the OpenAI-compatible payload cap), the fallback to
  the local model, the wire and data refusals, the manifest of each build, the index parity with v2.
- **On a real instance** (dev, AVX-only Xeon, 2026-12-17): the build in the container; the data
  delivered through the pull and verified (GWARN034 opened, then resolved; a rebuilt plugin refusing
  the old index); the variant by memory (Q8_0 with 16 GB, Q4_K_M under a 2 GB container limit,
  GWARN034 "not enough memory" under 1.4 GB); 14 questions through the API on a cluster in error;
  an external provider through a mock endpoint (answer, 503 and the local fallback with GINF008, the
  key in no log); the kernel's OOM killer taking the plugin first under a lowered limit (a limit
  below the monitor's own needs then takes the monitor too, with or without Vigie: the test's limit,
  300 MB, did); the GUI.
- **What the 0.5B model answered there** (the final plugin; the retrieval found the pages in every
  case): useful answers for the states asked (WARN0084, ERR00119, WARN0179), `failover-limit`, the
  MCP server setting and the backup retention; "I don't know" for the replica in error 1236 (no such
  state open), the partner identity provider, "why is my cluster not healthy" and the French
  retention question; the French MCP question answered poorly; the out-of-domain questions refused by
  the program in both languages. 9 to 25 s per answer on that processor (Q8_0).

## Prototype results (2026-12-17)

History, kept for the figures: the pure-Go prototype measured before the decisions above (the
engine then chosen, GopherLLM, was replaced by llama.cpp the same day; the 0.5B base model by the
fine-tuned 0.5B).

Prototype: the retrieval (`rag/index.go`, `rag/search.go`), an `ask` command and engine benches,
pure Go, `CGO_ENABLED=0`, Go 1.26. Corpus: replication-manager `develop` at `fd68e59b1` and the
docs repository at `cac3967`.

**Host: the worst case.** An Intel Xeon E3-1245 v2 (2012), AVX only (no AVX2, no FMA), 8
threads, run with `GOMAXPROCS=4`, on a shared build host: the runs were paused (SIGSTOP) while
the host load was above 9, so some totals include pauses (noted below).

### Index

| | |
|---|---|
| Chunks | 6,693 (states with call-site comments, docs pages, implementation docs) |
| File | 10.2 MB (10,211,328 bytes) |
| Build | about 1 s |
| Retrieval per question | 0.6 to 34 ms |

### Engines (Qwen2.5-0.5B-Instruct Q8_0, the same ~1,040 to 1,160-token prompt, 4 threads)

| Engine (MIT, pure Go) | Load | First token | Decode | Total | Peak resident | Notes |
|---|---|---|---|---|---|---|
| **GopherLLM** `2d88991` | 0.07 s | 38.5 s | 5.6 tok/s | 49.8 s | 743 MB | reads GGUF directly; chosen |
| goinfer `7c5f6092`, f32 | 5.7 s | 151.3 s | 1.24 tok/s | 182.7 s | | one-time transcoded cache of 2.4 GB on disk |
| goinfer, int8 | 4.2 s | 96.7 s | 3.08 tok/s | 109.4 s | | one-time cache of 609 MB on disk |
| dlgo `16b1358` | 0.28 s | 331.1 s | 3.27 tok/s | 346.7 s | 630 MB | |

GopherLLM was 2.5 to 8.6 times faster to the first token, needs no transcoded copy of the model,
and loads by mapping the file. A second GopherLLM run with a smaller quantization (560 MB
resident) produced a degenerate answer.

### Quality per model (GopherLLM, k = 4 chunks of 900 characters, 200 tokens maximum, temperature 0)

| Model | Correct | Partly correct | Wrong | Gated | Per answer | Peak resident |
|---|---|---|---|---|---|---|
| Qwen2.5-0.5B-Instruct Q8_0 | not usable as a writer | | | 1 | 39 to 67 s | 735 to 929 MB |
| **Qwen2.5-1.5B-Instruct** (1.1 GB resident at load, the Q4_K_M file's size) | 3 | 6 | 0 | 1 (question 4) | 132 to 342 s, median about 200 s | 1,197 to 1,414 MB |

Qwen2.5-1.5B on this host: prompts of 846 to 1,318 tokens, prefill 88 to 120 s (about 10 to 12
tokens/s), decode 1.45 to 1.88 tokens/s when undisturbed; the slowest answers (questions 3, 4
and 5: 342, 293 and 310 s, decode 0.78 and 0.97 tok/s, prefill 247 s) include the pauses. The
0.5B model answered fast (prefill 21 to 43 s, decode 5.1 to 6.1 tok/s) but wrote steps and
settings the context did not contain (for instance a `mcp-server = api` value for question 10).

What the 1.5B answers got wrong, partly:
- a state paraphrased instead of explained: WARN0179 ("database(s) differ from configurator
  generated config") described as a difference in the number of databases;
- context read too literally: question 3 recited implementation function names from a backup
  document instead of the cause and the fix of error 1236;
- a detail inverted: a `keep-within=1d` example described as 7 days (question 7);
- a setting's meaning approximated and a key misspelled: `failover-limit` described as a count
  over a time window, `failover-max-slave-delay` written `fail-over-max-slave-delay` (question 9).

Most of these come from the context the program chose (too long, partly off-topic) or from
paraphrasing a state. The Sources lines were right in every answer: the program writes them.


## Open points

1. **The model in the -pull repositories (measured 2026-12-17, a decision for Stéphane).** The
   licence package carries the model as designed, and the instance's side of the -pull path is
   ready (the pull's data sync). What the model costs a -pull git repository, measured with
   replication-manager's own clone and pull (go-git, depth 1) from a smart-HTTP server on the same
   host (no network limit), on the slowest processor measured (Xeon E3-1245 v2, 4 CPUs, a host
   shared with builds):

   | Data in the repository | In git | Clone | Model update (both files replaced): pull | The instance's clone after the update |
   |---|---|---|---|---|
   | Q8_0 + Q4_K_M + index (929 MB of files) | 853 MB | 85.0 s, peak RSS 2,677 MB | 212.4 s, peak RSS 2,473 MB | `.git` 1.7 GB + 899 MB of files |
   | Q4_K_M + index (411 MB of files) | 372 MB | 36.8 s, peak RSS 1,400 MB | 48.5 s, peak RSS 1,301 MB | `.git` 739 MB + 393 MB of files |

   - GGUF does not compress, and git never shares the files between repositories: each instance's
     -pull repository holds its own copy (43 repositories today), and every model version adds as
     much again, in the repository and in the instance's clone: the back office never squashes, and
     go-git never collects garbage (a dev instance's `.pull` holds 780 MB today, before any model).
   - The GitLab that serves the -pull repositories had **700 MB free** of its 50 GB on 2026-12-17:
     38.7 GB of it in the 43 -pull repositories (median 113 MB, p90 4.0 GB, largest 5.1 GB). One
     instance with both variants would fill it.
   - The clone and the pull run inside replication-manager: the peak RSS above is the monitor's.
   - The pull runs every 60 s (a cycle still running raises GWARN013) under a 120 s timeout
     (`gitNetworkTimeout`). A pull that fails removes the clone's `.git` and clones again
     (`PullCloud18Configs`); a clone that fails fails the pull. Both variants in a repository: a
     model update already took 212 s without any network, so the pull fails and every cycle
     downloads the repository again, and from then on **no -pull delivery reaches the instance**
     (licences, plugins, News, the Cloud18 configuration), not Vigie only. Q4_K_M alone fits the
     timeout here, but over a link slower than about 4 MB/s it does not either.

   **Q4_K_M alone is saner** (less than half the size, the time and the memory, the variant that
   fits every host measured: 0.60 GB, 14 s on the slowest processor) but it does not remove the
   growth with each model version nor the timeout on a slow link. Recommended: keep the model out of
   the per-instance -pull repositories (the licence package's path, or one copy per release that
   every instance reads outside the config git lock with its own bound), Q4_K_M alone if it stays in
   git, after point 2. The builder adds the data to a seat's package only when the request asks for
   it (`Request.Assistant`, which the back office does not send today): nothing reaches a -pull
   repository before this decision. The core reads the model from `<ShareDir>/plugins/data/assistant/`
   whatever the path. With the decision comes the publication of each release's index for the back
   office: the release's plugin set (`share/scripts/plugin_publish_set.sh`) publishes the binaries
   and their manifests, not `build/plugins/data/` (the licence builder builds its own index).
2. **Q4_K_M against Q8_0.** On three questions on the EPYC, Q4_K_M answered "I don't know" to the
   retention question Q8_0 answered: the quality parity of the two quantizations of the fine-tuned
   model is to measure on the held-out set before Q4_K_M is shipped alone (point 1).
3. **The model's answers.** The retrieval finds the right pages (the French list included), but the
   0.5B model, fine-tuned on English questions, answers "I don't know" to some questions whose
   context holds the answer (French how-to questions, the generic "why is my cluster not
   healthy" with its open errors in the context): French and cluster-health questions in the next
   fine-tune (later fine-tunes exist, v3 and v4, not evaluated here), or an external provider.
4. **Proposed actions.** The plumbing is there (the actions offered, the check, the button); the
   model was not trained to propose one, so none is proposed until a fine-tune teaches it.
5. **Memory growth across calls** (prototype: 735 to 929 MB over 10 questions with the pure-Go
   engine): bounded by the memory cap and the idle stop; to measure with llama.cpp over many
   questions.
6. **The build hosts.** The signer source builds only with cmake (and `g++-aarch64-linux-gnu` for the
   arm64 package): the image builders get cmake in this change; the package build's runner needs
   both before the plugin's source reaches the signer's main, or the publishing builds fail. The
   darwin/arm64 build is made on a Mac.
7. **The ACL grant of `ask`**: `cluster-analyze` (the closest existing grant: an analysis, no change),
   as proposed.
