// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package assistantplugin is replication-manager's side of Vigie, the assistant of the GUI
// (doc/implementation/cluster/ASSISTANT_PLUGIN.md): one plugin process per instance, started on the
// first question and stopped after an idle period, fed by one worker from a bounded queue, under
// the bounds of F2 and T18 (one request at a time, a queue that refuses when full, a timeout per
// answer, a memory cap, a thread cap, nice 19, oom_score_adj 1000). Nothing here depends on a
// model: the plugin chooses the context, writes the answer and checks it; this package decides
// whether it runs (its build for this processor, its signature, the licence, the variant the
// memory allows) and keeps it bounded.
package assistantplugin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	"github.com/signal18/replication-manager/utils/hostres"
)

// The bounds (ASSISTANT_PLUGIN.md § Bounds): constants of the first version, no setting.
const (
	// QueueSize: the questions waiting beside the one running; a full queue refuses (429).
	QueueSize = 8
	// AnswerTimeoutLocal and AnswerTimeoutExternal bound one answer, the start excluded.
	AnswerTimeoutLocal    = 600 * time.Second
	AnswerTimeoutExternal = 120 * time.Second
	// ProviderTimeout bounds one call to an external provider: under AnswerTimeoutExternal, so the
	// local fallback still fits in the local timeout.
	ProviderTimeout = 90 * time.Second
	// MemoryCapBytes: the resident memory a plugin process is killed above, at most.
	MemoryCapBytes = 2 << 30
	// ExternalOnlyCapBytes: the cap of a plugin that loads no local model.
	ExternalOnlyCapBytes = 512 << 20
	// MaxThreads caps the engine's threads: decoding is no faster beyond.
	MaxThreads = 8
	// IdleStop: a plugin unused this long is stopped (its memory goes back to the host).
	IdleStop = 10 * time.Minute
	// ReadyTimeout bounds the start of the plugin (the model verified and loaded).
	ReadyTimeout = 120 * time.Second
	// MaxTokens caps an answer; PayloadMaxBytes what one call sends to an external provider.
	MaxTokens       = 300
	PayloadMaxBytes = 32 << 10
	// MaxQuestionBytes bounds a question.
	MaxQuestionBytes = 2 << 10
	// keep: an answer is kept this long after it is done, perUser answers per user at most,
	// maxKept in all (F4).
	keepAnswers = 15 * time.Minute
	perUser     = 4
	maxKept     = 64
	// refusals: the refusal times remembered, and the window a sustained refusal is read in.
	maxRefusals = 64
	// RefusalWindow: the refusals of a full queue are read over it; refusalMinutes distinct minutes
	// of them make the refusal sustained (the state).
	RefusalWindow      = 10 * time.Minute
	refusalMinutes     = 3
	manifestRunTimeout = 15 * time.Second
)

// Settings are the instance's assistant settings (assistant-*).
type Settings struct {
	Enabled  bool
	Provider string // wire.WriterLocal or an external provider
	Endpoint string
	Model    string
	APIKey   string
}

func (s Settings) external() bool { return s.Provider != "" && s.Provider != wire.WriterLocal }

// key identifies the settings a running process was started with (the API key included, never
// shown): a change restarts it.
func (s Settings) key() string {
	// the key's digest, never the key itself: this string is compared, never shown, but a key is
	// kept in one place only
	sum := sha256.Sum256([]byte(s.APIKey))
	return strings.Join([]string{s.Provider, s.Endpoint, s.Model, hex.EncodeToString(sum[:])}, "\x00")
}

// ErrNotInstalled: no assistant plugin is delivered on this instance (a free or community one).
var ErrNotInstalled = errors.New("the Vigie plugin is not installed")

// Host is what the runtime needs from replication-manager.
type Host interface {
	Settings() Settings
	// PluginDirs are the directories a delivered plugin is looked for in, first first.
	PluginDirs() []string
	// VerifyPlugin checks a plugin binary's signature (and records a refusal as every plugin
	// family does, WARN0206); RefusePlugin records a refusal found after it (a manifest or a
	// ready frame of another wire), nil clearing it.
	VerifyPlugin(path string) error
	RefusePlugin(path string, err error)
	// Licensed is nil when the instance may start a commercial plugin.
	Licensed() error
	// DataDir is <ShareDir>/plugins/data/assistant.
	DataDir() string
	// Prepare builds the ask of a request when it reaches the worker: the redacted live state of
	// its cluster, read under its user's ACL.
	Prepare(r *Request) (wire.Ask, error)
	Logf(level int, format string, args ...any)
}

