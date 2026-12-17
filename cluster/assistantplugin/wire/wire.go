// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package wire is the contract between replication-manager and its assistant plugin, the engine
// of Vigie (doc/implementation/cluster/ASSISTANT_PLUGIN.md): one long-running process per
// instance (assistantplugin-rag), started by replication-manager on the first question and
// stopped after an idle period. replication-manager writes line-delimited JSON frames on the
// plugin's stdin (init once, then ask and cancel) and reads the plugin's frames on its stdout
// (ready once, then progress and answer); the plugin's own log lines go to its stderr. The API
// key of an external provider is in the init frame only: never on the command line nor in the
// environment, which ps and /proc/<pid>/environ show. A plugin answers ManifestFlag with its
// Manifest: the data files it reads (the retrieval index and the model variants, each with the
// sha256 compiled into the signed binary) and the memory each variant needs.
//
// Standard library and pluginsig only: the plugin is a module of the private signer repository
// that imports it.
package wire

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/signal18/replication-manager/cluster/pluginsig"
)

// WireVersion is the version of this contract (pluginsig.AssistantWireVersion): the init frame and
// the manifest carry it, and each side refuses the other's when it differs. Any change to a frame
// or to the manifest bumps it.
const WireVersion = pluginsig.AssistantWireVersion

// BinaryPrefix names an assistant plugin binary (pluginsig.AssistantBinaryPrefix).
const BinaryPrefix = pluginsig.AssistantBinaryPrefix

// ManifestFlag makes a plugin print its Manifest and exit.
const ManifestFlag = "--manifest"

// MaxFrameBytes bounds one frame on either side (F4): an ask carries the question and the redacted
// state of one cluster, an answer a few hundred tokens; a longer line is refused, never buffered.
const MaxFrameBytes = 1 << 20

// DataDirName is the directory of the plugin's data files under <ShareDir>/plugins/data: the
// retrieval index and the model files, delivered with the plugin (kind "data" of the plugin
// package, or plugins/data/assistant/ of the -pull repository).
const DataDirName = "assistant"

// The frame types.
const (
	FrameInit     = "init"     // core → plugin, once, first
	FrameReady    = "ready"    // plugin → core, once, after init
	FrameAsk      = "ask"      // core → plugin
	FrameCancel   = "cancel"   // core → plugin
	FrameProgress = "progress" // plugin → core, while an ask runs
	FrameAnswer   = "answer"   // plugin → core, the end of an ask
)

// The writers: the local model, or an external provider an API key opens.
const (
	WriterLocal              = "local"
	ProviderAnthropic        = "anthropic"
	ProviderMistral          = "mistral"
	ProviderOpenAICompatible = "openai-compatible"
)

// Writers are the values of assistant-llm-provider, local first.
var Writers = []string{WriterLocal, ProviderAnthropic, ProviderMistral, ProviderOpenAICompatible}

// IsWriter says whether name is one of Writers.
func IsWriter(name string) bool {
	for _, w := range Writers {
		if w == name {
			return true
		}
	}
	return false
}

// The phases of a request: the first two are the core's, the others the plugin's progress.
const (
	PhaseQueued    = "queued"    // waiting for the worker (its position in the queue)
	PhaseStarting  = "starting"  // the plugin process is started, its model loaded
	PhaseRetrieval = "retrieval" // the context is chosen in the index
	PhasePrefill   = "prefill"   // the model reads the prompt
	PhaseDecode    = "decode"    // the model writes
	PhaseDone      = "done"
)

// Frame is one line on the plugin's stdin or stdout: its type and the payload of that type.
type Frame struct {
	Type     string    `json:"type"`
	Init     *Init     `json:"init,omitempty"`
	Ready    *Ready    `json:"ready,omitempty"`
	Ask      *Ask      `json:"ask,omitempty"`
	Cancel   *Cancel   `json:"cancel,omitempty"`
	Progress *Progress `json:"progress,omitempty"`
	Answer   *Answer   `json:"answer,omitempty"`
}

