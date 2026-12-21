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
4. **The fine-tuned Qwen2.5-0.5B (v2) by default, an AI API key can substitute for it.** The model
   (Q4_K_M, one version) and the index are **data**: the files of a public git repository that each
   -pull repository links as a submodule (§ Vigie's data, decided 2026-12-18); replication-manager
   clones it apart, bounded, and runs the model when its memory allows it. No list and no checksum
   of the data: git delivered it, the plugin checks only that it can load it. Anthropic, Mistral or
   any OpenAI-compatible endpoint replaces the local model when the administrator sets a key; the
   local model is then the fallback.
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
GUI popup ──HTTP──> replication-manager (core)                         assistant plugin process
                    ├─ API handlers (Swagger, ACL)                     (assistantplugin-rag)
                    ├─ queue (bounded) + one worker                    ├─ index: SQLite FTS5 (data file)
                    ├─ live context builder ─┐                         ├─ retrieval + "I don't know" gate
                    │   (cluster state,      │ redacted, bounded       ├─ prompt assembly (training format)
                    │    user's ACL)         └──── ask (stdin) ──────> ├─ writer: llama.cpp | provider
                    └─ runtime (build, model,   <── answer (stdout) ── └─ Sources, states verbatim, action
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
  `golang.org/x/sys/cpu`), the signature, the licence, the `--manifest` (its wire, the memory it
  needs beyond the model), the data present (`FindData`: the index and the one model file, nothing
  read), the model run when its size plus that overhead fits (`ChooseModel`), and the bounds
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
  directory (`<datadir>/.pull-data/assistant`), the live context of a question and the states.
- **`server/server_pull_data.go`**: the data the -pull repository links as submodules, cloned apart
  (§ Vigie's data); `config.CloneConfigFromGit` no longer fetches submodules inline.
- **`server/api_assistant.go`**: the API (§ API).
- **The GUI**: the Vigie popup on every page and the Vigie card of the global settings (§ GUI).

### The plugin (private signer repository)

`source/assistantplugin-rag/`, built by `build.sh` (§ Build), signed in place by the Makefile's
`plugins-enterprise`, published under `enterprise/` and copied by the back office to the instances
whose plan includes the enterprise plugins.

- `engine/`: the thin cgo wrapper of `llama.h` (the bench's wrapper, speculative decoding
  removed), behind the `Engine` interface; a build without the `llama` tag has no local engine.
- `rag/`: the index reader, the question's analysis, the retrieval, the gate, the prompt in the
  training format, the states quoted verbatim, the action check, the French lists.
- `index/` and `cmd/assistant-index`: the index builder (§ The index), format `index.Format`.
- `provider.go`: Anthropic (Messages API), Mistral and OpenAI-compatible (chat completions).
- `manifest.go`: the build, the memory the plugin needs beyond the model file, the index format.
- `main.go`: the frames, the loading of the data (the index's format, llama.cpp's own GGUF load);
  tests: the retrieval checks, the providers against mock servers, the fallback, the wire and
  index refusals.

### The wire

Line-delimited JSON frames on the plugin's stdin and stdout (`wire.Frame`: a type and one payload),
at most `MaxFrameBytes` (1 MB) each, a longer line dropped whole. Any change to a frame or to the
manifest bumps `AssistantWireVersion`; each side refuses the other's version and says both.

| Frame | Direction | Content |
|---|---|---|
| `init` | core → plugin | wire, data directory, writer (`local` or a provider), the model file chosen ("" when none), endpoint, model, API key (in this frame only: never argv or environment, which `ps` and `/proc/<pid>/environ` show), thread cap, token cap, provider timeout, payload cap |
| `ready` | plugin → core | wire, engine and model loaded, index chunks, resident size, load time; `error` (cannot answer, exits), `localError` (no local model, the provider answers alone) |
| `ask` | core → plugin | request id, question, cluster, the redacted live state as facts (`Live`: topology, the settings the question names, the servers and their unhealthy replication channels), the open states (code, severity, from, message), the calls the user may make, the GUI pages the user may open |
| `progress` | plugin → core | request id, phase (retrieval, prefill, decode), tokens so far |
| `answer` | plugin → core | request id, text, `gated` and the unknown terms, the states quoted verbatim, `sources`, writer, fallback, provider error, actions (a call proposed, the settings to open with their location), error, stats |
| `cancel` | core → plugin | request id |

The core sends facts, the plugin writes the prompt (§ Actions, the structured context): no text of
the training format is written by replication-manager.

`--manifest` prints the `Manifest`: wire, name, tier, build (`avx2`, `avx`, `arm64`), engine, the
resident memory the plugin needs beyond the model file (`ModelOverheadBytes`, 220 MB), the index
format it reads and the providers. The data is not in it: the files are whatever git delivered to
the data directory (`wire.IndexFile`, and the one `wire.ModelExtension` file).

## Retrieval

### The index

`cmd/assistant-index -repo <checkout> -docs <docs.signal18.io clone>` builds one SQLite file
(`assistant-index.db`, format 2, 9,226 chunks and the places of 501 settings on 2026-12-18, about
5 s) from public sources only (T15); it is a file of Vigie's data repository (§ Vigie's data),
refreshed with it. Besides the chunks below, its `gui` table holds where the GUI shows each setting
(§ Actions, generated from the checkout's dashboard):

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
`bm25(chunks_fts, 4.0, 1.0)`. Its format (`index.Format`, 1) is in the file's SQLite `user_version`:
the plugin refuses an index of another format when it opens it, with both numbers, never reads it
wrongly. Any change of the schema or of the chunks' meaning bumps it.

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
fine-tuned model was evaluated with). The model is loaded as git delivered it: llama.cpp's own GGUF
load is the check (a file that is not a GGUF of an architecture it runs is refused there, with its
reason, GWARN034); no checksum, no list (decided 2026-12-18: git carries the integrity of what it
delivers).

**One model, run when the memory allows it.** The data holds one model file, the fine-tuned
Qwen2.5-0.5B v2 in Q4_K_M (decided 2026-12-17; a retrained model replaces it in the data repository,
nothing to change in the code). It needs resident its file size plus the plugin's
`ModelOverheadBytes` (220 MB: the 4,096-token context cache, the compute buffers, the index and the
process; measured on Q4_K_M, 535 MB peak for a 380 MB file, and on Q8_0, 661 MB for 506 MB, plus
64 MB): about 600 MB. Measured answer times (4 threads, prompts of about 1,000 tokens): 14.3 s on a
Xeon E3-1245 v2 (AVX only), 4.2 to 5.2 s on an AMD EPYC 8224P under load (AVX2), 4.6 s on an Apple M5
(arm64).

The memory available is `hostres.ReadMemory().AvailableBytes` (the cgroup's limit less its use,
bounded by the host's available memory) less `ReserveBytes` (512 MB), kept for monitoring. When the
model's need exceeds it, the local model does not start, the state says why with the need and the
memory available, and an external provider answers alone if one is set.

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

## Vigie's data: a git repository linked by the -pull repositories

Decided 2026-12-18. The model and the index are the files of **one public git repository** (for
example `signal18/vigie-data` on the GitLab of the -pull repositories): one version only, its
history replaced by a single new commit (an orphan) when they change, so it never grows. They are
inert without the commercial plugin, so the repository is public.

**The link.** Each -pull repository whose instance's plan includes the enterprise plugins links it as
the **git submodule `plugins/data/assistant`** (the back office adds it once, then moves its commit
when the data repository is replaced; § Open points 1 has the exact commands). An instance whose
-pull repository has no submodule behaves as before.

**The fetch, apart and bounded** (`server/server_pull_data.go`). replication-manager's -pull clone
never fetches submodules inline (`config.CloneConfigFromGit`: no submodule recursion; go-git's pull
never recursed): hundreds of MB would hold the pull, its 120 s timeout and the config git lock, and
stop every other delivery (licences, plugins, News, the Cloud18 configuration). After each pull,
`startPullDataSync` reads the submodules under `plugins/data/` (their URL from `.gitmodules`, the
commit the -pull repository's tree links) and, in its own goroutine (one sync at a time, the pull
never waits for it), clones each repository whose linked commit is not the one held:

- in a **child process**, the replication-manager binary itself (`pull-data-clone`, a hidden
  command), started at nice 19 and as the OOM killer's first victim, in its own process group:
  go-git holds a large object in memory while it clones (1.3 GB resident for this data, measured),
  never in the monitor; killed after 15 minutes;
- a **shallow clone** (depth 1) of the repository's default branch, refused when its commit is not
  the linked one (the link moves with the next delivery), then its `.git` removed: one copy of the
  files, 394 MB, no history kept on the instance;
- into `<datadir>/.pull-data/assistant.new`, swapped in for `<datadir>/.pull-data/assistant` only
  once complete (the old copy kept until then, removed after), the commit held written beside it
  (`assistant.commit`); the free space checked first (1.5 GB plus twice the copy in place, F3);
- an `https` URL only (a link of the instance's own -pull repository), through the same outbound
  guard as every git operation of replication-manager (no internal address);
- a failure keeps the data in place, is retried at the first pull 10 minutes after it (the pull
  runs every minute), and is said in GWARN034 when the data is missing; a success restarts the
  plugin on the new files;
- its environment holds only `PATH`, `HOME`, and the monitor's certificate (`SSL_CERT_FILE`,
  `SSL_CERT_DIR`) and proxy variables: an instance behind its own CA clones as its -pull pull does.

An instance without -pull (air-gapped) gets the same data by a copy of the repository's files in
`<datadir>/.pull-data/assistant`.

**Measured on the dev instance** (2026-12-18, AVX-only Xeon E3-1245 v2, go-git depth 1 over smart
HTTP from a server on the same host, the monitor running beside): the data repository is 373 MB in
git (the model barely compresses); the first clone took 53.7 s and an update (the version replaced by
an orphan commit, the old objects pruned) 34.7 s, 1.3 GB resident in the cloning process each time;
the child command itself, from a local path, 36 s. Both stay under the -pull pull's 120 s here, but
the data clone is not bounded by it: it runs apart with its own 15-minute limit, so a slow link
delays Vigie's data only. The download from GitLab adds the network time (373 MB: 37 s at 10 MB/s).

## Build

`source/assistantplugin-rag/build.sh` (run by the Makefile's `plugins-enterprise` instead of a plain
`go build` when a plugin source has one; it lists its binaries in `OUT/.<name>.built`, each one signed
and listed as enterprise):

1. llama.cpp fetched at tag b13432 and checked against its commit (34100709e7d8);
2. an index of the checkout built in the work directory (docs.signal18.io at the last commit before
   the replication-manager commit's date), and the deterministic retrieval checks run on it (the
   build fails if they fail); the index of the data repository is made with the same
   `cmd/assistant-index`;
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
| `assistant-enabled` | `true` (default), `false` | **approved 2026-12-17, default true: enterprise users see Vigie at upgrade**; Vigie runs when the plugin is delivered and verified, the licence covers it, its data is there and its model fits the memory; off, nothing starts and the GUI does not show it (T14) |
| `assistant-llm-provider` | `local` (default), `anthropic`, `mistral`, `openai-compatible` | approved 2026-12-17 |
| `assistant-llm-endpoint` | URL | approved; required for `openai-compatible`, optional otherwise |
| `assistant-llm-model` | model name | approved; the provider's model, no default |
| `assistant-llm-api-key` | secret | approved; `secret:"true"`, `json:"-"`: encrypted with the instance key before it reaches a config file or the config git repository (F9), held in the credential stores like any other server secret, never in the API's JSON (the status says only whether one is set), masked in the change log, never logged (F10), given to the plugin in its `init` frame only |

There is no setting for the model's location: the model is data, linked by the -pull repository and
cloned into `<datadir>/.pull-data/assistant` (the setting `assistant-llm-model-path` once proposed is
dropped).

The bounds are constants (§ Bounds); none is a setting.

## Bounds (F2, F3, F4, T18)

| Bound | Value |
|---|---|
| Requests running | 1 (one worker, one process) |
| Queue | 8 waiting; a full queue refuses (HTTP 429), the refusals counted; refusals in 3 distinct minutes of the last 10 open GWARN035, closed when the queue drains |
| Answer timeout | 600 s with a local model, 120 s with an external provider alone; then `cancel`, 5 s, kill; the next question starts a fresh process |
| Start | 120 s from `init` to `ready` |
| Memory cap | the memory available less the reserve, at most 2 GB (512 MB for a plugin without a local model); `VmRSS` read every 500 ms, the process killed above it; `GOMEMLIMIT` set to it (a soft limit for the Go heap only: the model's memory is C++); `oom_score_adj` 1000. A burst between two reads can overshoot the cap: the kernel's OOM killer, which takes the plugin first, covers it (seen on the dev instance under a lowered container limit) |
| Data clone | apart from the -pull pull, one at a time, in a child process at nice 19 and `oom_score_adj` 1000, 15 minutes at most, 1.5 GB free first (plus twice the copy in place), retried after 10 minutes; one copy of the files kept (no `.git`) |
| Threads | half the CPUs the cgroup allows, at least 1, at most 8; nice 19 |
| Idle stop | 10 minutes without a question |
| Outputs | 300 tokens; a frame 1 MB; an answer kept 15 minutes, 4 per user, 64 in all; the plugin's stderr 4 KB per line, 120 lines a minute |
| External payload | 32 KB sent, 2 MB of answer read |
| Live context | 12 servers, 4 unhealthy channels each, their error messages 512 bytes, 20 open states, 8 settings; written by the plugin in 4 KB at most |

Nothing is written to the config repository (T17, T25). Questions, contexts and answers are never
logged at INFO (they describe a client's topology); the plugin's own lines are logged at debug
level and carry none of them.

## Actions

An answer carries actions (`wire.Answer.Actions`, at most 4), each of a kind:

- **A call** (`call`): an existing API action of the cluster's open states that this user may run,
  offered by the core with each `ask`, each checked as its own REST call would be (an API token's
  narrowed grants included): today, starting the replication of a replica whose threads stopped
  (`server-start-slave`). The plugin keeps a proposal only if the model names one of them exactly, on
  a line `Action: <name> <target>`; the model running today was not trained to propose one, so none is
  proposed until a fine-tune teaches it. The popup renders it as a button that asks for a
  confirmation, calls the endpoint with the user's session (whose rights the API checks again) and
  shows the result (done, or refused with the reason).
- **A setting to open** (`open`), decided 2026-12-18: when the context (INFO) cites a setting the user
  can see, the program adds "open setting `<key>`" with where the GUI shows it, whatever the model
  wrote (the model only copies it, never writes a location). The popup shows an **Open** button: the
  cluster's page opens (or the instance's for a global setting), its tabs, its Setup section or its
  Maintenance panel, the row is scrolled to and highlighted; the popup stays open. Without the right
  to change the setting the page opens read-only, as it always does; without the right to read it,
  no action is offered (the pages the user may open travel with the ask, `wire.Ask.Pages`: a
  cluster's Setup and Configs to whoever reads its settings as its page does, `GET
  /api/clusters/{name}` with the secrets masked, its Maintenance to whoever also lists its backups,
  the instance's Setup to the admin account, the GUI's own rules). The same right decides whether
  the live context carries the settings the question names. (`GET /api/clusters/{name}/settings`,
  checked until 2026-12-18, has no ACL rule: it failed for every user and logged a denial at each
  question.)

The core keeps only what it offered (`assistantplugin.KeepOffered`): a call that is exactly one of
the ask's (its own copy kept), a location on a page of the ask, for the setting it names, its texts
short and plain; the plugin's checks are not trusted for what the GUI renders as a button.

### Where the GUI shows each setting (generated, shipped with the index)

`guimap` (plugin repository, run by `cmd/assistant-index`) reads the dashboard's source of the
checkout the index is built from, never a table kept by hand. esbuild turns each JSX file into plain
JavaScript, a small tokenizer reads it, and a walk follows each setting row (an object of a
`TableType2` array with its label and its setting: `clusterSetting`, `globalSetting`, or the setting
its control dispatches, rows made from a list of tuples included) to the table that renders it, then
up through what holds it (`TabItems` and chakra tabs, `SectionFrame`, `AccordionComponent`, the
conditions on the component's props, a filter of the rows by label, a hook that returns them) and
the components that mount it, to one of four pages: the cluster's Setup (its `sectionBlocks` key, such
as `isRepFailOverOpen`, and its `SETUP_GROUPS` sub-tab), Maintenance (its tab and the panel its gear
opens, such as `showArchiveSettings`), Configs, or the instance's Setup (the global settings). A row
whose place it cannot decide is left out (no Open for it); a row shown in two places keeps the first
page, then the shortest way. The table is the index's `gui` table (format 2).

Coverage on 2026-12-18 (`develop` with this change): **501 of the 1,249 settings** of
`config.Config` are placed (most of the others have no row in the GUI), from **527 of the 559
setting rows** the dashboard has (94 %); 25 settings of rows are not placed (the marketplace's
pricing and gateway, filtered by labels at run time, the resource manager's ratios, three app
container settings, one preserved-config setting), 21 are shown in two places, 4 names the
dashboard changes are not settings (API names of their own: `backup-binlog-type`,
`backup-binlog-script`, `proxysql-bootstrap-servers`, `reset-graphite-filterlist`). The test of the
build checks that every key listed is a setting of `config.Config`, that the places of each kind are
the ones the GUI shows (`failover-limit`, a Monitoring inner tab, a proxy type tab, the retention of
the archives, a Configs accordion, a global card) and that at least 80 % of the rows are placed.

### What the structured context needs (decided 2026-12-18, with the retrained model)

The model is to read a context in three sections and answer in the same shape: **ACTION** (the MCP
tools and API actions this user may run, filtered by rights), **STATE** (the live states relevant to
the question, verbatim), **INFO** (the documentation: user doc, API and settings first,
implementation last), with Qwen3-0.6B (non-thinking) as base. The prompt is written in one place, the
plugin's `rag/prompt.go`: replication-manager sends facts (`wire.Live`: the topology, the named
settings, the servers and their unhealthy channels; the open states; the calls; the pages) and the
plugin writes them in its model's format (`LiveText` writes today's lines), so a retrained model
changes the plugin and its data, never replication-manager. Missing for ACTION: a catalogue of the
calls beyond `server-start-slave` (the core offers the actions of the open states only), the MCP
tools as actions (none is offered: an MCP tool is for an MCP client, a GUI button calls the API),
and the parse of the answer's ACTION section (the line `Action:` today). The chat template applied to
Qwen3 must open the answer with the empty thinking block of its non-thinking mode: llama.cpp's
`llama_chat_apply_template` reads Qwen3's template as ChatML and does not add it (`engine/llama.go`).

## The user's context: questions without a selected cluster

Decided 2026-12-18: Vigie never needs a selected cluster. Without one, a question is answered from
the asking user's context, gathered by the program (`server/assistant_user.go`), never chosen by the
model:

- **The clusters the user sees**, as the cluster list shows them (the ACL of `GET /api/clusters` on
  each cluster), at most 50, each summarized: its topology, its database servers counted by state,
  its open states counted (every domain) and its errors named (at most 5, their messages cut), and
  **the user's rights there**: the roles, then what the grants let the user do beyond reading
  (change its settings, switchover, failover, back up, restore, provision, manage its accounts,
  delete it), "read only" otherwise.
- **The credit** the user's session carries (below), when it carries it.
- **A cluster the question names** is resolved among the user's clusters: a word of the question
  that is a cluster's name, else a word of three letters or more that starts the name of one and only
  one ("why is dev3 red?"); the question is then about that cluster, as if it were selected (when the
  user may ask about it: `cluster-analyze`), with the user's context too; a cluster the user sees
  but may not ask about is answered from the summaries, with a note saying so. A question about one
  cluster that several match ("why is dev red?", or "my cluster" for a user who sees several) is
  answered at once by the program, which asks which one (writer `program`, no model). A question that
  names several is the user's, answered from the summaries. Documentation and how-to questions need
  no cluster: their context is the documentation, as before.
- **The state of the user's clusters is the program's answer**, never the documentation's nor the
  model's (decided after a live test, where "Which of my clusters has errors?" got "I don't know"):
  a question about the live state of the user's clusters ("Which of my clusters has errors?",
  "Lesquels de mes clusters sont en erreur ?", "état de mes clusters", "what's wrong?" with no
  cluster selected; a how-to is never one) is answered at once from the facts
  (`assistantClustersStateAnswer`): each cluster the user sees that has open errors, with each
  error's code and message quoted verbatim (5 at most, then their count) and its count of warnings,
  then one line for the clusters with warnings only and one for those with nothing open; a user who
  sees no cluster is told so, with the Create a cluster offer when it applies. Asked with a cluster
  selected, the same question about "my clusters" gets the same answer. In the plugin, a question
  about a live state (about the cluster or the user, with the words of a state: error, wrong, red,
  down, état…) is never gated by the documentation.

The facts travel in `wire.Ask.User`; the plugin writes them as lines of the live state (`UserText`,
`rag/prompt.go`: "User …: N clusters", one line per cluster, "Plan: …", "Credit: … credits (as of …)", "Debit allowed (limit … EUR)") for a question
about the user's own context (`Query.AboutUser`: their clusters, their credit or plan, creating a
cluster, in English or French) or about a cluster; a question about the user's context is never
gated, and the names of the user's clusters never make a question "not covered by the
documentation". In the structured context to come, these lines are the STATE part.

**What leaves the instance with an external provider.** The user's context follows the rule of the
cluster's live state: no secret is ever in it (no credential field exists in it; the states'
messages are the ones the GUI shows, which never hold a secret, F10). When the writer is the external
provider (`assistant-llm-provider`), the lines the plugin writes for a question about the user's
context or about a cluster are part of what is sent to it: the names, topologies and server counts of
the clusters the user sees, their open errors with their messages, the user's rights there, and the
plan, credit and debit of the session. A documentation question sends none of them, and a question the
program answers (the state of the user's clusters, "which cluster?") sends nothing at all. The
popup's notice says "the redacted state of your clusters" when no cluster is selected.

### The plan, the credit and the debit: claims of the Cloud18 sign-in, never a call to the CRM

replication-manager never calls the CRM (Stéphane's rule). The user's Cloud18 account reaches it
through the session the user signs in with, as claims of the realm's token (names decided on
2026-12-18; the CRM writes them to the realm and a mapper puts them in the token, § Open points 8):

| Claim | As the CRM writes it | `config` constant | What |
|---|---|---|---|
| `cloud18_plan` | string | `Cloud18PlanClaim` | the person's Cloud18 plan |
| `cloud18_credit` | string with two decimals (`"1000.00"`) | `Cloud18CreditClaim` | the credit balance in credits, 1 credit = 1 EUR |
| `cloud18_credit_at` | string, RFC 3339 | `Cloud18CreditAtClaim` | when the CRM wrote that balance |
| `cloud18_debit_allowed` | `"true"` or `"false"` | `Cloud18DebitAllowedClaim` | the person's contract allows going into debit |
| `cloud18_debit_limit` | string with two decimals, optional | `Cloud18DebitLimitClaim` | the debit limit, in EUR |

`VerifyCloud18Token` reads them (`config.Cloud18User.Plan`, `Credit`, `CreditAt`, `DebitAllowed`,
`DebitLimit`; a number is read too for an amount, and the JSON `true` for the debit; a plan longer
than 64 characters, an amount that is not a finite number or a date that is not RFC 3339 is read
as absent, and debit is allowed by `"true"` only) at every point a session is made from a realm
token: a Sign in with Cloud18
(`cloud18SSOSessionInfo`), a request carrying a realm token (`cloud18TokenSession`, one session per
token), a password login made with a Cloud18 login (`ssoLogin.cloud18Account`) and the resume of a
session after a restart (`cloud18ResumeSession`, which asks the realm for a new token). Each session
carries them in its user info (`cloud18Account`, under the same names, an amount as a number and the
debit as a boolean, left out when absent).

At a question, Vigie reads them (`assistantSessionAccount`) from the realm's **current** token when
the session carries a Cloud18 login (`cloud18CurrentAccount`): the session's login goes through
`Cloud18LoginAccess`, which keeps the realm token until it ends and refreshes it then (one call to
the realm per token lifetime), and the token is verified and must be the session's person's. So a
balance the CRM wrote after the sign-in reaches Vigie at the next renewal of the token, without a new
sign-in. The realm's current token is the truth: a claim it no longer carries is absent, even if
the sign-in's token carried it (the mappers put the claims in every token of the client scope,
refreshed ones included, so a missing claim means the account no longer has it). The wait is
bounded (2 s), and one read of a login runs at a time: a question asked while it runs waits for its
result (so two questions around a refresh read the same account, and the offer cannot flip between
them). A realm slow, out of reach or refusing the login never holds an answer: the claims the
session was issued with are read then, and a failed read is kept 30 s
(`cloud18AccountRetryWait`), so the questions meanwhile read them at once rather than waiting on the
realm each time (a refused login is not asked again for longer: `Cloud18LoginAccess` keeps the
refusal), as for a session without a login (a request carrying a realm
token, whose session is that token's). The balance's date travels with it, and the note about a
balance says when a new one is read.

Until the realm carries them, nothing is said about credit or plan, and nothing paid is proposed;
the creation stays free, and offered, for the instance's admin and the person who registered it
(below).

### "Create a cluster": an ACTION entry, by the rule of the cluster creation

A user who sees no cluster and may create one is offered the flow `create-cluster`
(`wire.ActionFlow`): an Action entry "Create a cluster" that opens the GUI's New cluster window after
a confirmation, the creation itself checked by its own API call as the user. Whether the user may and
whether the user pays is decided by the rule of the cluster creation, not again by Vigie:
`clusterCreatePathOf` (`server/server_selfservice.go`), the rule `clusterAddAuthorize` applies to
`POST /api/clusters/actions/add`:

- **free**: a holder of `cluster-create` (or of `prov-cluster` outside a sponsorship), and, decided on
  2026-12-18, **the instance's admin** (`global-admin-show`, or the admin login on an instance with no
  cluster yet) and **the person who registered the instance** (`cloud18-gitlab-user`), in a session
  they signed in to (never through an API token, whose narrowed grants decide alone), the registered
  person in a session of the Cloud18 realm only (`isCloud18LoginSession`: the session carries the
  realm token or login whose identity the realm proved, with a verified email; a session of another
  OAuth provider, whose email may not be verified, or a local account of that name never matches):
  offered whatever the credit;
- **self-service** (an SSO identity without them: the creator sponsors the cluster on the default
  unit plan and pays it): offered only when the instance takes self-service clusters
  (`selfServiceStatusFor`, cached, no script run for a question) and the session's account pays
  (decided 2026-12-18): a positive credit, **or** a contract that allows going into debit
  (`cloud18_debit_allowed` `"true"`, whatever the balance, with or without a credit claim; the
  debit limit is not read for the offer, as the rule was given, and the creation path reads
  neither the credit nor the limit);
  otherwise, with a credit of zero or less, the program's note says so, with the balance's date,
  where credit is added (`https://www.signal18.io/members`) and when the new balance is read (at the
  renewal of the Cloud18 sign-in, or a new sign-in; at zero it says "no credit left", below zero the
  balance); without a credit claim and without debit, nothing is offered or said;
- **refused**: nothing is offered.

The program attaches the offered flow and its notes to an answer about the user's own context,
whatever the model wrote.

### The catalogue and the requests to do something

Two live failures on a dev instance (2026-12-18) decided this part: "tu as quoi comme applications au
catalogue" got "I don't know" from the model, and "tu m'aider a creer une nouvelle appllication" was
gated on three words (two French words the domain list did not know, and a typo). Both are live data
and requests, not documentation: the program answers them from facts (`server/assistant_catalogue.go`),
asked with or without a selected cluster.

- **The app catalogue** ("tu as quoi comme applications au catalogue", "which templates can I
  deploy?"; a how-to about templates and a question with the words of a state are not catalogue
  questions): the templates the GUI's New server window lists (`appTemplateCatalogue`, taken out of
  the list handler `GET /api/clusters/{clusterName}/templates/apps`, which calls it too: one list),
  of the cluster asked about, else of the first cluster the user sees whose catalogue they may read
  (that GET's ACL). Each template is read with the GUI's reader in a read-only form
  (`Cluster.ReadTemplateContent`: `GetTemplateContent` without rewriting a local copy in its
  canonical form and without syncing the repository; a question never writes nor fetches), for its own fields, which decide its kind and its short
  description: an application on the cluster's database (`app-db-auto-create`), a data service
  (`app-stateful`, or a monitor: `app-monitor-mode`), else a web server, runtime or tool; its image
  (`prov-app-docker-img`), port (`app-port`) and monitor. 100 templates at most; a template that does
  not read is named. With the answer, **Create an app in <cluster>** when the user may add one there.
  A question never clones nor syncs the template repository (a network wait inside the request): it
  lists the repository from its cache only (`appTemplateCatalogue`'s `cachedOnly`; a repository
  configured but never read, `Config.AppTemplateRepoNeedsClone`, is left out and the answer says so,
  the GUI's New server window reads it), and reads each template with `ReadTemplateContent`, which
  reads the repository's cache only (a template not in it is named, not fetched).
- **A request to create an app, add a server or create a cluster** (`assistantActionOf`: a creation
  verb, English or French, then its object within three words, "new" then its object at once; an
  object misspelt by one edit still counts, never two: replication is two edits from application;
  a dashed name such as `cluster-create` is never the verb): answered with the GUI's own window for
  it, an ACTION flow opened after a confirmation, with the user's rights, the creation then checked by
  the window's own API call:
  - `create-app`: the New server window of the cluster `Action.Target`, its type set to app, offered
    in each cluster asked about (else each the user sees, 3 at most) where the user may add one (the
    right of `POST /api/clusters/{name}/actions/addserver`: `cluster-create-monitor` or
    `app-deployment`), with the catalogue; without the right, the answer says which grant;
  - `add-server`: the same window, its type left to the user;
  - `create-cluster`: the New cluster window, by the rule of the cluster creation (above), also for a
    user who has clusters and asks.
- **A request to act on a cluster from its page** (a backup, a restore, a switchover, a failover, a
  rejoin, a restart, a provisioning; English and French): answered from the documentation by the
  model, never gated, with **Open <cluster>** (`open-cluster`: the cluster's dashboard) for the
  cluster asked about or the only one the user sees. Nothing is executed from the chat: the user acts
  on the cluster's page, with its own confirmations.

In the plugin, the "I don't know" gate never fires on a request to do something
(`Query.AboutAction`: a verb of an action and an object it acts on, a setting's dashed name aside),
and it reads French and typos before it decides: the domain list knows aider, nouvelle/nouveau,
application, appli, catalogue, disponible; a term neither the list nor the index knows is read as the
list's French word one or two edits away (`glossNear`), else as the documentation's word
(`Index.Correct`: the words of the chunks, 16,938 on the current index, read once in about 225 ms
when the plugin opens the index; one edit up to 7 letters, two from 8, none under 5; the most used
word among the nearest), and then serves the search as that word would. The edit distance is one
implementation for the core and the plugin: `utils/textdist` (optimal string alignment, in runes).
A question out of the domain is still gated.

**Testing a plugin branch on a dev instance.** An instance that receives the enterprise plugins by
delivery (the pull of its delivery repository, `syncPluginsFromPull`) replaces a locally built
plugin with the delivered one whenever the two files differ, at start and at each pull: a plugin
built from a signer branch at deploy time (`PLUGIN_SIGNER_SOURCE_BRANCH`) is replaced by the
delivered nightly, built from the signer main, within seconds of the start (found on 2026-12-18:
the running binary had none of the branch's functions). The core of a branch is tested there; its
plugin part is tested on the index (the plugin's tests, and its reading of the instance's real
index), and reaches the instance once merged and delivered.

### The creation windows, asked in the chat

Decided on 2026-12-18 ("why not ask what the forms ask?"): a request to create a cluster, an app or
a server is not answered with an empty window. The program asks, in the chat, the questions the
window asks, then opens the real window prefilled with the answers; the user still reviews and
confirms there, and nothing is created from the chat (`server/assistant_forms.go`).

- **One list of the fields** (T2): `share/assistant/forms.json`, read by the windows (the New
  cluster window, the New server window in app mode and in server mode: their checks and messages,
  their monitor types, through `src/utility/formSpec.js`) and by the program (embedded with the
  share files). A field is asked when it is required or has no default.
- **The program drives the steps**: one question at a time, the field's list as buttons (the
  cluster's app catalogue, the orchestrators available, the plans, the monitor types; a default as
  its own button: the instance's orchestrator, the template's port), each answer checked as the
  window checks it (required, a port a whole number from 1 to 65535, a value of the list) and asked
  again with the window's own message when it fails. Cancel (or "annuler", "stop") at any step; a form
  is forgotten after 10 minutes without an answer, on a new conversation, and one per user is kept
  (1,000 in all, F4). Only the last answer's choices can be clicked (an older answer's are shown
  disabled), and a Cancel with no question waiting is answered by the program ("Nothing to cancel"),
  never sent to the model. Every question shows a Cancel button.
- **A step takes only an answer that fits it** (decided on 2026-12-18, after "enter dev4" was read as
  a template): a choice of its list, read as written, by its last part ("wordpress" for
  wordpress/wordpress), by the start of one choice only, else one edit away (two from eight
  letters); or a value of its type (a port, one word for a name or a host). Anything else is never
  forced into the form:
  - a new request (a question, a request to open a cluster, to change a setting, to create
    something, about a state or the catalogue; one word without a question mark is never one)
    drops the form, said in one line ("Create app abandoned."), and is answered: by the program,
    the line first; by the model, the line as a note of its answer (`Ask.Notes`, which the runtime
    adds to the answer whatever the plugin wrote);
  - a plausible answer the window refuses is asked again with the window's message and the
    choices as buttons (only those it matches, when it matches several), without the catalogue
    again.
- **The window opens prefilled** as soon as the last answer arrives, from a flow (`create-cluster`,
  `create-app`, `add-server`) whose `prefill` holds the answers, marked `Auto` (the GUI opens an
  auto flow at once, without its confirmation; its button opens it again); the user's rights are
  checked as for the window itself (the cluster creation rule, the right of
  `POST .../actions/addserver`), and the creation is the window's own API call, as the user.

### Information or action: the state of a cluster, opening a cluster

Decided on 2026-12-18, after "quel est le status de dev4" got "I don't know": the program tells
information from action before anything reaches the model (`server/assistant_state.go`,
`assistantProgramAnswer`).

- **Information: the state of a cluster.** "quel est le status de dev4", "status of dev4", "how is
  dev4?", "comment va mon cluster", "what's wrong with dev4", "qu'est-ce qui ne va pas sur dev4",
  "état / santé / health de dev4", a keyword misspelt ("statsu"): at most 12 words, never a how-to
  nor what a word or a code means. The cluster is the one the question names (its name, the start of
  one name only, else one typo away from one name only), else the selected one, else the user's
  only one; none named among several: the state of all of them. The program answers at once from
  the facts the cluster's page shows, to a user who may read its servers (a member read):
  - its topology; its database servers, each with its role and state and every replication into it
    (the native channels and the CDC feeds), running with its delay, or its threads and its errors;
  - its child clusters, with the links from it into them and their indexes; its own indexes, with
    their state and their error;
  - its proxies and apps, up or down;
  - its open states, errors then warnings, each code with its message verbatim;
  - its last failover or switchover (`Cluster.LatestCrash`).

  The cluster's page is only suggested under it (a button), never opened in its place.
- **The diagnosis** (decided on 2026-12-18, after "why is dev3 failed?" got no reason;
  `server/assistant_diagnosis.go`). Before the facts, the answer says why, from deterministic rules
  applied to the monitor's state of each database server, proxy and app correlated with what the
  cluster's orchestrator observes of its service (the `ServiceObserver` facet: on OpenSVC v3, each
  instance's node, availability, monitor state, frozen, stopped on purpose, provisioned; other
  orchestrators do not tell yet, and the answer says so). The reads run in parallel within 4 s; a
  read not back in time is said, never waited for. The rules, the most severe first, each citing
  the facts it used:
  - every database server down and its service stopped on the orchestrator: "stopped on the
    orchestrator (stopped on purpose / absent: not provisioned), not a database crash";
  - every database server down while its service runs: "the databases do not answer: a network or
    a credential problem", with the monitor's last connection error (WARN0171);
  - the orchestrator does not answer;
  - a failed master while replicas run: failover territory, with what failover-mode,
    failover-limit and the failovers done mean;
  - one server, proxy or app down because its service stopped, or down while its service runs;
  - a frozen service, a stop or start that failed on the orchestrator; a server in maintenance.

  The suggestion under it: the card that starts the stopped services (the MCP tool
  `cluster-start`, § Actions through MCP) when the user may launch it, else the cluster's page;
  for services absent from the orchestrator, their provisioning (Provision Cluster, on the page);
  for frozen ones, their page.

### Actions through MCP

Decided on 2026-12-18 ("it did not launch the actions"; "there is already MCP"). Vigie launches
actions, and every action it launches is an MCP tool of this instance, run in process. The tools,
their handlers, their ACL and their logging are the MCP server's own, so there is no map of
actions of Vigie's own.

- **The catalogue:** the MCP tools that act (not get-, list-, check-), the ones the user may call on
  the cluster. That means the REST rule of the call each tool mirrors, checked as the MCP server
  checks it.
- **The card** (`wire.ActionRun`, `RunAction`) is built from the tool's own schema:
  - what the tool does (the first sentence of its description);
  - its arguments, prefilled by the program (the cluster, a server…);
  - its MCP `destructiveHint`.

  Nothing runs before the user clicks Run. For a destructive tool, the target's name must also be
  typed: its app, proxy, server or cluster. The GUI checks the name, and the server checks it again.
- **Missing arguments:** a card missing required arguments shows "Fill in". That sends
  `run <tool> on <cluster>`, which asks the missing arguments in the chat with the form machinery.
  The cluster's servers, proxies or apps are offered as buttons. The last answer gives the card to
  run.
- **Creations keep their windows:** a creation with a GUI window of its own (child or staging
  cluster, app) stays the flow that opens it.
  - A request to create a child or a staging cluster ("create a child cluster", "un sous-cluster",
    "un cluster enfant", "a staging cluster") is answered by the program with that window's
    button: for the parent the request names, else the cluster selected, else one button per
    cluster where the user may create one (`assistantChildCreateAnswer`). It never opens the New
    cluster form.
- **Execution:** `POST /api/assistant/actions/run` calls `CallToolAs`:
  - as the session's user, the way the REST API takes it (`principalOf`: the login JWT, or the API
    token with its scope). `mcp-server-auth`, the MCP server's policy for its own clients, does not
    apply. On an instance registered to Cloud18 it refused a password login's run, although the
    same user may run the same action from the menus.
    - The consequence: an instance that restricts its MCP (`mcp-server-auth = cloud18`) still lets
      its password logins run, from Vigie, the tools they may run.
    - Each tool's reach is its `toolACLPaths` rule, as on the MCP server.
    - This is a security-relevant choice, for the maintainer to confirm;
  - a destructive tool needs its target's name typed. One that names no target is refused: it runs
    from its page, never from a card. The typed name is the card's safeguard against a wrong
    click, taken from the first argument that names a target (app, proxy, server, index, link,
    then the cluster); the tool's ACL is the gate;
  - through the tool's ACL, always checked;
  - with its own handler;
  - logged in the cluster's log as every acting tool call (F11).

  The registry is the running MCP server's, or Vigie's own (the same tools, no transport) when the
  MCP server is off.
- **The result** is on the card: the tool's status, or its refusal. A cluster start is followed
  (`Follow`: get-cluster-services every 3 s, two minutes at most), so the card shows each service's
  outcome as it comes.
- **Settings:** a cluster's setting is applied through `cluster-set-setting`, the settings API's
  own set. A switch takes on or off there: the state is set, never toggled. An instance's setting
  has no MCP tool and keeps the global settings API.
- **Wire and plugins:** `Run` is a new optional field, so the wire version is unchanged. A plugin
  built before the field drops it from its copy of an action; the runtime keeps the ask's own copy
  (`KeepOffered`), so the card arrives whole.
- **Questions read as a state question** also include "pourquoi dev3 est en échec ?", "why is dev3
  down?" (why + failed, down, stopped, red, panne…), unless the question holds an error number,
  which stays the documentation's. A different digit is never a typo of a cluster's name (dev3 is
  not dev4).
- **Action: opening a cluster.** "enter dev4", "open dev4", "va sur dev4", "ouvre le cluster dev4",
  "show me dev4": the verb, then one word that names a cluster the user sees. Opening a page changes
  nothing: the flow `open-cluster` is marked `Auto` and the page opens at once; several clusters
  matching get a button each.
- **Next, in a follow-up change:** the INFO part of such an answer built by the program (for each
  open state and degraded element, the retrieval queries it writes: the state's own documentation,
  the user documentation, the CDC documentation, the API, the GitHub issues, each entry labelled
  with its source and linked). The state answer is the core's and the index is the plugin's: it
  needs a request of the core to the plugin for the retrieval alone (a field of the wire and a
  capability the plugin declares, so that an older plugin is never asked), not done yet. The three
  role prompts are § What Vigie can do, what to do next.

### What Vigie can do, what to do next (decided on 2026-12-21)

Four live failures on a dev instance, asked by a user with no cluster and no grant there, then by the
admin, decided this part (`server/assistant_help.go`): "Quel calalogue produit tu peux deployer" got
an invented setting and an unrelated link (the typo hid the catalogue), "peux tu me proposer un
cluster de base de donnée" got "I don't know" (proposer was no verb of a creation), "que peux tu
faire ?" and "Comment j'avance" got "I don't know". None of them is a documentation question: the
documentation never covers them, and **the gate's "I don't know" is never the answer to a question
about Vigie itself or about what to do next**. The program answers them, from the asking user's own
rights and clusters, and offers only what those rights allow; a user without any is told plainly
what is possible here and whom to ask ("To get access to a cluster, ask the administrator of this
replication-manager to grant you one."). The refusal stays the answer to a precise question the
documentation does not cover: an out-of-domain question is never read as one of these (the
routing evaluation below).

- **The routing words read through a typo** (`assistantRouteText`): a word of five letters or more
  one edit from a word of `assistantRoutingWords` (catalogue, template, application, produit,
  product, deploy, aider, faire, avancer, commencer, maintenant... in English and French) is read as
  it, never two edits (replication is two from application), "modele" left out (models means the
  model). The plugin reads them the same way before its index's vocabulary (`routingNear`, with the
  French list's catalogue and produits), so a misspelt catalogue word is never corrected into a
  rarer word of the documentation.
- **The catalogue** (§ The catalogue): also "quels produits peux-tu déployer", "which products can I
  deploy", a word misspelt. Its answer adds what a new cluster runs: the database engines and the
  proxies, from `Cloud18ClusterOptions` (the lists of the MCP tool `list-cloud18-cluster-options`:
  mariadb, mysql, percona, postgres; haproxy by default, proxysql). A user who reads no cluster's
  catalogue gets the instance's (`ListAppTemplates` without a cluster: the names of the repository's
  cache and the shared templates, never cloned by a question; the list the self-service status
  gives every identity), the engines and the proxies, then: the New cluster window when the rule of
  the cluster creation offers it, the credit note when it says why not, else whom to ask.
- **Asking for a cluster in other words** (`assistantActionOf`): proposer, propose-moi, monter,
  monte-moi, suggest, build, provide, fournir, "set up", "spin up", "mettre en place" (these verbs ask
  for a cluster only: "set up a Minecraft server" stays out of the domain), a verb misspelt by one edit
  ("proposr"), never in a question about how or why ("How do I provide a cluster name?"); and a want
  without a verb: "je veux un cluster", "il me faut un cluster", "j'ai besoin
  d'un cluster", "I need a new cluster", "give me a cluster", the object right after the want or after
  an article only (never a possessive: "I want my cluster to fail over" is an action on it), never in
  a question about a need ("do I need a proxy?"). They start the create-cluster flow (§ The creation
  windows), or say why not.
- **What Vigie can do** (`assistantIsCapability`): "que peux-tu faire", "qu'est-ce que tu sais faire",
  "tu sers à quoi", "comment tu peux m'aider", "aide", "help", "what can you do", "how can you help
  me", "who are you", a greeting alone. The answer (`assistantCapabilityAnswer`), each line only when
  the user's rights allow it, each checked as its REST call is: answer questions on
  replication-manager (documentation, settings, API, states); the state of the user's clusters and
  why one is in error (the clusters whose servers the user may read); change a setting through the
  confirmation card (the clusters whose settings the user may change); launch the MCP tools that act
  (the clusters where one is allowed); create a cluster (the rule of the cluster creation: offered,
  or the credit note, or "not for you on this instance"); the catalogue, the engines and the proxies,
  and an app in the clusters where the user may add one. Then 3 or 4 example questions as buttons
  (`ActionReply`), each one the user's rights answer, and Create a cluster when offered.
- **What to do next** (`assistantIsNextStep`, the whole message): "comment j'avance", "je fais quoi
  maintenant", "par où commencer", "que dois-je faire", "what next", "where do I start", "what
  should I do". The answer (`assistantNextStepAnswer`), from the user's own state: no cluster, the
  creation (or why not and whom to ask, then two questions to start with); clusters with open errors,
  each named with its count and its first error verbatim, and "What is wrong with <cluster>?" as a
  button for each the user may read (the diagnosis, § Information or action); otherwise two or three
  useful next steps (the state of a cluster, an app of the catalogue where the user may add one, the
  backups). The capability list follows.
- **Role lines** (the plan of 2026-12-18): three one-line headers before SystemV5, chosen by the
  program's reading of the question (`rag.RoleOf`: assistant for the user's own context, operator
  for a cluster, its live state or a request to do something, documentalist otherwise). Measured on
  the evaluation below, they make the model running today worse (English held-out correct 30 to 26
  of 42, 3 inventions where there were none, an out-of-domain French question answered): the model
  was trained on SystemV5 alone. `rag.RoleHeaders` stays off. **The next retraining must train with
  them**, then they are measured again.
- **A refusal of a question that is not a precise one** (the gate's, `Answer.Gated`, or the model's
  own, its whole text `wire.Refusal`: an answer that begins with "I don't know" and goes on is an
  answer) is replaced by the capability answer, its first line "I don't know this from
  replication-manager's documentation." (`assistantplugin.Fallbacker`, held by the ask:
  `assistantFallbackFor`, built only when the plugin refuses, from a copy of the request detached
  from its context; never filtered by `KeepOffered`, which keeps what an ask offered: the answer is
  the program's, from the user's rights, as its own answers are). A precise question in lower-case
  words only ("how do I switch the waf to blocking mode") is read as not precise: it gets the one-line
  refusal and the list, a known limit (it is still refused). Precise
  (`assistantPrecise`): a state code, a number, an identifier (a dash, an underscore, a slash or a
  dot inside a word; a French pronoun after a dash is none: est-ce, peux-tu), or a name written as
  one (a capital past the sentence's first letter: MongoDB, WAF, France). A precise question keeps the
  plain refusal, which names what is not covered. On the evaluation, 15 of the 130 out-of-domain
  questions are not precise ("Comment faire une pâte à crêpes ?"): they get the one-line refusal
  then the capability list; every one is still refused.
- **The documentation in the prompt as text** (`index.PlainText`): the HTML of a docs page (the plans
  table of the registration page: rows of `<tr style=...><td>`) is written as lines of cells,
  every other tag dropped, the entities decoded, by the index builder before a section is split (a
  code block keeps its tags) and again by the plugin for each INFO entry (an index built before, whose
  chunks start or end inside a tag).
- **The API reference pages ranked lower** (`apiClientWeight`, 0.5 as the implementation notes): the
  879 chunks titled "API Client Usage > ..." of docs.signal18.io repeat, page by page, the endpoints
  the index holds once each from the Swagger with their grant, and took the place of the page that
  answers a how-to naming a word of a path.
- **One preparation for the plugin and the evaluation** (`rag.Prepare`): the reading, the gate, the
  actions, the documentation, the state, the system and user prompts; the plugin answers from it,
  and `cmd/assistant-evalprep` writes the evaluation's prompts from it.
- **The API reference pages stay for a question about the API** ("via l'API", curl, endpoint, REST):
  ranked as any page then (measured: "Comment faire pour définir les paramètres d'index via l'API ?"
  lost its answer without them).

**Evaluation (2026-12-21)**, the model delivered today (Qwen3-0.6B fine-tune v5.2, Q4_K_M, context
4,096, greedy, the index of 2026-12-21), 459 questions: the 420 of the v5.2 evaluation (prototype,
known failures, human, retrieval, out of the domain, 101 held out with their references) and the 39
of this change (`route`: the four live failures and their variants, English and French, typos),
the prompts written by `cmd/assistant-evalprep` (the plugin's own path) before and after, graded by
the same script:

| | before | after |
|---|---|---|
| route questions the program answers (39) | 4 | 39 |
| route questions the plugin refused (39), the program now answering them | 27 | none reach it |
| held out, English: correct / partly / wrong (42) | 30 / 8 / 4 | 30 / 8 / 4 |
| held out, French: correct / partly / wrong (37) | 9 / 25 / 3 | 10 / 24 / 3 |
| false refusals (79) | 0 | 0 |
| out of the domain refused (150) | 149 | 149 |
| expected facts of the known failures, English / French | 14/14, 9/13 | 14/14, 9/13 |
| answers citing their context | 274 of 275 | 272 of 273 |
| inventions (a code, URL, path, setting or tool not in the prompt) | 2 | 0 |

The routing of every question of the evaluation by the core (the requests, the states, the catalogue,
what Vigie can do, what to do next) changes only for the 39 new ones: no other question is read
differently (one would have been, "How do I set up a Minecraft server?", before the verbs of a
cluster were kept to clusters). The prompts change for 40 questions (the HTML, the API reference
pages), the answers of 3 of them change: one French held-out question better (partly to correct),
two route questions refused by the model where it invented an API path before (both now the
program's), none worse. The citations' count falls by those two refusals.

### Changing a setting from the chat

Decided on 2026-12-18: the chat may change a setting, never the model (`server/assistant_settings.go`).

- **The program resolves it**: "set failover-limit to 3", "active le backup restic", "passe la
  rétention à 7 jours". The setting is resolved from the instance's own definitions, the flags
  (`AddFlags` on a flag set of its own: key, type, default, help line): a key as written, else the
  keys whose parts hold every word (a French word by its English parts). The value is read as the
  setting's type takes it (a switch, a whole number, a number, a text).
- **It checks it** before any card: never a secret or a credential; an immutable key (set in the
  configuration file, the command line or the environment, or owned by the cluster's orchestrator
  block) refused with the existing message; the user's right (the cluster-settings grant of the
  settings route; the local admin for an instance setting).
- **A card**: the setting, its scope (the cluster, or the instance), its current and new values, its
  help line (`wire.ActionSetting`, `wire.SettingChange`). Nothing changes until the user clicks
  Apply, which the GUI makes through the settings page's own API call (`settingsService.setSetting`,
  `globalClustersService.setGlobalSetting`; a switch set to its state, never toggled), as the user:
  logged and recorded like any change (F11), an orchestrator's key refused by the API with its 409
  and its pointer. After it, the result and Undo, which sets the previous value back the same way.
- **Ambiguity**: several settings matching, or a value that does not read, are asked with buttons
  (`wire.ActionReply`: the button sends the precise request), never guessed.
- **Scope**: settings only. An action with effects on databases (a switchover, a backup, a reseed)
  only opens its page.

### The actions of a question (the v5 model)

The v5 model answers in three parts, Action, State and Info, from three sections of its prompt
(ACTION, STATE, INFO). With each question about a cluster, the core sends the MCP tools that change
something that this user may run on it (`mcp.ClusterActionTools`, each checked against the REST rule
of the call it mirrors, as the MCP server checks it), each as a flow named by the tool
(`server/assistant_tools.go`). The plugin gives the model only these, and a tool the model names
becomes a button (`CheckActionV5`), which opens its window (`cluster-create-child`,
`cluster-create-staging`: the New child cluster window; `app-add`: the New server window) or else
the cluster's page; nothing runs from the chat. The program's own flows (create-cluster,
create-app, add-server, open-cluster) are attached by the program; a tool's flow only when the model
names it. The model runs with a context of 2,048 tokens (the KV cache of Qwen3-0.6B costs 448 MiB at
4,096); the plugin's `modelOverheadBytes` is 412 MiB, measured (725 MiB peak over 17 questions on the
AVX build, the model file 378 MiB); a prompt over the context is shortened (a shorter answer, fewer
documentation entries, fewer actions, the live state cut at a line), never refused.

### A new conversation

The popup's header has a "New conversation" button: the history shown, the forms and setting cards in
progress and the running question are dropped, on the GUI's side and on the server's
(`POST /api/assistant/actions/new-conversation`: `Runtime.Forget` cancels the user's running question,
removes their queued ones and forgets the answers kept for them; the user's form in progress is
dropped). The window keeps its place, its size and its cluster. A confirmation is asked only while a
form is half filled.

## API (T6)

Swagger annotations on every handler (tag `Assistant`), an ACL rule for each in
`cluster/cluster_acl_rules.go`. An answer takes seconds to minutes on a small CPU, longer than a
gateway keeps an idle request: asking is asynchronous, the GUI polls.

| Method and path | What | ACL |
|---|---|---|
| `POST /api/clusters/{clusterName}/assistant/actions/ask` | queue a question (`{"question": ...}`, 2 KB): 202 with the request (id, position), 429 when the queue is full, 409 when disabled, 404 when not installed | `cluster-analyze` (an analysis, no change, but heavy on CPU) |
| `GET /api/clusters/{clusterName}/assistant/requests/{requestId}` | the request's phase, position, tokens, detail of a start, and its answer once done | `cluster-analyze`, and the asking user only (404 for another) |
| `POST /api/clusters/{clusterName}/assistant/requests/{requestId}/actions/cancel` | cancel a queued or running request | `cluster-analyze`, the asking user only |
| `GET /api/assistant/status` | enabled, installed, available or why not, build, model and memory, data directory, writer, endpoint and model (whether a key is set, never the key), process, queue, the verification in progress | any signed-in user |
| `POST /api/assistant/actions/new-conversation` | a new conversation: the user's running question cancelled, their queued ones removed, the answers kept for them and their form in progress forgotten | any signed-in user, their own conversation only |
| `POST /api/assistant/actions/ask` | a question without a selected cluster: answered from the user's context (§ The user's context), a cluster it names resolved; 202 with the request, done at once for the program's "which cluster" | any signed-in user: the answer reads only what the user sees, under the user's rights |
| `GET /api/assistant/requests/{requestId}` | a request of the user and its answer | the asking user only |
| `POST /api/assistant/requests/{requestId}/actions/cancel` | cancel a request of the user | the asking user only |
| global settings `assistant-*` | the existing global settings endpoints | `global-settings` |

An MCP tool for the assistant is not planned: an MCP client is itself a model, and it has the MCP
tools.

## GUI (T6)

- **The Vigie popup** (`components/Vigie/VigiePopup.jsx`, mounted once in `App.jsx`): a button at
  the bottom right of every page, shown only when the instance has the plugin with the switch on,
  opens a chat popup that stays open while the user navigates, can be minimised or closed, and keeps
  the conversation of the session (`sessionStorage`, the last 12 questions; a question still running
  after a reload is followed again). Its header names the cluster selected (the cluster page open,
  or the cluster of the URL); a question is about it. With no cluster selected it asks to pick one:
  the API answers about a cluster (`cluster-analyze`). A question asked about another cluster keeps
  that cluster's name beside it.
- In the popup, as the panel showed it before (`components/Vigie/VigieParts.jsx`): a question box
  (Ctrl+Enter asks), the queue position and the phase while it runs (waiting, starting, choosing the
  context, reading the context, writing with the tokens so far), a Cancel button, then the answer:
  the states quoted verbatim, the text (always as text, never HTML), the **Action** section (a call
  as a button with a confirmation and its result; a setting the context cites with an **Open**
  button and where it is, § Actions), the Sources as state badges and links (new tab, no referrer),
  who wrote it, the time, and the fallback line when the local model answered for a failing
  provider.
- **Open** dispatches the setting to show (`state.common.settingFocus`): the cluster page opens the
  cluster (or the instance's view for a global setting) and the Setup section as the settings links
  open one (`openSettingsSection`); each tab bar selects the tab of the path it has (`TabItems`, at its
  level only: `focusScope`); the Maintenance page shows the panel, the proxies their type's tab; the
  popup then finds the row (`TableType2`'s `data-setting`, else its `data-setting-label`), scrolls to
  it and highlights it for a few seconds, or says the setting is not shown there on this instance.
- **Without a selected cluster** the header reads "your clusters" and the question goes to
  `POST /api/assistant/actions/ask`; the Action section shows "Create a cluster" when offered
  (a confirmation, then the instance's New cluster window, `state.common.newClusterRequest`) and the
  program's notes.
- **The windows of a request** (`flow` actions, each after a confirmation naming the window and the
  cluster): "Create an app in <cluster>" and "Add a server to <cluster>" open the cluster's dashboard
  and its New server window (the window of the New Monitor menu), its type set to app for an app
  (`NewServerModal`'s `initialType`, as if chosen in its list); "Open <cluster>" opens the cluster's
  dashboard. The popup sets `state.common.clusterRequest` (`{ id, cluster, dialog, type }`): the
  cluster page opens the cluster (`Pages/Home`), its dashboard opens the window once it shows that
  cluster and clears the request (`ClusterDetail`).
- **The header** is the GUI's dark-blue header in the theme's tokens (`--primary-color`, text and
  icons in `--white-color`, as the selected tabs; `components/Vigie/styles.module.scss`), readable in
  light and dark mode; the popup's body and notice use the theme's tokens too. The header drags the
  popup (kept inside the window, also when the window shrinks), its corner resizes it; both are
  remembered by the browser (localStorage `vigie-popup-geometry`, read and written in a try/catch);
  a double-click on the header docks it back at the bottom right at its own size.
- **The external notice** above the conversation whenever the writer is an external provider: the
  question and the redacted state of the cluster are sent to `<provider>` (`<endpoint>`), never a
  password or a key.
- **When Vigie cannot answer**, the popup shows why, in the words of the state the instance holds
  (GWARN034), and the question box is disabled.
- **The Vigie card** of the global settings, AI Assistant tab, before the MCP card: the switch, the
  status (installed, the build, the model and its memory, the memory available and the reserve, or
  why not), the writer, and for an external provider its endpoint, model and key (write-only: a set
  key shows as `********`).

## States

Instance-wide (one assistant per instance), never in a cluster's HA view (T3, T4):

| Code | Severity | When |
|---|---|---|
| WARN0206 (existing) | WARNING, on every cluster | the plugin's signature refused, or its manifest or ready frame of another wire (the refusal names both versions), as for every family |
| GWARN034 | WARNING | Vigie enabled, its plugin delivered, and it cannot answer: its build for this processor not delivered, its data not there (no index, no model, or several models; with the last clone's failure when there is one), the index of another format or the model refused by llama.cpp's load, not enough memory (the need and the memory available), a processor without AVX and no provider, the plugin not starting. Without a licence GWARN031 already names it: not twice |
| GWARN035 | WARNING | questions refused for a full queue in 3 distinct minutes of the last 10, until the queue drains |
| GINF008 | INFO | the external provider failed and the local model answers in its place, until a provider answer succeeds |

## Documentation (T8)

- User: docs.signal18.io, the plugins chapter, page "Vigie, the assistant": what it answers and
  from what, the gate and the Sources, the hardware, an external provider and what leaves the
  instance then, the settings, the states.
- Technical: this file.

## Tests (T13)

- **Every build, no model, milliseconds** (the plugin's `rag` tests, run by `build.sh` on an index
  of the checkout it builds in its work directory): the ten prototype questions and four French ones (§ Prototype results): the state
  chunks first for a code asked, the open states of the fixtures, `failover-limit` pinned, the
  retention and MCP pages for their questions, question 4 and its French version gated; the prompt
  byte for byte in the training format; the Sources; the French lists; the action check; the live
  state's lines written from the facts (`TestLiveText`, bounded); the settings to open
  (`TestOpenActions`: a setting entry, a setting a document names, none on a page the user may not
  open); the GUI's places (`guimap`, on the checkout's dashboard: every key a setting, the places of
  each kind, the coverage); the user's context written (`TestUserText`), the questions about the
  user (`TestAboutUser`, never gated, a cluster's name never unknown), the notes and flows attached
  to them only (`TestUserContextAsk`); the typo tolerance (`TestCorrect`, `TestGlossNear`,
  `TestCountWords`) and the live request "tu m'aider a creer une nouvelle appllication" read and
  never gated, a question out of the domain still gated (`TestAnalyzeFrenchTypoAction`).
- **Unit tests of the core**: the queue bound and the 429, the cancel of a waiting and of a running
  question, a stuck plugin killed after the cancel's grace, a real process killed above its memory
  cap (`VmRSS`), a plugin that answers and exits at once, a plugin flooding its stderr, late frames
  that fill the channel then an exit, a manifest of another wire refused naming both versions, the
  model by memory (a cgroup limit too low gives the state), the data found as git delivers it (no
  index, no model, several models), the cgroup v1 and v2 and host memory readings, the CPU quota,
  the processor baseline, the data submodule of a -pull repository (`TestPullDataSync`: cloned apart
  without its `.git`, nothing again while the link stays, a moved link cloned again and swapped, a
  link not at the data repository's tip refused with the data in place kept, no submodule: nothing),
  the redaction of the live context (a secret setting named in the question never reaches it), the
  user's context (`TestAssistantUserContext`: the clusters a user sees with the rights there, the
  credit of the session, a paid creation offered with a positive credit or a contract allowing debit, the creation offered free to the registered owner and paid only with
  credit, said so without; `TestAssistantResolveCluster`: a name, the start of one name, several
  matching asks which, "my cluster"; `TestAssistantClustersStateQuestion` and
  `TestAssistantClustersStateAnswer`: the questions about the clusters' state in English and French,
  the facts answer quoting each error; `TestClusterCreatePathFree`: the admin and the registered owner
  free, the registered owner in a Cloud18 session only (not a session of another OAuth provider), never
  through a token or a local account of that name; `TestAssistantResolveFalsePositives`:
  the question's words that start cluster names; `TestAssistantUserHandlers`: no session, no plugin,
  the cancel of an unknown request; `TestAssistantActionOf`: the requests to create (the live one,
  French, a typo) and the questions that only use the words; `TestAssistantIsCatalogue`;
  `TestAssistantCatalogue`: grouped by kind, read-only; `TestAssistantDialogAction`;
  `TestAssistantMayAddServer`: the right of the New server window's call; `TestDistance`,
  `TestTolerance` (utils/textdist); `TestAssistantVisibleClustersToken`: the cluster list's clusters
  for a session and for a narrowed API token; `TestCloud18Credit` and `TestCloud18Account`: the claims read,
  malformed ones absent; `TestAssistantSessionAccount`: the plan, credit and date of a sign-in through
  its session to Vigie; `TestAssistantSessionAccountRefreshed`: the realm's current token read
  through the session's login, the session's claims when the realm refuses it;
  `TestAssistantRouteText`, `TestAssistantIsCapability`, `TestAssistantIsNextStep`,
  `TestAssistantCreateClusterPhrasings`, `TestAssistantCatalogueTypos` (the four live failures of
  2026-12-21 and their variants, and the questions that only hold the words), `TestAssistantHelpAnswers`
  (a user with no cluster and no grant, a member, the admin), `TestAssistantPrecise`,
  `TestFallbackReplacesRefusal` (runtime);
  `TestCloud18CurrentAccountShared`: a question asked during a read waits for its account, another
  person's session never gets it, a read past the wait answers false; `TestAnswered`: the program's
  answer), the actions kept (`TestActionsKeptOffered`, `TestKeepOffered`: the offered call kept as the core wrote
  it, a forged call and a location on a page the user may not open dropped, the bound), the
  status of an instance without the plugin, the ACL rules.
- **Unit tests of the plugin**: the providers against mock servers (Anthropic's thinking blocks and
  refusal, an error body echoing the key redacted, the OpenAI-compatible payload cap), the fallback to
  the local model, the wire refusal, an index of another format refused, a model outside the data
  directory refused, the manifest of each build, the index parity with v2.
- **On a real instance** (dev, AVX-only Xeon, 2026-12-17 and 18): the build in the container; the
  data placed for the plugin and loaded (GWARN034 opened while it was missing, then resolved); the
  model by memory (Q4_K_M under a 2 GB container limit, GWARN034 "not enough memory" under 1.4 GB);
  the data repository's clone (first clone and an update, § Vigie's data); 14 questions through the API on a cluster in error;
  an external provider through a mock endpoint (answer, 503 and the local fallback with GINF008, the
  key in no log); the kernel's OOM killer taking the plugin first under a lowered limit (a limit
  below the monitor's own needs then takes the monitor too, with or without Vigie: the test's limit,
  300 MB, did); the GUI: the popup, and **Open** for `failover-limit` and the retention of the
  backups (§ Actions), asked in English and in French.
- **What the 0.5B model answered there** (the final plugin; the retrieval found the pages in every
  case): useful answers for the states asked (WARN0084, ERR00119, WARN0179), `failover-limit`, the
  MCP server setting and the backup retention; "I don't know" for the replica in error 1236 (no such
  state open), the partner identity provider, "why is my cluster not healthy" and the French
  retention question; the French MCP question answered poorly; the out-of-domain questions refused by
  the program in both languages. 9 to 25 s per answer on that processor (Q8_0 then; Q4_K_M, the one
  shipped now, answered the same questions it was asked, 14 to 25 s).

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

1. **Vigie's data repository and its link, prepared, waiting for the go** (not created: the
   repository and the back office are not touched by this change).
   - **GitLab is full**: on 2026-12-18 08:23 UTC its dataset had 0 bytes left of its 50 GB quota
     (700 MB the day before); the data repository needs 373 MB, about twice during an update until
     GitLab's housekeeping prunes the old version.
   - The repository: the model, the index (format 1) and a README, one commit; its update is an
     orphan commit force-pushed, then the project's housekeeping (prune) so the old version leaves
     the disk.
   - The back office, for each -pull repository whose instance's plan includes the enterprise
     plugins, records the link without cloning the data (a gitlink and `.gitmodules`):
     `git config -f .gitmodules submodule.plugins/data/assistant.path plugins/data/assistant`,
     `git config -f .gitmodules submodule.plugins/data/assistant.url <data repository URL>`,
     `git update-index --add --cacheinfo 160000,<data commit>,plugins/data/assistant`,
     `git add .gitmodules`, commit, push; when the data repository is replaced, the same
     `update-index` with the new commit (`git ls-remote <URL> refs/heads/main`). A link is kept when
     a plan changes (paid once, for life).
2. **The data repository's history on the instance.** None: the clone keeps the files only, and an
   update is a new clone; the old copy is removed once the new one is in place.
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
8. **The plan and credit claims, to be added to the Cloud18 realm (CRM and Keycloak work, not in
   this repository, another session's).** Today the realm's token carries the person's email, name
   and authentication level only; no plan or credit (confirmed on 2026-12-18). The claim names are
   decided: `cloud18_plan`, `cloud18_credit` (credits, 1 credit = 1 EUR, two decimals),
   `cloud18_credit_at` (RFC 3339), `cloud18_debit_allowed` (`"true"`/`"false"`) and the optional
   `cloud18_debit_limit` (EUR, two decimals), all strings (§ The plan, the credit and the debit). What the realm needs for replication-manager to read them:
   - **User attributes** of the same names on the person's account in the realm, written by the CRM
     through the realm's admin API at each change (sign-up, purchase, settlement), with an account
     of the realm limited to managing users; the realm's user profile declares them editable and
     viewable by admins only, so that a person never sets their own credit.
   - **Protocol mappers**: one "User Attribute" mapper (`oidc-usermodel-attribute-mapper`) per
     claim, user attribute and token claim name equal, JSON type String, added to the ID token, the
     access token and userinfo, in a client scope given as a default scope to the clients whose
     tokens carry the audience `replication-manager-api` (the login client among them). A mapper
     applies to every token of the scope, refreshed ones included: replication-manager reads the
     refreshed token as the truth.
   - **replication-manager** reads them already (§ The plan and the credit), at every sign-in, realm
     token and resume.