// Request is one question and, once done, its answer.
type Request struct {
	ID       string    `json:"id"`
	User     string    `json:"-"`
	Cluster  string    `json:"cluster"`
	Question string    `json:"question"`
	Created  time.Time `json:"created"`
	// Phase: queued, starting, retrieval, prefill, decode, done; Position in the queue while
	// queued (1 = next).
	Phase    string       `json:"phase"`
	Position int          `json:"position,omitempty"`
	Tokens   int          `json:"tokens,omitempty"`
	Answer   *wire.Answer `json:"answer,omitempty"`
	Error    string       `json:"error,omitempty"`
	Finished time.Time    `json:"finished,omitzero"`
	// Detail: what the start is doing (the model verified, loaded), for the GUI.
	Detail string `json:"detail,omitempty"`
	// Host is what replication-manager decided when the question was asked (the user's rights on
	// the cluster), read back by Host.Prepare.
	Host any `json:"-"`
	// ctx is the running request's: its user's cancel ends it, at any step
	ctx    context.Context
	cancel context.CancelCauseFunc
}

// Status is the assistant of this instance, as the API and the GUI show it.
type Status struct {
	Enabled bool `json:"enabled"`
	// Installed: a plugin binary is delivered (any build): without it Vigie is not shown at all.
	Installed bool `json:"installed"`
	// Available: the plugin can answer (the last start succeeded, or nothing refuses it yet);
	// Reason says why not, in the words of the state (StateCode) the instance holds.
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
	// Binary: the build this processor runs; Baseline the processor's.
	Binary   string `json:"binary,omitempty"`
	Baseline string `json:"baseline"`
	Engine   string `json:"engine,omitempty"`
	// Variant: the local model run (its name), Model its file in DataDir, NeedBytes the memory it
	// needs; DataDir: where Vigie's data is (the submodule of the -pull repository, cloned apart).
	Variant      string         `json:"variant,omitempty"`
	Model        string         `json:"model,omitempty"`
	NeedBytes    int64          `json:"needBytes,omitempty"`
	DataDir      string         `json:"dataDir,omitempty"`
	Memory       hostres.Memory `json:"memory"`
	ReserveBytes int64          `json:"reserveBytes"`
	// Writer: local or the external provider; Endpoint and Model its (no key, ever).
	Writer        string `json:"writer"`
	External      bool   `json:"external"`
	Endpoint      string `json:"endpoint,omitempty"`
	ProviderModel string `json:"providerModel,omitempty"`
	KeySet        bool   `json:"keySet"`
	// ProviderFailing: the provider's last failure while the local model answers in its place.
	ProviderFailing string `json:"providerFailing,omitempty"`
	// Process: running, its resident memory, its start.
	Running      bool      `json:"running"`
	RSSBytes     int64     `json:"rssBytes,omitempty"`
	PeakRSSBytes int64     `json:"peakRssBytes,omitempty"`
	CapBytes     int64     `json:"capBytes,omitempty"`
	Started      time.Time `json:"started,omitzero"`
	LastExit     string    `json:"lastExit,omitempty"`
	// Queue: waiting, its size, the request running.
	QueueLength int  `json:"queueLength"`
	QueueSize   int  `json:"queueSize"`
	Busy        bool `json:"busy"`
	// Refused: questions refused because the queue was full, in the window of the state.
	Refused int `json:"refused"`
}

// Runtime is the assistant of one instance.
type Runtime struct {
	host Host

	mu       sync.Mutex
	pending  []*Request
	running  *Request
	byID     map[string]*Request
	refusals []time.Time
	wake     chan struct{}
	quit     chan struct{}
	stopped  chan struct{}

	// the process and what it was started with
	proc         *Process
	procKey      string
	procBinary   string
	procCap      int64
	lastUsed     time.Time
	lastExit     string
	lastReason   string
	lastErr      error
	lastChoice   Choice
	lastBinary   string
	engine       string
	providerErr  string
	manifests    map[string]cachedManifest
	signatures   map[string]verifiedFile
	precheckMu   sync.Mutex
	lastPrecheck time.Time
}