// Init configures the plugin: the first frame, once.
type Init struct {
	Wire int `json:"wire"`
	// DataDir holds the data files of the manifest (<ShareDir>/plugins/data/assistant)
	DataDir string `json:"dataDir"`
	// Writer: WriterLocal or an external provider. Variant: the local variant the core chose by
	// the memory it has (a Variant.Name of the manifest), "" when no local model is loaded (no
	// variant fits, or none is delivered): an external provider then writes alone, without the
	// local fallback.
	Writer  string `json:"writer"`
	Variant string `json:"variant,omitempty"`
	// Endpoint, Model and APIKey are the external provider's (assistant-llm-endpoint,
	// assistant-llm-model, assistant-llm-api-key). The key travels in this frame only.
	Endpoint string `json:"endpoint,omitempty"`
	Model    string `json:"model,omitempty"`
	APIKey   string `json:"apiKey,omitempty"`
	// Threads caps the local engine's threads (the core's thread cap).
	Threads int `json:"threads"`
	// MaxTokens caps the tokens of an answer.
	MaxTokens int `json:"maxTokens"`
	// ProviderTimeoutSeconds bounds one call to an external provider (connect and total), shorter
	// than the core's answer timeout so the local fallback still fits in it.
	ProviderTimeoutSeconds int `json:"providerTimeoutSeconds"`
	// PayloadMaxBytes caps what one call sends to an external provider.
	PayloadMaxBytes int `json:"payloadMaxBytes"`
}

// Ready answers Init: what the plugin loaded, or why it cannot answer.
type Ready struct {
	Wire int `json:"wire"`
	// Engine and Variant of the local model loaded ("" when none), Writer the one configured.
	Engine  string `json:"engine,omitempty"`
	Variant string `json:"variant,omitempty"`
	Writer  string `json:"writer"`
	// IndexChunks: the chunks of the retrieval index opened.
	IndexChunks int `json:"indexChunks"`
	// RSSBytes: the resident memory of the plugin once loaded; LoadMillis: the time it took.
	RSSBytes   int64 `json:"rssBytes"`
	LoadMillis int64 `json:"loadMillis"`
	// Error: the plugin cannot answer at all (index or model refused, wire refused): it exits after
	// this frame. LocalError: the local model is not loaded but the external provider answers.
	Error      string `json:"error,omitempty"`
	LocalError string `json:"localError,omitempty"`
}

// State is an open state of the cluster asked about, as its state machine holds it.
type State struct {
	Code     string `json:"code"`
	Severity string `json:"severity"` // ERROR, WARNING, INFO
	Server   string `json:"server,omitempty"`
	From     string `json:"from,omitempty"`
	Message  string `json:"message"`
}

// Action is an existing API action the asking user may run on this cluster now: an answer may
// propose one of them, exactly, and the GUI renders it as a button that calls Path with the
// user's own session. The plugin never runs anything.
type Action struct {
	Name   string `json:"name"`   // stable id, e.g. "server-reseed-logical"
	Label  string `json:"label"`  // what the button says
	Target string `json:"target"` // the server or the cluster it acts on
	Method string `json:"method"` // POST
	Path   string `json:"path"`   // /api/clusters/{cluster}/...
}

// Ask is one question.
type Ask struct {
	ID       string `json:"id"`
	Question string `json:"question"`
	Cluster  string `json:"cluster"`
	// Live is the redacted live state of the cluster as the model reads it (the lines of the
	// training format: "Cluster ..., topology ...", "Server ...: ...", "Open state ..."), capped.
	Live string `json:"live,omitempty"`
	// States are the cluster's open states, in the order the core read them.
	States  []State  `json:"states,omitempty"`
	Actions []Action `json:"actions,omitempty"`
}

// Cancel stops the ask of that id: the plugin answers it with Error "cancelled".
type Cancel struct {
	ID string `json:"id"`
}

// Progress is the phase of a running ask and the tokens written so far.
type Progress struct {
	ID     string `json:"id"`
	Phase  string `json:"phase"`
	Tokens int    `json:"tokens,omitempty"`
}

