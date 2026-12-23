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
// Manifest: its build, the memory it needs beyond its model file and the index format it reads.
//
// replication-manager sends facts (the cluster's live state, its open states, the actions and the
// GUI pages the user may use); the plugin alone writes the prompt from them, in the format of the
// model it runs (one prompt builder, in the plugin): a retrained model changes the plugin and its
// data, never replication-manager.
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

	"github.com/signal18/replication-manager/plugins/signature"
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

// DataDirName names Vigie's data: the submodule plugins/data/assistant of the -pull repository
// links its git repository (one version: the model and the index), which replication-manager clones
// apart into <datadir>/.pull-data/assistant (server/server_pull_data.go).
const DataDirName = "assistant"

// The data files the plugin loads from the data directory, as they are: the index under this name
// and the model, the one file with ModelExtension. No list, no checksum: git delivered them, the
// plugin checks only that it can load them (llama.cpp's own GGUF load, the index's format).
const (
	IndexFile      = "assistant-index.db"
	ModelExtension = ".gguf"
)

// The frame types.
const (
	FrameInit     = "init"     // core → plugin, once, first
	FrameReady    = "ready"    // plugin → core, once, after init
	FrameAsk      = "ask"      // core → plugin
	FrameCancel   = "cancel"   // core → plugin
	FrameProgress = "progress" // plugin → core, while an ask runs
	FrameAnswer   = "answer"   // plugin → core, the end of an ask
)