type cachedManifest struct {
	size  int64
	mtime time.Time
	m     *wire.Manifest
	err   error
}

// New starts the runtime's worker.
func New(host Host) *Runtime {
	r := &Runtime{host: host, byID: map[string]*Request{}, wake: make(chan struct{}, 1),
		quit: make(chan struct{}), stopped: make(chan struct{}), manifests: map[string]cachedManifest{}, signatures: map[string]verifiedFile{}}
	go r.worker()
	return r
}

// Close stops the worker and the plugin: the request running is cancelled, the worker awaited.
func (r *Runtime) Close() {
	r.mu.Lock()
	select {
	case <-r.quit:
	default:
		close(r.quit)
	}
	if q := r.running; q != nil && q.cancel != nil {
		q.cancel(ErrCancelled)
	}
	p := r.proc
	r.mu.Unlock()
	select {
	case <-r.stopped:
	case <-time.After(2 * cancelGrace):
	}
	if p != nil {
		p.Stop()
	}
	r.mu.Lock()
	if q := r.proc; q != nil && q != p {
		go q.Stop()
	}
	r.proc = nil
	r.mu.Unlock()
}

// ErrQueueFull is a question refused because the queue is full (HTTP 429).
var ErrQueueFull = errors.New("Vigie is busy: the queue of questions is full, ask again in a moment")