// Source is one entry of the Sources line: a state code or a document of the index.
type Source struct {
	Kind  string `json:"kind"`  // state, doc, impl, api, setting, mcp
	Ref   string `json:"ref"`   // the state code, else the document's URL
	Title string `json:"title"` // the chunk's title
}

// StateNote is a state explained verbatim by the program: its message as the code writes it and,
// when the index has it, what raises it. The model never restates a state.
type StateNote struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
	Cause    string `json:"cause,omitempty"`
	Open     bool   `json:"open"` // open on this cluster now
}

// Stats of one answer.
type Stats struct {
	PromptTokens    int   `json:"promptTokens,omitempty"`
	GeneratedTokens int   `json:"generatedTokens,omitempty"`
	RetrievalMillis int64 `json:"retrievalMillis"`
	PrefillMillis   int64 `json:"prefillMillis,omitempty"`
	DecodeMillis    int64 `json:"decodeMillis,omitempty"`
	TotalMillis     int64 `json:"totalMillis"`
	PromptBytes     int   `json:"promptBytes,omitempty"`
}

// Answer ends an ask: the model's text (empty when gated or failed), the program's own parts
// (the states verbatim, the Sources line, the "I don't know" gate) and how it was written.
type Answer struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	// Gated: no state code in the question and a term of it the index never names: the
	// documentation does not cover it, Text is the program's "I don't know" and no model ran.
	Gated   bool     `json:"gated,omitempty"`
	Unknown []string `json:"unknown,omitempty"`
	// States explained verbatim, Sources of the chunks put in the prompt, in prompt order.
	States  []StateNote `json:"states,omitempty"`
	Sources []Source    `json:"sources,omitempty"`
	// Writer that wrote Text; Fallback says why the local model wrote it instead of the provider.
	Writer   string `json:"writer,omitempty"`
	Fallback string `json:"fallback,omitempty"`
	// ProviderError: the external provider failed (the core keeps the fallback state open until a
	// provider answer succeeds); empty when it answered or was not asked.
	ProviderError string `json:"providerError,omitempty"`
	// Action: the one action of the ask's list the answer proposes, kept only when it names one
	// of them exactly.
	Action *Action `json:"action,omitempty"`
	// Error: the ask failed (cancelled, engine error, provider error without a local model).
	Error string `json:"error,omitempty"`
	Stats Stats  `json:"stats"`
}

// DataFile is a data file the plugin reads from DataDir, its sha256 compiled into the plugin's
// signed binary: replication-manager checks it before it chooses a variant, the plugin before it
// loads the file. A file that does not match is never loaded.
type DataFile struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Variant is one way to run the local model: a model file and how it is loaded, with the resident
// memory it needs (measured: model, context cache, index and process), in the order the core
// prefers them (fastest first).
type Variant struct {
	Name     string `json:"name"`  // q8_0-repack, q8_0, q4_k_m
	Model    string `json:"model"` // the DataFile.File of its model
	Repack   bool   `json:"repack"`
	RSSBytes int64  `json:"rssBytes"`
	// SecondsPerAnswer: the measured time of an answer of about 1,000 prompt tokens on the
	// reference host, for the GUI (indicative only).
	SecondsPerAnswer float64 `json:"secondsPerAnswer,omitempty"`
}

// Manifest is what a plugin prints for ManifestFlag.
type Manifest struct {
	WireVersion int    `json:"wireVersion"`
	Name        string `json:"name"`
	Tier        string `json:"tier"`
	License     string `json:"license,omitempty"`
	Description string `json:"description,omitempty"`
	// Build is the processor the binary is built for: avx2 (x86-64 with AVX2 and FMA), avx (x86-64
	// with AVX), arm64.
	Build  string `json:"build"`
	Engine string `json:"engine"`
	// Index is the retrieval index, Models the model files, Variants the ways to run them.
	Index    DataFile   `json:"index"`
	Models   []DataFile `json:"models"`
	Variants []Variant  `json:"variants"`
	// Providers are the external providers the plugin can call.
	Providers []string `json:"providers"`
}