// The writers: the local model, or an external provider an API key opens; WriterProgram marks an
// answer replication-manager wrote itself, no model involved (which cluster a question means).
const (
	WriterProgram            = "program"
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
	// DataDir holds Vigie's data: IndexFile and the model
	DataDir string `json:"dataDir"`
	// Writer: WriterLocal or an external provider. Variant: the model file in DataDir the core
	// chose to run, its memory allowing it, "" when no local model is loaded (none delivered, or
	// not enough memory): an external provider then writes alone, without the local fallback.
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

// The kinds of an action an answer offers (Action.Kind).
const (
	// ActionCall: an existing API call the asking user may make on this cluster now; the GUI
	// renders it as a button that calls Path with the user's own session, after a confirmation.
	ActionCall = "call"
	// ActionOpen: a GUI location, where a setting the answer's context cites is shown; the GUI
	// opens it (its tabs, its section) and highlights the setting. Nothing changes.
	ActionOpen = "open"
	// ActionFlow: a GUI flow replication-manager offers the asking user (FlowCreateCluster), opened
	// after a confirmation; what the flow does is checked by its own API call, as the user.
	ActionFlow = "flow"
	// ActionReply: a choice the program offers while it asks a question (a template, an
	// orchestrator, a setting among several): the GUI sends Target as the user's next message.
	ActionReply = "reply"
	// ActionSetting: a setting change the program prepared (Setting), applied by the GUI through the
	// settings API, as the user, only when the user clicks Apply; Undo sets the previous value back.
	ActionSetting = "setting"
	// ActionRun: an MCP tool the program prepared (Run), launched in process by the GUI as the user
	// (POST /api/assistant/actions/run: the tool's own ACL, its own handler), only when the user
	// clicks Run; a destructive tool also needs the target's name typed.
	ActionRun = "run"
)

// RunAction is an MCP tool call the program prepared: the tool, its arguments (prefilled from the
// question and the facts), what it does, whether it is destructive (its MCP destructiveHint: then
// Confirm is the name to type), and the required arguments still missing (then the GUI's button
// sends Fill, a message that starts their questions in the chat).
type RunAction struct {
	Tool        string            `json:"tool"`
	Arguments   map[string]string `json:"arguments,omitempty"`
	Effect      string            `json:"effect,omitempty"`
	Destructive bool              `json:"destructive,omitempty"`
	Confirm     string            `json:"confirm,omitempty"`
	Missing     []string          `json:"missing,omitempty"`
	Fill        string            `json:"fill,omitempty"`
	// Follow: a read tool the card calls with the same arguments until it says the run is done
	// (get-cluster-services after cluster-start: each service's outcome).
	Follow string `json:"follow,omitempty"`
}

// SettingChange is a setting change the program prepared for the user to apply: the setting, its
// scope (a cluster's, or the instance's), its current and new values, its help line, and the
// settings API calls (as the GUI makes them) that apply it and that set the previous value back.
type SettingChange struct {
	Key     string `json:"key"`
	Scope   string `json:"scope"` // "cluster" or "instance"
	Cluster string `json:"cluster,omitempty"`
	Current string `json:"current"`
	New     string `json:"new"`
	Help    string `json:"help,omitempty"`
	// Tool: the MCP tool that applies it (cluster-set-setting for a cluster's setting; none for an
	// instance's, which keeps the global settings API), with ApplyValue and UndoValue the values the
	// tool takes (on/off for a switch).
	Tool       string `json:"tool,omitempty"`
	ApplyValue string `json:"applyValue,omitempty"`
	UndoValue  string `json:"undoValue,omitempty"`
}

// The GUI flows replication-manager offers (ActionFlow, by Action.Name), each opened after a
// confirmation; what it then does is checked by its own API call, as the user.
const (
	// FlowCreateCluster opens the GUI's New cluster window: offered to a user who may create one
	// (for free, or paid with the credit of their session) and sees none or asks to.
	FlowCreateCluster = "create-cluster"
	// FlowCreateApp opens the New server window of the cluster Action.Target, its type set to app,
	// with that cluster's template catalogue: offered to a user who may add an app there.
	FlowCreateApp = "create-app"
	// FlowAddServer opens the New server window of the cluster Action.Target: offered to a user who
	// may add a server there.
	FlowAddServer = "add-server"
	// FlowOpenCluster opens the page of the cluster Action.Target, where the user acts on it (a
	// backup, a switchover...): offered with an answer about such an action.
	FlowOpenCluster = "open-cluster"
)

// The GUI pages a setting is shown on (Location.Page): a cluster's Setup, Maintenance or Configs
// tab, or the instance's Setup tab (the global settings).
const (
	PageSetup       = "setup"
	PageMaintenance = "maintenance"
	PageConfigs     = "configs"
	PageGlobalSetup = "global-setup"
)

// Pages are the values of Location.Page.
var Pages = []string{PageSetup, PageMaintenance, PageConfigs, PageGlobalSetup}

// Action is what an answer may offer: an API call the asking user may make (ActionCall, offered
// by replication-manager, which the model may propose, exactly) or a setting's GUI location
// (ActionOpen, offered by the plugin from the locations its index holds, on a page the user may
// open). The plugin never runs anything.
type Action struct {
	Kind   string `json:"kind"`             // ActionCall or ActionOpen
	Name   string `json:"name"`             // stable id, e.g. "server-start-slave", "open-setting"
	Label  string `json:"label"`            // what the button says
	Target string `json:"target"`           // the server or the cluster it acts on; the setting it opens
	Method string `json:"method,omitempty"` // ActionCall: POST
	Path   string `json:"path,omitempty"`   // ActionCall: /api/clusters/{cluster}/...
	// Open: ActionOpen's location.
	Open *Location `json:"open,omitempty"`
	// Prefill: an ActionFlow's window opened with these values (field name: value), from the
	// questions the program asked; the user still reviews and confirms in the window.
	Prefill map[string]string `json:"prefill,omitempty"`
	// Setting: an ActionSetting's change.
	Setting *SettingChange `json:"setting,omitempty"`
	// Run: an ActionRun's tool call.
	Run *RunAction `json:"run,omitempty"`
	// Auto: the GUI opens an ActionFlow at once, without a confirmation: the program sets it only on
	// a flow that changes nothing (a cluster's page the user asked to open, a window opened
	// prefilled after its questions, where the user still confirms), in answer to the user's request.
	Auto bool `json:"auto,omitempty"`
}

// Location is where the GUI shows a setting, as the dashboard's source declares it: generated from
// that source when the index is built (never written by hand) and shipped with the index.
type Location struct {
	Setting string `json:"setting"`
	Page    string `json:"page"` // one of Pages
	// Tabs are the tab labels to select, outermost first: the page's own tab (Setup, Maintenance,
	// Configs), then the tabs inside it (High Availability, Failover).
	Tabs []string `json:"tabs,omitempty"`
	// Section: the Setup section's key (isRepFailOverOpen), opened as the settings links of the
	// GUI open one; or the panel a Maintenance tab shows on demand (showBackupSettings).
	Section string `json:"section,omitempty"`
	// Frame: the titled frame, accordion or group inside the section that holds the setting.
	Frame string `json:"frame,omitempty"`
	// Label: the setting's row label.
	Label string `json:"label,omitempty"`
}

// Live is the live state of the cluster a question is about, as facts read and redacted by
// replication-manager (no secret, never a log line): the plugin writes them in its model's format.
type Live struct {
	Topology string `json:"topology"`
	// Settings: the cluster settings the question names, when the user may read them, as the API
	// serves them (masked), the secrets left out.
	Settings []Setting `json:"settings,omitempty"`
	// Servers: in the cluster's order, each with its replication channels that are not healthy.
	Servers []Server `json:"servers,omitempty"`
}

// Setting is a setting and its value.
type Setting struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Server is a database server of the cluster.
type Server struct {
	URL         string        `json:"url"`
	State       string        `json:"state"`
	Version     string        `json:"version,omitempty"`
	Replication []Replication `json:"replication,omitempty"`
}

// Replication is a replication channel of a server that is not healthy (a thread stopped, an
// error, a delay), named as SHOW SLAVE STATUS names its fields.
type Replication struct {
	ConnectionName      string `json:"connectionName,omitempty"`
	SlaveIORunning      string `json:"slaveIORunning"`
	SlaveSQLRunning     string `json:"slaveSQLRunning"`
	SecondsBehindMaster *int64 `json:"secondsBehindMaster,omitempty"`
	LastIOErrno         string `json:"lastIOErrno,omitempty"`
	LastIOError         string `json:"lastIOError,omitempty"`
	LastSQLErrno        string `json:"lastSQLErrno,omitempty"`
	LastSQLError        string `json:"lastSQLError,omitempty"`
	GtidIOPos           string `json:"gtidIOPos,omitempty"`
}

// User is the asking user's context, for a question asked without a selected cluster (and with
// one): who asks, the clusters they see with their rights there, their credit, as facts read and
// bounded by replication-manager under the user's own rights.
type User struct {
	Name     string           `json:"name"`
	Clusters []ClusterSummary `json:"clusters,omitempty"`
	// More: how many more clusters the user sees than Clusters lists (the bound).
	More int `json:"more,omitempty"`
	// Plan, Credit, CreditAt, DebitAllowed and DebitLimit: the Cloud18 account of the user's
	// session (its plan, its credit balance in credits, 1 credit = 1 EUR, and when it was written,
	// RFC 3339, whether the contract allows going into debit and its limit in EUR); a nil Credit:
	// the session does not carry it, nothing is said about credit then.
	Plan         string   `json:"plan,omitempty"`
	Credit       *float64 `json:"credit,omitempty"`
	CreditAt     string   `json:"creditAt,omitempty"`
	DebitAllowed bool     `json:"debitAllowed,omitempty"`
	DebitLimit   *float64 `json:"debitLimit,omitempty"`
	// Notes are what the program says to this user whatever the model writes (no credit left for a
	// paid cluster, and where to add some).
	Notes []string `json:"notes,omitempty"`
}

// ClusterSummary is a cluster the user sees, summarized.
type ClusterSummary struct {
	Name     string `json:"name"`
	Topology string `json:"topology"`
	// Servers counts its database servers by state ("1 Master, 2 Slave").
	Servers string `json:"servers,omitempty"`
	// OpenStates counts its open states (every domain); Critical names its open errors.
	OpenStates int     `json:"openStates"`
	Critical   []State `json:"critical,omitempty"`
	// Rights: what the user may do there beyond reading it (empty: read only).
	Rights []string `json:"rights,omitempty"`
}

// Ask is one question.
type Ask struct {
	ID       string `json:"id"`
	Question string `json:"question"`
	Cluster  string `json:"cluster"`
	// Live: the cluster's live state, redacted and bounded.
	Live *Live `json:"live,omitempty"`
	// States are the cluster's open states, in the order the core read them.
	States []State `json:"states,omitempty"`
	// Actions: the API calls the asking user may make (ActionCall), each checked as the call
	// itself would be.
	Actions []Action `json:"actions,omitempty"`
	// Pages: the GUI pages (Pages) the asking user may open on this cluster: a setting's location
	// is offered there only.
	Pages []string `json:"pages,omitempty"`
	// User: the asking user's context. Cluster is "" for a question asked without a cluster.
	User *User `json:"user,omitempty"`
	// Notes: what the program says with the answer whatever it is (a form in progress dropped by
	// this question): the runtime adds them to the answer's notes.
	Notes []string `json:"notes,omitempty"`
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
// Refusal is the model's own "I don't know", as it was trained to write it (the plugin's
// rag.Refusal): with Answer.Gated, what tells a refusal from an answer.
const Refusal = "I don't know: the documentation does not cover this."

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
	// Actions the answer offers: the API call of the ask's list the model proposes, kept only when
	// it names one of them exactly, and the GUI locations of the settings its context cites, on
	// the pages of the ask. replication-manager keeps only those (assistantplugin.KeepOffered).
	Actions []Action `json:"actions,omitempty"`
	// Notes the program adds whatever the model wrote (User.Notes when the question is the user's).
	Notes []string `json:"notes,omitempty"`
	// Error: the ask failed (cancelled, engine error, provider error without a local model).
	Error string `json:"error,omitempty"`
	Stats Stats  `json:"stats"`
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
	// ModelOverheadBytes: the resident memory the plugin needs beyond the model file it maps (the
	// context cache, the compute buffers, the index, the process): the core runs the model only
	// when its file size plus this fits the memory it has.
	ModelOverheadBytes int64 `json:"modelOverheadBytes"`
	// IndexFormat: the format of IndexFile the plugin reads (the index's SQLite user_version).
	IndexFormat int `json:"indexFormat"`
	// Providers are the external providers the plugin can call.
	Providers []string `json:"providers"`
}

// The processor builds.
const (
	BuildAVX2  = "avx2"
	BuildAVX   = "avx"
	BuildARM64 = "arm64"
)

// ErrWire is a peer of another wire version.
var ErrWire = errors.New("assistant wire version mismatch")

// WireMismatch is the refusal of a peer of another version, naming both.
func WireMismatch(what string, got int) error {
	return fmt.Errorf("%w: %s speaks assistant wire %d, replication-manager speaks assistant wire %d", ErrWire, what, got, WireVersion)
}

// CheckManifest refuses a manifest of another wire version.
func CheckManifest(m *Manifest) error {
	if m.WireVersion != WireVersion {
		return WireMismatch("plugin manifest "+m.Name, m.WireVersion)
	}
	if m.ModelOverheadBytes < 0 {
		return fmt.Errorf("assistant plugin manifest %s: negative model overhead", m.Name)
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