// ErrDisabled is a question while assistant-enabled is off.
var ErrDisabled = errors.New("Vigie is disabled (assistant-enabled)")

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Ask queues a question; the request is returned with its position. A full queue refuses and
// counts the refusal (the state of a sustained refusal).
func (r *Runtime) Ask(user, clusterName, question string, host any) (Request, error) {
	question = strings.TrimSpace(question)
	if question == "" {
		return Request{}, errors.New("empty question")
	}
	if len(question) > MaxQuestionBytes {
		return Request{}, fmt.Errorf("question over %d bytes", MaxQuestionBytes)
	}
	if !r.host.Settings().Enabled {
		return Request{}, ErrDisabled
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if len(r.pending) >= QueueSize {
		r.refusals = append(r.refusals, now)
		if len(r.refusals) > maxRefusals {
			r.refusals = append([]time.Time(nil), r.refusals[len(r.refusals)-maxRefusals:]...)
		}
		return Request{}, ErrQueueFull
	}
	r.dropOldLocked(now)
	req := &Request{ID: newID(), User: user, Cluster: clusterName, Question: question, Created: now, Phase: wire.PhaseQueued, Host: host}
	r.pending = append(r.pending, req)
	r.byID[req.ID] = req
	r.positionsLocked()
	select {
	case r.wake <- struct{}{}:
	default:
	}
	return r.copyLocked(req), nil
}

// Answered records a question replication-manager answered itself, no model involved (which
// cluster a question means): a done request the asking user reads as any other, under the same
// bounds (an answer kept 15 minutes, 4 per user).
func (r *Runtime) Answered(user, clusterName, question string, a wire.Answer) (Request, error) {
	question = strings.TrimSpace(question)
	if question == "" {
		return Request{}, errors.New("empty question")
	}
	if len(question) > MaxQuestionBytes {
		return Request{}, fmt.Errorf("question over %d bytes", MaxQuestionBytes)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	a.Writer = wire.WriterProgram
	req := &Request{ID: newID(), User: user, Cluster: clusterName, Question: question, Created: now, Finished: now,
		Phase: wire.PhaseDone, Answer: &a}
	req.Answer.ID = req.ID
	r.byID[req.ID] = req
	r.dropOldLocked(now)
	return r.copyLocked(req), nil
}

// positionsLocked numbers the waiting requests (1 = next).
func (r *Runtime) positionsLocked() {
	for i, q := range r.pending {
		q.Position = i + 1
	}
}

// copyLocked is a snapshot of a request for the API.
func (r *Runtime) copyLocked(q *Request) Request {
	c := *q
	c.cancel, c.ctx, c.Host = nil, nil, nil
	if q.Answer != nil {
		a := *q.Answer
		c.Answer = &a
	}
	return c
}

// ErrNotFound: no such request for this user (asked by another user, or dropped).
var ErrNotFound = errors.New("no such request")

// Get returns a request of user.
func (r *Runtime) Get(user, id string) (Request, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	q, ok := r.byID[id]
	if !ok || q.User != user {
		return Request{}, ErrNotFound
	}
	return r.copyLocked(q), nil
}

// Cancel cancels a request of user: removed from the queue, or stopped while it runs.
func (r *Runtime) Cancel(user, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	q, ok := r.byID[id]
	if !ok || q.User != user {
		return ErrNotFound
	}
	for i, p := range r.pending {
		if p == q {
			r.pending = append(r.pending[:i:i], r.pending[i+1:]...)
			r.positionsLocked()
			q.Phase, q.Error, q.Finished, q.Position = wire.PhaseDone, ErrCancelled.Error(), time.Now(), 0
			return nil
		}
	}
	if q == r.running && q.cancel != nil {
		q.cancel(ErrCancelled)
	}
	return nil
}

// Forget is a new conversation for user: their queued questions are removed, the running one is
// cancelled, and every request of theirs is forgotten (the answers kept for them included). It
// returns how many requests it dropped.
func (r *Runtime) Forget(user string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	queued := r.pending[:0:0]
	for _, p := range r.pending {
		if p.User != user {
			queued = append(queued, p)
		}
	}
	if len(queued) != len(r.pending) {
		r.pending = queued
		r.positionsLocked()
	}
	if q := r.running; q != nil && q.User == user && q.cancel != nil {
		q.cancel(ErrCancelled)
	}
	for id, q := range r.byID {
		if q.User == user {
			delete(r.byID, id)
			n++
		}
	}
	return n
}

// dropOldLocked forgets answers past keepAnswers, then the oldest beyond perUser per user and
// maxKept in all.
func (r *Runtime) dropOldLocked(now time.Time) {
	var done []*Request
	for id, q := range r.byID {
		if q.Phase != wire.PhaseDone {
			continue
		}
		if now.Sub(q.Finished) > keepAnswers {
			delete(r.byID, id)
			continue
		}
		done = append(done, q)
	}
	sort.Slice(done, func(i, j int) bool { return done[i].Finished.After(done[j].Finished) })
	count := map[string]int{}
	kept := 0
	for _, q := range done {
		count[q.User]++
		kept++
		if count[q.User] > perUser || kept > maxKept {
			delete(r.byID, q.ID)
		}
	}
}

// worker serves the requests one at a time and stops an idle plugin.
func (r *Runtime) worker() {
	defer close(r.stopped)
	idle := time.NewTicker(30 * time.Second)
	defer idle.Stop()
	for {
		select {
		case <-r.quit:
			return
		case <-r.wake:
		case <-idle.C:
			r.stopIfIdle()
			continue
		}
		for {
			select {
			case <-r.quit:
				return
			default:
			}
			q := r.next()
			if q == nil {
				break
			}
			r.serve(q)
		}
	}
}

// next takes the first waiting request.
func (r *Runtime) next() *Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.pending) == 0 {
		return nil
	}
	q := r.pending[0]
	r.pending = append([]*Request(nil), r.pending[1:]...) // a fresh array: the served one is freed
	r.positionsLocked()
	q.Position = 0
	q.Phase = wire.PhaseStarting
	q.ctx, q.cancel = context.WithCancelCause(context.Background())
	r.running = q
	return q
}

// stopIfIdle stops a plugin unused for IdleStop.
func (r *Runtime) stopIfIdle() {
	r.mu.Lock()
	p := r.proc
	if p == nil || r.running != nil || time.Since(r.lastUsed) < IdleStop {
		r.mu.Unlock()
		return
	}
	r.proc = nil
	r.mu.Unlock()
	r.host.Logf(LvlInfo, "Vigie: plugin stopped after %s idle", IdleStop)
	p.Stop()
}