// The processor builds.
const (
	BuildAVX2  = "avx2"
	BuildAVX   = "avx"
	BuildARM64 = "arm64"
)

// ModelOf returns the model file of a variant.
func (m *Manifest) ModelOf(v Variant) (DataFile, bool) {
	for _, f := range m.Models {
		if f.File == v.Model {
			return f, true
		}
	}
	return DataFile{}, false
}

// VariantNamed returns the variant of that name.
func (m *Manifest) VariantNamed(name string) (Variant, bool) {
	for _, v := range m.Variants {
		if v.Name == name {
			return v, true
		}
	}
	return Variant{}, false
}

// ErrWire is a peer of another wire version.
var ErrWire = errors.New("assistant wire version mismatch")

// WireMismatch is the refusal of a peer of another version, naming both.
func WireMismatch(what string, got int) error {
	return fmt.Errorf("%w: %s speaks assistant wire %d, replication-manager speaks assistant wire %d", ErrWire, what, got, WireVersion)
}

// CheckManifest refuses a manifest of another wire version, or one that names no index or a
// variant without its model.
func CheckManifest(m *Manifest) error {
	if m.WireVersion != WireVersion {
		return WireMismatch("plugin manifest "+m.Name, m.WireVersion)
	}
	if m.Index.File == "" || m.Index.SHA256 == "" {
		return fmt.Errorf("assistant plugin manifest %s: no index", m.Name)
	}
	for _, v := range m.Variants {
		if _, ok := m.ModelOf(v); !ok {
			return fmt.Errorf("assistant plugin manifest %s: variant %s names model %s, not in the manifest", m.Name, v.Name, v.Model)
		}
	}
	return nil
}

// WriteManifest prints a plugin's manifest, with this wire version.
func WriteManifest(w io.Writer, m Manifest) error {
	m.WireVersion = WireVersion
	return json.NewEncoder(w).Encode(m)
}

// ReadManifest reads a manifest a plugin printed, refusing another wire version.
func ReadManifest(r io.Reader) (*Manifest, error) {
	var m Manifest
	if err := json.NewDecoder(io.LimitReader(r, MaxFrameBytes)).Decode(&m); err != nil {
		return nil, fmt.Errorf("assistant plugin manifest: %w", err)
	}
	if err := CheckManifest(&m); err != nil {
		return nil, err
	}
	return &m, nil
}

// WriteFrame writes one frame as one line.
func WriteFrame(w io.Writer, f Frame) error {
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if len(b) >= MaxFrameBytes {
		return fmt.Errorf("assistant frame %s of %d bytes exceeds %d", f.Type, len(b), MaxFrameBytes)
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

// ErrFrameTooLong is a line over MaxFrameBytes, ErrBadFrame a line that is not a frame: the reader
// drops the line and goes on.
var (
	ErrFrameTooLong = errors.New("assistant frame too long")
	ErrBadFrame     = errors.New("assistant frame unreadable")
)

// NewReader is the reader ReadFrame expects.
func NewReader(r io.Reader) *bufio.Reader {
	return bufio.NewReaderSize(r, 64<<10)
}

// ReadFrame reads the next frame. A line over MaxFrameBytes is skipped whole and reported as
// ErrFrameTooLong (the next call reads the following line); io.EOF ends the stream.
func ReadFrame(r *bufio.Reader) (Frame, error) {
	var f Frame
	var line []byte
	tooLong := false
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			if err == io.EOF && len(line) > 0 && !tooLong {
				break
			}
			return f, err
		}
		if !tooLong {
			if len(line)+len(chunk) > MaxFrameBytes {
				tooLong, line = true, nil
			} else {
				line = append(line, chunk...)
			}
		}
		if !isPrefix {
			break
		}
	}
	if tooLong {
		return f, ErrFrameTooLong
	}
	if err := json.Unmarshal(line, &f); err != nil {
		return Frame{}, fmt.Errorf("%w: %v", ErrBadFrame, err)
	}
	return f, nil
}
