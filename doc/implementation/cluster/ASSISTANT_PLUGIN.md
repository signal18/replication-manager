# The assistant plugin: answers about a cluster, written from its own state and docs (design)

**Decided with Stéphane on 2026-12-17. Design only, nothing coded yet.** An assistant in the
replication-manager GUI that answers an operator's question ("what does WARN0084 mean on my
cluster?", "why is my replica in error 1236?", "how do I configure the backup retention?") from
two things only: the documentation of the running release and the cluster's own tracked state.
A prototype measured the approach; its results are below (§ Prototype results).

**Product name: Vigie** (French for the lookout in the crow's nest; decided by Stéphane on 2026-12-17). The GUI, the docs and the API descriptions call the assistant "Vigie"; the code keeps the technical names (`assistant` plugin family, `assistantplugin-rag`, the `assistant-*` settings).

The decisions, not reopened here:

1. **Pure Go.** `CGO_ENABLED=0`, no cgo, no purego, no llama.cpp. The plugin builds with the same
   static flags as every other plugin.
2. **A commercial plugin in its own process.** Tier `enterprise`, built from the private signer
   repository, signed and delivered by the back office like the other enterprise plugins. It never
   runs in the monitor loop or in the replication-manager process (F2).
3. **The program chooses the context; the model only writes.** Retrieval is deterministic
   (SQLite FTS5/BM25 over an index built at release time, plus the live state of the cluster).
   The model never chooses a tool, never queries anything, never executes anything. The
   "I don't know" gate and the `Sources:` line are produced by the program, not by the model.
4. **A local model by default; an AI API key can substitute for it.** The local model is
   Qwen2.5-1.5B-Instruct (GGUF, Apache-2.0), run by the GopherLLM engine, delivered as a plugin
   asset with a checksum, never embedded in a binary. An external provider (Anthropic, Mistral,
   any OpenAI-compatible endpoint) replaces it when the administrator sets a key.
5. **Bounded** (F3, F4, T18): one request at a time, a bounded queue, a timeout per answer, a
   memory cap, a thread cap.
6. **Actions are never executed by the model.** An answer may carry a proposed action; it is a
   button, and replication-manager runs it only after the user's click, through the existing
   API endpoint, under that user's own ACL.

## Why this shape

- **Small models cannot be trusted to pick context or tools.** The prototype's 0.5B model could
  not even write a correct answer from a correct context; a model that chooses its own
  retrieval would compound that. Deterministic retrieval makes every answer reproducible from its
  inputs (F11 in spirit: the context of an answer can be shown to the user).
- **The state machines are the truth (F7).** The live context is the cluster's tracked states,
  topology and server status, the same data the MCP tools return. Logs are never sent to the
  model: they are debug output, they can carry secrets, and they are unbounded.
- **Pure Go keeps one build chain.** Every plugin is a static `CGO_ENABLED=0` binary today
  (`doc/implementation/BUILD_PLUGIN_PUBLISHING.md`); cgo would bring a C toolchain per
  architecture into the signer build and the package build. `modernc.org/sqlite` (already a
  dependency of replication-manager, `go.mod`) has FTS5 and `bm25()` without cgo.
- **Its own process (F2).** A 1.5B model needs about 1.1 to 1.4 GB resident and every core it is
  given for minutes. In the replication-manager process, an out-of-memory kill or a stalled
  inference would take the monitor with it. As a separate process, the kernel kills the
  assistant first (see § Bounds) and the monitor keeps running.

## Components

```
GUI panel ──HTTP──> replication-manager (core)                         assistant plugin process
                    ├─ API handlers (Swagger, ACL)                     (assistantplugin-rag)
                    ├─ queue (bounded) + one worker                    ├─ index: SQLite FTS5 (file, ~10 MB)
                    ├─ live context builder ─┐                         ├─ retrieval + "I don't know" gate
                    │   (MCP tool functions, │ redacted, bounded       ├─ prompt assembly
                    │    user's ACL)         └──── request (stdin) ──> ├─ Writer: local engine | provider
                    └─ supervisor (start, stop, RSS, timeout) <─ answer (stdout) ─ └─ Sources line, action check
```

### The core side (public repository)

Small, and nothing in it depends on a model:

- **API handlers** (`server/api_assistant.go`, to create): ask, poll, cancel, status (§ API).
- **The queue and the worker.** One worker goroutine sends one request at a time to the plugin.
  The queue is a bounded slice (T18); a full queue refuses the request (HTTP 429), counts the
  refusal, and a sustained count opens a state (§ States). The worker never holds a cluster
  lock while it waits for the plugin.
- **The live context builder.** For the cluster asked about, it calls in process the same
  functions the MCP tools call through `RepmanProvider` (`mcp/`, `server/server_get.go`): the
  cluster's open states (code, level, domain, server, message), the topology, each server's
  role, status and replication links (the `SHOW ALL SLAVES STATUS` fields: IO/SQL thread, lag,
  last error number and text), and the settings the question's terms name. It runs under the
  asking user's principal, with the per-tool ACL of `mcp/acl.go` (`AuthorizeMCP`): a user, or a
  token narrowed to one cluster, sees in an answer exactly what the MCP server would show them.
  It never reads a log file (F7).
- **Redaction (F10).** Before anything leaves the core: every key of `config.SecretKeys`, every
  key `looksLikeSecretKey` matches (`config/config.go`), every credential field of a server,
  proxy or app is removed (not masked: a masked value still tells its length). The redacted
  context is what the plugin receives, whatever the provider.
- **The supervisor.** Starts the plugin on the first request, verifies its signature first
  (`logplugin.VerifyPluginSignature` → `pluginsig.VerifyFile`, refusal = WARN0206 as for every
  family) and its licence (`config.CommercialPluginsLicensed`), enforces the timeout and the
  memory cap, and stops it after an idle period (its memory comes back to the host).
- **The family in `cluster/pluginsig`.** A new family `assistant`: binary prefix
  `assistantplugin-` (the `archiveplugin-` form), `AssistantWireVersion`, an entry in
  `MinBuildVersion`, `FamilyOf` extended. Nothing else of the signature scheme changes
  (`doc/implementation/cluster/PLUGIN_EMBEDDED_SIGNATURE.md`).

### The plugin (private signer repository)

`source/assistantplugin-rag/` in the signer repository, built by `make plugins-enterprise`,
signed in place with the embedded signature, published under `enterprise/` and copied by the
back office to the instances whose plan includes the enterprise plugins, like every enterprise
plugin. It holds:

- **The index reader** (SQLite through `modernc.org/sqlite`, read-only).
- **Retrieval and the gate** (§ Retrieval).
- **The `Writer` interface** and its implementations (§ The writer).
- **The answer post-processing**: the `Sources:` line, the check of state codes, the check of a
  proposed action.

### The wire

Line-delimited JSON frames on the plugin's stdin and stdout, the form of the replication plugins
(`cluster/replplugin/wire`). Frames, versioned by `AssistantWireVersion`:

| Frame | Direction | Content |
|---|---|---|
| `init` | core → plugin | wire version, index path and checksum, writer (`local` or a provider), model path, endpoint, model name, API key (stdin only, never argv or environment: `ps` and `/proc/<pid>/environ` show those), thread cap, token caps |
| `ready` | plugin → core | model loaded, index opened, resident size, engine and model identity |
| `ask` | core → plugin | request id, question, redacted live context, open state codes, the actions the user may run on this cluster (§ Proposed actions) |
| `progress` | plugin → core | request id, phase (retrieval, prefill, decode), tokens so far |
| `answer` | plugin → core | request id, text, `sources`, `gated`, writer used, fallback reason if any, proposed action if any, stats (prompt tokens, generated tokens, prefill and decode time, retrieval time) |
| `cancel` | core → plugin | request id |

## Retrieval

### The index, built at release time

Built by the release build (a target next to `plugins-enterprise`, from the same checkout and
the docs at the release's commit), shipped as one SQLite file (~10 MB) next to the plugin, its
sha256 compiled into the plugin binary, so the embedded signature covers it. One index per
release: the docs answered are the docs of the running build.

| Source | Chunks |
|---|---|
| `config/error.go` (`ClusterError`) | one chunk per state code: code, severity, message, and the comments found at its call sites in the Go tree (what raises it and why) |
| docs.signal18.io pages (`pages/`, Grav front matter title) | one chunk per heading section, split by paragraphs at 1,400 characters, with its public URL |
| `doc/implementation/` | the same, with its GitHub URL on `develop` |

Schema: `chunks(id, kind, url, title, body)`, `states(code, severity, message)`, and
`chunks_fts USING fts5(title, body, content='chunks', tokenize='porter unicode61')`, ranked with
`bm25(chunks_fts, 4.0, 1.0)` (a title match weighs four times a body match). Only the public
repository and the public docs are indexed (T15): no back-office or signer-repository text.

### Choosing the context (deterministic)

For a question, in order, up to `k` chunks (4 in the prototype):

1. the state chunk of every state code written in the question;
2. the state chunk of the cluster's open states, up to 3 chunks in all with step 1;
3. BM25 over the question's terms plus those codes, best first, skipping chunks already taken.

Each chunk is cut to a fixed size in the prompt (900 characters in the prototype); the live
context follows, then the question.

### The "I don't know" gate

A term of the question that no chunk of the index contains, with no state code in the question,
means the documentation does not cover it: the program answers
`I don't know: the documentation does not cover <terms>.` and the model's text is discarded (in
the prototype it still ran; the plugin skips generation when the gate holds). In the prototype,
the question on a feature the docs never name (a web application firewall) was gated.

### Sources

The `Sources:` line is the list of the state codes and document URLs of the chunks actually put
in the prompt, deduplicated, in prompt order. The GUI links a state code to its entry and a URL
to the page. The model is asked to cite, but its citations are never trusted: the line comes from
the program.

## The writer

```go
// Writer turns a chosen context into text. Implemented by the local engine and by each
// external provider (T7: one interface, several backends).
type Writer interface {
	Load(ctx context.Context, cfg WriterConfig) error // local: map the model file; provider: check the endpoint and key
	Generate(ctx context.Context, system, user string, opts GenerateOptions) (Generated, error)
	Close() error
}
```

`GenerateOptions`: maximum tokens (200 in the prototype), temperature 0, repeat penalty 1.1,
threads (local). `Generated`: text and stats.

### The local engine

GopherLLM (MIT, pure Go, reads GGUF), pinned at the commit measured (`2d88991`) and vendored in
the plugin's module: it is young and has one maintainer, so an upstream change never reaches a
build unreviewed. It is behind `Writer` only; replacing it (goinfer, dlgo, a later engine)
touches one file.

**Updated 2026-12-17 (Stéphane), superseding the two paragraphs above where they differ:**

- **Engine:** replication-manager stays pure Go (`CGO_ENABLED=0`), but the assistant plugin is a
  separate executable (never a Go `plugin.Open` shared object), so it may be built **with cgo
  and embed llama.cpp** (MIT): a crash in C code only stops the plugin (F2). It is linked into the
  plugin executable (static, one self-contained binary): the plugin never depends on, downloads or
  launches an external binary (no `llama-server`, no sidecar process). Speculative decoding (the
  0.5B as draft for a larger model) is considered only through the library API, in process. GopherLLM stays the
  pure-Go fallback behind the same `Writer` interface. The choice between them is made on
  measured speed and memory (pure Go: 10 to 28 s per answer on an Apple M5, against about 2 s
  with an optimised engine).
- **Default model: Qwen2.5-0.5B-Instruct fine-tuned** on our corpus (LoRA, merged), the
  smallest memory footprint (~0.8 GB resident in Q8_0 with the pure-Go engine). Fine-tuning
  turned it from unusable into the default: on 187 held-out questions, 29 correct for the base
  model against 162 after fine-tuning, no hallucination, 41 of 41 correct refusals.
- **Variants, chosen by the core from the memory it has:** the plugin asset ships the model in
  several quantizations (Q8_0, Q4_K_M; Q4_K_M is the expected default if its quality stays
  within 2 to 3 points of Q8_0), each declared with its measured resident memory. At start,
  the core (not the plugin) reads the memory available to replication-manager (its cgroup
  limit, else the host's available memory) minus a reserve kept for monitoring, and starts
  the assistant with the best variant that fits. If none fits: the assistant does not start,
  a state says why (with the memory needed and available), and an external provider is used
  only if one is configured. Monitoring always keeps its reserve (F2): the assistant is never
  allowed to push replication-manager into memory pressure.

**Engine and variants decided 2026-12-17 (Stéphane), from the measurements on an Apple M5 CPU
(fine-tuned Qwen2.5-0.5B v2, 30 questions, about 1,000 prompt tokens):**

| Engine and variant | Seconds per answer | Resident memory |
|---|---|---|
| GopherLLM (pure Go), Q8_0 | 6.7 | 0.91 GB |
| llama.cpp, Q8_0, flash attention, repacked weights | 2.2 | 1.15 GB |
| llama.cpp, Q8_0, flash attention, no repack | 3.2 | 0.66 GB |
| llama.cpp, Q4_K_M, flash attention, no repack | 4.6 | 0.53 GB |

- The local writer is **llama.cpp linked in the plugin, flash attention on**. GopherLLM stays the
  fallback behind the same interface.
- The default model is the **fine-tuned Qwen2.5-0.5B (v2)**.
- The core starts the fastest variant that fits the memory it has. In that order: Q8_0 repacked,
  Q8_0 not repacked, Q4_K_M not repacked. "Repacked" means llama.cpp keeps a second,
  CPU-optimised copy of the weights.
- **Speculative decoding is dropped.** A 1.5B target with the 0.5B as draft took 9 to 11 s per
  answer, against 6.2 s for the 1.5B alone, with 3.2 GB of memory. The time is spent reading the
  context (prefill), which speculation does not shorten.
- The KV cache in q8_0 saves about 20 MB: it is not worth a variant.
- Threads: 8 shorten the prefill, but decode slightly slower than 4. The thread cap stays the
  core's choice (§ Bounds).

The model file is a **plugin asset**:

- its name, size and sha256 are compiled into the plugin binary (signed with it);
- it is never in the replication-manager binary or the plugin binary;
- it is written to `<datadir>/plugins/assets/`, verified against the pinned sha256 before the
  first load and after every delivery; a file that does not match is never loaded (state, §
  States);
- a new model is written beside the old one and replaces it only once verified (the
  atomic-rename rule of `PLUGIN_UPGRADE.md`); one model file is kept, never a history (F3);
- before writing it, free space in the data directory is checked for the file plus a margin;
  not enough space = no download and a state, never a full disk (F3).

How the bytes reach the instance is open (§ Open points): the plugin git delivery is not meant
for a 1.1 GB file. An air-gapped seat gets the file in its licence package, or the administrator
puts it at the local-model path; the checksum check is the same.

### External providers

When `assistant-llm-provider` is not `local`, the plugin sends the same system prompt and the same
user prompt (chosen context, redacted live context, question) to the provider:

| Provider | API | Endpoint |
|---|---|---|
| `anthropic` | Messages API | the provider's public endpoint unless `assistant-llm-endpoint` is set |
| `mistral` | chat completions | the provider's public endpoint unless `assistant-llm-endpoint` is set |
| `openai-compatible` | `/v1/chat/completions` | `assistant-llm-endpoint`, required |

`assistant-llm-model` names the provider's model; there is no default model for an external
provider (the administrator chooses it). Rules for every external call:

- **Timeout** per call (connect and total), shorter than the answer timeout so a fallback still
  fits in it.
- **Bounded payload**: the prompt is cut to a maximum size before sending (the same `k` chunks
  and chunk size as local, the live context capped), the answer to a maximum token count. A
  bigger window does not mean a bigger payload: more data leaving the instance needs a decision.
- **Fallback to local** when the provider fails (timeout, connection error, HTTP 401/403/429/5xx,
  malformed answer): the same request is written by the local model when it is installed, and the
  answer says so (`answered by the local model: <provider> failed: <reason>`); without a local
  model, the answer is the error. A provider failure is never retried in a loop.
- **The key** is never logged (F10), never put in an error message (provider error bodies are
  logged without request headers), never returned by the API.
- **A visible notice.** While the provider is external, the GUI panel shows, above the question
  box: the question and the redacted state of this cluster are sent to `<provider>`
  (`<endpoint>`). The global setting card says the same when the administrator chooses it.

## Settings

Server scope (`scope:"server"`, instance-wide, changed by the administrator in the global
settings, API and GUI, applied live; immutable when set under `/etc`, T16).

**Approved by Stéphane (2026-12-17):**

| Key | Values | Notes |
|---|---|---|
| `assistant-llm-provider` | `local` (default), `anthropic`, `mistral`, `openai-compatible` | |
| `assistant-llm-endpoint` | URL | required for `openai-compatible`, optional otherwise |
| `assistant-llm-model` | model name | the provider's model; for `local`, empty = the plugin's pinned model |
| `assistant-llm-api-key` | secret | `secret:"true"`, `json:"-"`; encrypted with the instance key before it reaches a config file or the config git repository (`EncryptSecretValue`, F9); held in the credential stores like any other secret (`doc/implementation/config/CREDENTIAL_STORES.md`); masked in the GUI and API; never logged (F10) |

**To confirm with Stéphane** (needed by the decisions, not approved yet; named after their
siblings, T19):

| Proposed key | Default | Why |
|---|---|---|
| `assistant-enabled` | `false` | the off-switch (T14); sibling `api-swagger-enabled`, `mcp-auth-enabled` |
| `assistant-llm-model-path` | empty = `<datadir>/plugins/assets/<pinned file>` | where the local model is read; sibling `monitoring-key-path`, `*-binary-path` |

The bounds below can be constants in the first version, so no further key is needed; if any is
wanted as a setting, it is asked first: queue size (proposed 8), answer timeout (proposed 600 s
local, 120 s external), resident memory cap (proposed 2 GB), thread cap (proposed half the cores,
at least 1), idle stop (proposed 10 minutes), external payload cap (proposed 32 KB).

## Bounds (F2, F3, F4, T18)

- **One request at a time.** One worker, one plugin process. A second user waits in the queue
  and sees their position.
- **Bounded queue.** A full queue refuses (HTTP 429, "the assistant is busy"). The refusal is
  counted; a count that keeps rising over several minutes opens a WARNING state, closed when the
  queue drains. Nothing is buffered without a cap.
- **Timeout per answer.** On expiry the core sends `cancel`, then kills the process if it does not
  answer within a few seconds; the request ends with an error answer. The next request starts a
  fresh process.
- **Memory cap.** The supervisor reads the process's resident size (`/proc/<pid>/status`,
  `VmRSS`) during a request and kills it above the cap. The plugin also runs with `GOMEMLIMIT`
  under the cap, and with `oom_score_adj` 1000, so under memory pressure the kernel kills the
  assistant before replication-manager. The local writer refuses to load when the host's
  available memory is below the model's need, and says so.
- **Thread cap.** The engine's threads and `GOMAXPROCS` are set to the cap; the process runs at
  the lowest CPU priority (`nice` 19), so the monitor ticks keep their CPU.
- **Bounded outputs.** Maximum generated tokens; the answers are not stored by the core beyond the
  last ones polled (a small ring per user, dropped on read or after a delay); nothing is written
  to the config repository (T17, T25).

## Proposed actions

The model may end its answer with one proposed action, and only an action the program offered:
with each `ask` the core sends the list of existing API actions relevant to the open states of the
cluster (for instance a rejoin or a reseed of the server in error) that this user's grants allow.
The plugin keeps a proposal only if it names one of them exactly, with the same target; anything
else is dropped from the answer. The GUI renders it as a button; a click calls the existing
endpoint, with the user's session, through the normal ACL check, exactly as the same button
elsewhere in the GUI. The assistant has no execution path of its own, and no endpoint the
assistant adds executes an action.

## API (T6)

Swagger annotations on every handler and `docs/swagger.{json,yaml}` regenerated; an ACL rule for
each in `cluster/cluster_acl_rules.go`. An answer takes minutes on a small CPU, longer than the
30 s a gateway keeps an idle request, so asking is asynchronous.

| Method and path | What | ACL (to confirm) |
|---|---|---|
| `POST /api/clusters/{clusterName}/assistant/actions/ask` | queue a question; returns a request id and the queue position (202), or 429 | `cluster-analyze` (an analysis, no change, but heavy on CPU) |
| `GET /api/clusters/{clusterName}/assistant/requests/{id}` | the request's phase, progress, and its answer once done | the asking user only |
| `POST /api/clusters/{clusterName}/assistant/requests/{id}/actions/cancel` | cancel a queued or running request | the asking user only |
| `GET /api/assistant/status` | enabled, licensed, writer, model, provider and endpoint (no key), queue length, last error | any authenticated user |
| global settings `assistant-*` | through the existing global settings endpoints | `global-settings` (`globalSettingsACLRules`) |

An MCP tool for the assistant is not planned: an MCP client is itself a model, and it has the MCP
tools.

## GUI (T6)

- **The assistant panel** on the cluster page: a question box, the queue position and the phase
  while it runs (retrieval, reading the context, writing), the answer, the `Sources:` line as
  links, a proposed action as a button, and, for a gated question, the "I don't know" text. A
  panel, not a column of the servers table.
- **The external notice** above the question box whenever the writer is an external provider,
  and a line under an answer written by the local model after a provider failure.
- **Not licensed / not installed**: the panel says what is missing (subscription, model asset,
  free memory) instead of a question box.
- **Global settings card "Assistant"**, next to "AI Assistant (MCP)": the off-switch, the provider,
  endpoint, model, the key (write-only, masked), the local model path and its verification status.

## States

Process wide (one assistant per instance), raised through the same channel as the plugin refusals
(`cluster/plugin_refusals.go`), never in the HA view (T4). Codes numbered at implementation in
`config/error.go`:

- WARN0206 (existing): the plugin's signature or wire refused.
- WARNING: the assistant is enabled but cannot answer (no licence, model asset missing or checksum
  mismatch, not enough memory or disk for the model).
- WARNING: requests refused because the queue is full, sustained.
- INFO: the external provider failed and answers fall back to the local model; closed by the
  next successful provider answer.

The plugin's own messages go to a plugin log module (`ConstLogModPlugin` or a dedicated module);
questions, contexts and answers are not logged at INFO (they can describe a client's topology),
only at debug level, redacted like the context.

## Documentation (T8)

- User: a docs.signal18.io page under the plugins chapter: what the assistant answers and from
  what, the "I don't know" gate and the Sources line, the hardware needed for the local model,
  choosing an external provider and what leaves the instance then, the settings.
- Technical: this file, updated with the implementation.

## Tests (T13) and the evaluation set

- **The 10 prototype questions as a regression set**, with their three fixtures (a Galera cluster
  with WARN0084/WARN0179, a replica in error 1236, a server with ERR00119), kept with the plugin
  source:
  1. What does WARN0084 mean on my cluster?
  2. Why does my Galera node db1 keep `wsrep_cluster_address=gcomm://` and is it a problem?
  3. Why is my replica in error 1236?
  4. How do I switch the WAF to blocking mode? (must be gated)
  5. How do I add a partner identity provider?
  6. What is ERR00119 and how do I fix it?
  7. How do I configure the number of backups kept (retention)?
  8. What is WARN0179?
  9. How does replication-manager decide whether a failover is allowed, and what does
     `failover-limit` do?
  10. How do I enable the MCP server of replication-manager?
- **Deterministic checks, every build, no model** (milliseconds): for each question the expected
  state and document chunks are retrieved, question 4 is gated, the Sources line is the expected
  one, no secret key of a fixture reaches the prompt.
- **Model checks, per release and per model or engine change**: each answer graded correct,
  partly correct or wrong against written expectations; the release keeps at least the
  prototype's level (no wrong answer).
- **Regtest on real clusters**: a Docker MariaDB replication cluster where a replica is put in
  error 1236 (binlogs purged past its position), the question asked through the API; checked: the
  live state codes reach the context, the answer's Sources, the queue and the timeout bounds, the
  off-switch, an external provider failing (unreachable endpoint) falling back to local.

## Prototype results (2026-12-17)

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

1. **A second test on an AVX2 host.** The figures above are a 2012 AVX-only CPU, shared. Measure
   the 1.5B model on a current AVX2/FMA server (and arm64) before deciding the local default's
   hardware requirement and the answer timeout. Target to confirm with Stéphane: an answer within
   about a minute on 4 cores.
2. **Smaller chunks.** Prefill is half to three quarters of an answer's time and grows with the prompt; chunks
   of 1,400 characters cut at 900 carry text the answer does not need (question 3). Try smaller
   chunks (a heading section split at 500 to 600 characters) and `k` by score rather than fixed.
3. **Verbatim state explanations.** For a state code asked or open, the program should put the
   state's message and its documented cause in the answer verbatim, and the model write only the
   part about this cluster: the WARN0179 paraphrase shows the model cannot be trusted to restate a
   state.
4. **Prompt caching.** The system prompt and the instructions are the same for every request:
   keep their computed prefix (the engine's KV cache) across requests in the local writer, and use
   the provider's prompt caching for external ones. Measure what it saves; with prompts of about
   1,000 tokens the fixed prefix is a small part, so smaller chunks (point 2) matter more.
5. **Memory growth across calls.** The resident size grew at each question in one process: 1,197
   to 1,414 MB over 10 questions (1.5B), 735 to 929 MB (0.5B). Find whether it is the engine's
   caches, the Go heap or mapped pages, before relying on a long-lived process; until then, the
   memory cap and the idle stop bound it, and a restart after a number of requests is the fallback.
6. **Moving the model bytes.** The git delivery of the plugins is not meant for a 1.1 GB file:
   choose between a download from the Signal18 delivery (verified against the signed checksum)
   and large-file storage in the delivery repository; the licence package covers air-gapped seats.
7. **The ACL grant of `ask`.** `cluster-analyze` is proposed as the closest existing grant;
   confirm, or decide that any user who sees the cluster may ask.
8. **The two settings marked "to confirm"** (off-switch and local model path), and whether any
   bound becomes a setting.