// serve runs one request.
func (r *Runtime) serve(q *Request) {
	finish := func(a *wire.Answer, err error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		q.Phase, q.Finished, q.Detail, q.Answer = wire.PhaseDone, time.Now(), "", a
		if err != nil {
			q.Error = err.Error()
		} else if a != nil && a.Error != "" {
			q.Error = a.Error
		}
		r.running = nil
		r.lastUsed = time.Now()
	}
	defer q.cancel(nil)
	settings := r.host.Settings()
	if !settings.Enabled {
		finish(nil, ErrDisabled)
		return
	}
	proc, external, err := r.ensure(q, settings)
	if err != nil {
		finish(nil, err)
		return
	}
	if context.Cause(q.ctx) != nil { // cancelled while the plugin started
		finish(nil, ErrCancelled)
		return
	}
	ask, err := r.host.Prepare(q)
	if err != nil {
		finish(nil, err)
		return
	}
	ask.ID, ask.Question, ask.Cluster = q.ID, q.Question, q.Cluster
	timeout := AnswerTimeoutLocal
	if external && proc.Ready().Variant == "" {
		timeout = AnswerTimeoutExternal
	}
	ctx, cancelTimeout := context.WithTimeout(q.ctx, timeout)
	defer cancelTimeout()
	r.mu.Lock()
	q.Phase = wire.PhaseRetrieval
	r.mu.Unlock()
	onProgress := func(p wire.Progress) {
		r.mu.Lock()
		q.Phase, q.Tokens = p.Phase, p.Tokens
		r.mu.Unlock()
	}
	a, err := proc.Ask(ctx, ask, onProgress)
	if errors.Is(err, ErrEndedUnread) && ctx.Err() == nil {
		// the process had ended between two questions and never read this one: asked again, once,
		// to a fresh process
		r.noteExit(proc)
		if proc, _, err = r.ensure(q, settings); err == nil {
			a, err = proc.Ask(ctx, ask, onProgress)
		}
	}
	if err != nil {
		if proc != nil {
			r.noteExit(proc)
		}
		finish(nil, err)
		return
	}
	r.mu.Lock()
	switch {
	case a.ProviderError != "" && a.Writer == wire.WriterLocal:
		// the plugin names the provider in its error; named here only when it did not
		r.providerErr = a.ProviderError
		if !strings.HasPrefix(a.ProviderError, settings.Provider+":") {
			r.providerErr = settings.Provider + ": " + a.ProviderError
		}
	case a.Writer != "" && a.Writer != wire.WriterLocal && a.Error == "":
		r.providerErr = ""
	}
	r.mu.Unlock()
	a.Actions = KeepOffered(a.Actions, ask)
	a.Notes = append(a.Notes, ask.Notes...) // the program's, whatever the plugin wrote
	if f, ok := q.Host.(Fallbacker); ok && a.Error == "" && Refused(a) {
		// a question that is not a precise one: the program's answer in place of the refusal
		if fb, ok := f.Fallback(); ok {
			a.Text, a.Actions, a.Sources, a.States, a.Writer = fb.Text, fb.Actions, nil, nil, wire.WriterProgram
			a.Notes = append(a.Notes, fb.Notes...)
		}
	}
	finish(&a, nil)
}

// Fallbacker is a request's host that gives the program's answer in place of a refusal (the
// gate's, or the model's own wire.Refusal): for a question that is not a precise one, the
// documentation's refusal is never the answer (doc/implementation/cluster/ASSISTANT_PLUGIN.md,
// § What Vigie can do, what to do next). Fallback is called only then: what it reads is never read
// for an answered question. Its answer is the program's, built from the user's rights as the
// program's own answers are (Answered), never filtered by KeepOffered (it holds example questions,
// which no ask offers).
type Fallbacker interface {
	Fallback() (wire.Answer, bool)
}

// Refused: the answer is the documentation's refusal: the gate's (Gated), or the model's own, the
// whole text (an answer that begins with "I don't know" and goes on is an answer).
func Refused(a wire.Answer) bool {
	return a.Gated || strings.TrimSpace(a.Text) == wire.Refusal
}

// noteExit records why a process ended and forgets it.
func (r *Runtime) noteExit(p *Process) {
	if p.Alive() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastExit = p.ExitReason()
	if r.proc == p {
		r.proc = nil
	}
	r.host.Logf(LvlWarn, "Vigie: plugin process ended: %s", r.lastExit)
}

// setDetail tells the GUI what the start does (q nil: a precheck).
func (r *Runtime) setDetail(q *Request, d string) {
	if q == nil {
		return
	}
	r.mu.Lock()
	q.Detail = d
	r.mu.Unlock()
}

// ensure returns a running process for these settings, starting one when needed: the build of
// this processor, its signature, the licence, its manifest (its wire), the index, the variant the
// memory allows. Every refusal is the reason the state and the GUI show.
func (r *Runtime) ensure(q *Request, s Settings) (*Process, bool, error) {
	r.mu.Lock()
	p, key := r.proc, r.procKey
	r.mu.Unlock()
	if p != nil && p.Alive() && key == s.key() {
		return p, s.external(), nil
	}
	if p != nil {
		r.noteExit(p)
		if p.Alive() { // the settings changed: a fresh process with the new ones
			r.mu.Lock()
			r.proc = nil
			r.mu.Unlock()
			p.Stop()
		}
	}
	plan, err := r.plan(s, q)
	r.mu.Lock()
	r.lastChoice, r.lastBinary = plan.choice, plan.binary
	if err != nil {
		r.lastReason, r.lastErr = err.Error(), err
		r.mu.Unlock()
		return nil, false, err
	}
	r.mu.Unlock()
	r.setDetail(q, "loading the model")
	init := wire.Init{Wire: wire.WireVersion, DataDir: r.host.DataDir(), Writer: s.Provider, Variant: plan.choice.Model,
		Endpoint: s.Endpoint, Model: s.Model, APIKey: s.APIKey, Threads: plan.limits.Threads, MaxTokens: MaxTokens,
		ProviderTimeoutSeconds: int(ProviderTimeout / time.Second), PayloadMaxBytes: PayloadMaxBytes}
	if init.Writer == "" {
		init.Writer = wire.WriterLocal
	}
	proc, err := StartProcess(plan.path, init, plan.limits, r.host.Logf)
	if errors.Is(err, wire.ErrWire) {
		r.host.RefusePlugin(plan.path, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		r.lastErr = fmt.Errorf("the plugin did not start: %w", err)
		r.lastReason = r.lastErr.Error()
		return nil, false, r.lastErr
	}
	rd := proc.Ready()
	r.proc, r.procKey, r.procBinary, r.procCap, r.lastUsed = proc, s.key(), plan.path, plan.limits.MemoryCapBytes, time.Now()
	r.engine = rd.Engine
	r.lastReason, r.lastErr = "", nil
	if rd.LocalError != "" {
		r.host.Logf(LvlWarn, "Vigie: the local model is not loaded, %s answers alone: %s", s.Provider, rd.LocalError)
	}
	r.host.Logf(LvlInfo, "Vigie: plugin %s started (writer %s, variant %s, engine %s, %d index chunks, %s resident, loaded in %d ms, cap %s, %d threads)",
		filepath.Base(plan.path), init.Writer, rd.Variant, rd.Engine, rd.IndexChunks, MB(rd.RSSBytes), rd.LoadMillis, MB(plan.limits.MemoryCapBytes), plan.limits.Threads)
	return proc, s.external(), nil
}

type startPlan struct {
	binary string
	path   string
	choice Choice
	limits Limits
}

// plan resolves what a start runs, or why nothing can.
func (r *Runtime) plan(s Settings, q *Request) (startPlan, error) {
	var pl startPlan
	baseline := hostres.Baseline()
	pl.binary = BinaryFor(baseline)
	if !r.Installed() {
		return pl, ErrNotInstalled
	}
	if pl.binary == "" {
		if !s.external() {
			return pl, fmt.Errorf("this processor (%s) runs no build of the local model: Vigie needs AVX on x86 or the dot product instructions on arm64, or an external provider (assistant-llm-provider)", baseline)
		}
		// the external provider only: no local model is loaded
		pl.binary = PluginName
		if runtime.GOARCH == "amd64" {
			pl.binary = PluginName + AVXSuffix
		}
	}
	path := r.find(pl.binary)
	if path == "" {
		return pl, fmt.Errorf("the Vigie plugin build for this processor (%s) is not delivered: %s", baseline, pl.binary)
	}
	pl.path = path
	if err := r.verifyPlugin(path); err != nil {
		return pl, fmt.Errorf("plugin %s refused: %w", pl.binary, err)
	}
	if err := r.host.Licensed(); err != nil {
		return pl, fmt.Errorf("Vigie is a commercial plugin: %w", err)
	}
	m, err := r.manifest(path)
	if err != nil {
		return pl, err
	}
	// the data as git delivered it: the plugin checks it can load the files (llama.cpp's own GGUF
	// load, the index's format) and says why not
	model, size, derr := FindData(r.host.DataDir())
	var choice Choice
	cerr := derr
	if derr == nil {
		choice, cerr = ChooseModel(model, size, m.ModelOverheadBytes, hostres.ReadMemory())
	} else {
		choice.Reason = derr.Error()
	}
	pl.choice = choice
	threads := max(1, hostres.CPUs()/2)
	threads = min(threads, MaxThreads)
	switch {
	case cerr == nil:
		pl.limits = Limits{Threads: threads, MemoryCapBytes: min(int64(MemoryCapBytes), choice.AvailableBytes), ReadyTimeout: ReadyTimeout}
	case s.external():
		// the provider writes alone, no local fallback
		pl.choice.Model = ""
		pl.limits = Limits{Threads: 1, MemoryCapBytes: min(int64(ExternalOnlyCapBytes), max(choice.AvailableBytes, 128<<20)), ReadyTimeout: ReadyTimeout}
	default:
		return pl, cerr
	}
	return pl, nil
}

// verifiedFile is a check of a file, remembered for its content (size, time).
type verifiedFile struct {
	size  int64
	mtime time.Time
	err   error
}

// verifyPlugin checks the binary's signature once per content (path, size, time).
func (r *Runtime) verifyPlugin(path string) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	r.mu.Lock()
	c, ok := r.signatures[path]
	r.mu.Unlock()
	if ok && c.size == st.Size() && c.mtime.Equal(st.ModTime()) {
		return c.err
	}
	err = r.host.VerifyPlugin(path)
	r.mu.Lock()
	r.signatures = map[string]verifiedFile{path: {size: st.Size(), mtime: st.ModTime(), err: err}}
	r.mu.Unlock()
	return err
}

// PrecheckInterval is how often an idle, enabled assistant checks that it could start: the state
// and the GUI say why not before anyone asks.
const PrecheckInterval = time.Minute

// Precheck resolves a start without starting (build, signature, licence, manifest, the data present,
// the memory): its refusal is the reason the state holds, none clears it. It runs in its own
// goroutine, never in the caller's (the monitor tick): the plugin's signature check reads its file.
func (r *Runtime) Precheck() {
	if !r.precheckMu.TryLock() {
		return
	}
	go func() {
		defer r.precheckMu.Unlock()
		s := r.host.Settings()
		r.mu.Lock()
		busy := r.running != nil || (r.proc != nil && r.proc.Alive())
		recent := time.Since(r.lastPrecheck) < PrecheckInterval
		r.mu.Unlock()
		if !s.Enabled || busy || recent || !r.Installed() {
			return
		}
		pl, err := r.plan(s, nil)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.lastPrecheck = time.Now()
		r.lastChoice, r.lastBinary = pl.choice, pl.binary
		if err != nil {
			r.lastReason, r.lastErr = err.Error(), err
		} else {
			r.lastReason, r.lastErr = "", nil
		}
	}()
}

// manifest runs the plugin's --manifest once per binary content.
func (r *Runtime) manifest(path string) (*wire.Manifest, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	c, ok := r.manifests[path]
	r.mu.Unlock()
	if ok && c.size == st.Size() && c.mtime.Equal(st.ModTime()) {
		return c.m, c.err
	}
	ctx, cancel := context.WithTimeout(context.Background(), manifestRunTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, wire.ManifestFlag) // #nosec G204 -- the verified plugin binary
	cmd.Env = append([]string{"PATH=/usr/local/bin:/usr/bin:/bin"}, testEnv...)
	out, err := cmd.Output()
	var m *wire.Manifest
	if err == nil {
		m, err = wire.ReadManifest(strings.NewReader(string(out)))
		if errors.Is(err, wire.ErrWire) {
			r.host.RefusePlugin(path, err)
		}
	} else {
		err = fmt.Errorf("plugin %s --manifest: %w", filepath.Base(path), err)
	}
	r.mu.Lock()
	r.manifests = map[string]cachedManifest{path: {size: st.Size(), mtime: st.ModTime(), m: m, err: err}}
	r.mu.Unlock()
	return m, err
}

// find looks for a plugin binary in the plugin directories.
func (r *Runtime) find(name string) string {
	for _, d := range r.host.PluginDirs() {
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

// Installed says whether any build of the plugin is delivered.
func (r *Runtime) Installed() bool {
	return r.find(PluginName) != "" || r.find(PluginName+AVXSuffix) != ""
}

// Status is the assistant's state now.
func (r *Runtime) Status() Status {
	s := r.host.Settings()
	st := Status{Enabled: s.Enabled, Installed: r.Installed(), Baseline: hostres.Baseline(), QueueSize: QueueSize,
		ReserveBytes: ReserveBytes, Writer: s.Provider, External: s.external(), Endpoint: s.Endpoint, ProviderModel: s.Model,
		KeySet: s.APIKey != ""}
	if st.Writer == "" {
		st.Writer = wire.WriterLocal
	}
	st.Binary = BinaryFor(st.Baseline)
	st.Memory = hostres.ReadMemory()
	r.mu.Lock()
	defer r.mu.Unlock()
	st.QueueLength = len(r.pending)
	st.Busy = r.running != nil
	st.Reason = r.lastReason
	st.LastExit = r.lastExit
	st.ProviderFailing = r.providerErr
	st.Refused = r.recentRefusalsLocked(time.Now())
	st.DataDir = r.host.DataDir()
	if c := r.lastChoice; c.Model != "" {
		st.Variant, st.Model = strings.TrimSuffix(c.Model, wire.ModelExtension), c.Model
	}
	st.NeedBytes = r.lastChoice.NeedBytes
	if p := r.proc; p != nil && p.Alive() {
		st.Running = true
		st.RSSBytes, st.PeakRSSBytes = p.RSS()
		st.CapBytes = r.procCap
		st.Started = p.Started()
		st.Engine = r.engine
		if rd := p.Ready(); rd.Variant != "" {
			st.Variant = strings.TrimSuffix(rd.Variant, wire.ModelExtension)
		}
	}
	switch {
	case !st.Enabled:
		st.Reason = ErrDisabled.Error()
	case !st.Installed:
		st.Reason = ErrNotInstalled.Error()
	}
	st.Available = st.Enabled && st.Installed && st.Reason == ""
	return st
}

// recentRefusalsLocked counts the refusals of the window.
func (r *Runtime) recentRefusalsLocked(now time.Time) int {
	n := 0
	for _, t := range r.refusals {
		if now.Sub(t) <= RefusalWindow {
			n++
		}
	}
	return n
}

// CannotAnswer is why an enabled, installed assistant cannot answer, nil when it can (the state
// GWARN034 of the instance; the plugin absent is no state: a free instance shows nothing).
func (r *Runtime) CannotAnswer() error {
	st := r.Status()
	if !st.Enabled || !st.Installed || st.Reason == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lastErr != nil {
		return r.lastErr
	}
	return errors.New(st.Reason)
}

// SustainedRefusals is the number of refusals of the window when they span refusalMinutes distinct
// minutes or more and the queue has not drained since; 0 otherwise. A drained queue forgets them.
func (r *Runtime) SustainedRefusals() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if len(r.pending) == 0 && r.running == nil {
		r.refusals = nil
		return 0
	}
	minutes := map[int64]bool{}
	n := 0
	for _, t := range r.refusals {
		if now.Sub(t) <= RefusalWindow {
			minutes[t.Unix()/60] = true
			n++
		}
	}
	if len(minutes) >= refusalMinutes {
		return n
	}
	return 0
}

// ProviderFailing is the external provider's last failure while the local model answers for it,
// "" once a provider answer succeeds.
func (r *Runtime) ProviderFailing() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.providerErr
}

// Reset forgets the last refusal of a start (a setting changed, a plugin delivered): the next
// question and the next precheck try again.
func (r *Runtime) Reset() {
	r.mu.Lock()
	r.lastReason, r.lastErr = "", nil
	r.lastPrecheck = time.Time{}
	r.mu.Unlock()
}

// Restart stops the plugin process (a setting changed): the next question starts a fresh one.
func (r *Runtime) Restart() {
	r.mu.Lock()
	p := r.proc
	r.proc = nil
	r.lastReason, r.lastErr = "", nil
	r.lastPrecheck = time.Time{}
	r.mu.Unlock()
	if p != nil {
		go p.Stop()
	}
}
