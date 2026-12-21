// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package assistantplugin

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signal18/replication-manager/cluster/assistantplugin/wire"
	"github.com/signal18/replication-manager/utils/hostres"
)

// The test binary is also the fake plugin: run with VIGIE_FAKE_PLUGIN set, it answers the frames
// (or its manifest) as assistantplugin-rag would, and misbehaves on purpose for some questions:
// "slow" never answers, "eat" allocates memory until it is killed, "last words" answers and exits
// at once, "noisy" writes 200 KB of stderr (a line far over the bound first) before it answers,
// "flood" answers, then writes 300 late progress frames and exits.
func TestMain(m *testing.M) {
	if os.Getenv("VIGIE_FAKE_PLUGIN") != "" {
		fakePlugin()
		return
	}
	os.Exit(m.Run())
}

func fakePlugin() {
	if len(os.Args) > 1 && os.Args[1] == wire.ManifestFlag {
		b, _ := os.ReadFile(os.Getenv("VIGIE_FAKE_MANIFEST"))
		os.Stdout.Write(b)
		return
	}
	r := wire.NewReader(os.Stdin)
	var mem [][]byte
	for {
		f, err := wire.ReadFrame(r)
		if err != nil {
			return
		}
		switch f.Type {
		case wire.FrameInit:
			wire.WriteFrame(os.Stdout, wire.Frame{Type: wire.FrameReady, Ready: &wire.Ready{Wire: f.Init.Wire, Writer: f.Init.Writer,
				Variant: f.Init.Variant, Engine: "fake", IndexChunks: 3}})
		case wire.FrameAsk:
			switch f.Ask.Question {
			case "slow":
				continue // never answers, ignores the cancel
			case "noisy":
				os.Stderr.WriteString(strings.Repeat("x", 64<<10) + "\n")
				for i := 0; i < 2000; i++ {
					os.Stderr.WriteString("a plugin line of about one hundred bytes, written to stderr again and again, never read by anyone\n")
				}
			case "eat":
				for i := 0; i < 64; i++ {
					b := make([]byte, 16<<20)
					for j := range b {
						b[j] = byte(j)
					}
					mem = append(mem, b)
					time.Sleep(50 * time.Millisecond)
				}
			}
			wire.WriteFrame(os.Stdout, wire.Frame{Type: wire.FrameProgress, Progress: &wire.Progress{ID: f.Ask.ID, Phase: wire.PhaseDecode, Tokens: 3}})
			var actions []wire.Action
			if f.Ask.Question == "actions" {
				// the offered call, a forged one, a location on a page of the ask and one on another
				actions = append(actions, f.Ask.Actions...)
				actions = append(actions, wire.Action{Kind: wire.ActionCall, Name: "server-start-slave", Target: "db1:3306", Method: "POST", Path: "/api/clusters/c1/actions/failover"},
					fakeOpen(wire.PageSetup), fakeOpen(wire.PageGlobalSetup))
			}
			text := "echo: " + f.Ask.Question
			if strings.HasPrefix(f.Ask.Question, "refuse") {
				text = wire.Refusal
			}
			if f.Ask.Question == "partly" {
				text = "I don't know the exact value, but failover-limit bounds the failovers."
			}
			wire.WriteFrame(os.Stdout, wire.Frame{Type: wire.FrameAnswer, Answer: &wire.Answer{ID: f.Ask.ID, Text: text,
				Writer: wire.WriterLocal, Sources: []wire.Source{{Kind: "state", Ref: "WARN0084"}}, Actions: actions}})
			if f.Ask.Question == "last words" {
				os.Exit(0)
			}
			if f.Ask.Question == "flood" {
				for i := 0; i < 300; i++ {
					wire.WriteFrame(os.Stdout, wire.Frame{Type: wire.FrameProgress, Progress: &wire.Progress{ID: f.Ask.ID, Phase: wire.PhaseDecode, Tokens: i}})
				}
				os.Exit(0)
			}
		}
	}
}

type fakeHost struct {
	mu       sync.Mutex
	settings Settings
	dirs     []string
	data     string
	refused  []string
	licence  error
	logs     []string
}

func (h *fakeHost) Settings() Settings             { h.mu.Lock(); defer h.mu.Unlock(); return h.settings }
func (h *fakeHost) PluginDirs() []string           { return h.dirs }
func (h *fakeHost) VerifyPlugin(path string) error { return nil }
func (h *fakeHost) RefusePlugin(path string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.refused = append(h.refused, err.Error())
}
func (h *fakeHost) Licensed() error { return h.licence }
func (h *fakeHost) DataDir() string { return h.data }
func (h *fakeHost) Prepare(q *Request) (wire.Ask, error) {
	ask := wire.Ask{Live: &wire.Live{Topology: "master-slave"}, Pages: []string{wire.PageSetup},
		Actions: []wire.Action{{Kind: wire.ActionCall, Name: "server-start-slave", Label: "Start the replication of db1:3306", Target: "db1:3306",
			Method: "POST", Path: "/api/clusters/" + q.Cluster + "/servers/1/actions/start-slave"}}}
	if q.Question == "noted" {
		ask.Notes = []string{"Create app abandoned."}
	}
	return ask, nil
}

// fakeOpen is the location of failover-limit on a page.
func fakeOpen(page string) wire.Action {
	return wire.Action{Kind: wire.ActionOpen, Name: "open-setting", Label: "Open Failover Limit", Target: "failover-limit",
		Open: &wire.Location{Setting: "failover-limit", Page: page, Tabs: []string{"Setup", "High Availability", "Failover"}, Section: "isRepFailOverOpen", Label: "Failover Limit"}}
}
func (h *fakeHost) Logf(level int, format string, args ...any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.logs = append(h.logs, fmt.Sprintf(format, args...))
}

// setup installs the fake plugin under both build names, the data as git delivers it (the index and
// one model file), and the manifest the fake prints (wireVersion of the manifest: wireOverride when
// not 0; the memory the plugin needs beyond the model file: overhead).
func setup(t *testing.T, wireOverride int, overhead int64) *fakeHost {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("process tests run on unix")
	}
	d := t.TempDir()
	plugins, data := filepath.Join(d, "plugins"), filepath.Join(d, "data")
	os.MkdirAll(plugins, 0o755)
	os.MkdirAll(data, 0o755)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{PluginName, PluginName + AVXSuffix} {
		if err := os.Symlink(exe, filepath.Join(plugins, n)); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(data, wire.IndexFile), []byte("index"), 0o644)
	os.WriteFile(filepath.Join(data, "model-q4_k_m.gguf"), []byte("model q4"), 0o644)
	m := wire.Manifest{WireVersion: wire.WireVersion, Name: PluginName, Tier: "enterprise", Build: "avx2", Engine: "fake",
		ModelOverheadBytes: overhead, IndexFormat: 1}
	if wireOverride != 0 {
		m.WireVersion = wireOverride
	}
	b, _ := json.Marshal(m)
	mp := filepath.Join(d, "manifest.json")
	os.WriteFile(mp, b, 0o644)
	testEnv = []string{"VIGIE_FAKE_PLUGIN=1", "VIGIE_FAKE_MANIFEST=" + mp}
	t.Cleanup(func() { testEnv = nil })
	return &fakeHost{settings: Settings{Enabled: true, Provider: wire.WriterLocal}, dirs: []string{plugins}, data: data}
}

// wait polls a request until it is done.
func wait(t *testing.T, rt *Runtime, user, id string, d time.Duration) Request {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		q, err := rt.Get(user, id)
		if err != nil {
			t.Fatal(err)
		}
		if q.Phase == wire.PhaseDone {
			return q
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("request %s not done in %s", id, d)
	return Request{}
}

func TestAskRoundTrip(t *testing.T) {
	h := setup(t, 0, 1<<20)
	rt := New(h)
	defer rt.Close()
	q, err := rt.Ask("alice", "c1", "What does WARN0084 mean?", nil)
	if err != nil || q.Phase != wire.PhaseQueued || q.Position != 1 {
		t.Fatalf("%+v %v", q, err)
	}
	done := wait(t, rt, "alice", q.ID, 20*time.Second)
	if done.Error != "" || done.Answer == nil || done.Answer.Text != "echo: What does WARN0084 mean?" || len(done.Answer.Sources) != 1 {
		t.Fatalf("%+v", done)
	}
	if _, err := rt.Get("bob", q.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("another user must not read the answer")
	}
	st := rt.Status()
	if !st.Installed || !st.Running || !st.Available || st.Variant != "model-q4_k_m" || st.Model != "model-q4_k_m.gguf" {
		t.Fatalf("%+v", st)
	}
}

// fallbackHost is a request's host giving the program's answer in place of a refusal; calls counts
// the times it was asked for it.
type fallbackHost struct {
	text  string
	calls *atomic.Int32
}

func (f fallbackHost) Fallback() (wire.Answer, bool) {
	f.calls.Add(1)
	return wire.Answer{Text: f.text, Actions: []wire.Action{{Kind: wire.ActionReply, Name: "reply", Label: "help", Target: "help"}}}, true
}

// TestFallbackReplacesRefusal: a refusal of the plugin (its whole text is the model's refusal) is
// replaced by the program's answer the request's host gives (a question that is not a precise one),
// which is asked for only then; an answer, even one that begins with "I don't know" and goes on, is
// never replaced; a host without one keeps the refusal.
func TestFallbackReplacesRefusal(t *testing.T) {
	h := setup(t, 0, 1<<20)
	rt := New(h)
	defer rt.Close()
	calls := &atomic.Int32{}
	host := fallbackHost{"What I can do for you here", calls}
	q, _ := rt.Ask("alice", "c1", "refuse me", host)
	done := wait(t, rt, "alice", q.ID, 20*time.Second)
	if done.Answer == nil || done.Answer.Text != "What I can do for you here" || done.Answer.Writer != wire.WriterProgram ||
		len(done.Answer.Sources) != 0 || len(done.Answer.Actions) != 1 || calls.Load() != 1 {
		t.Fatalf("%+v", done.Answer)
	}
	for _, question := range []string{"answer me", "partly"} {
		q, _ = rt.Ask("alice", "c1", question, host)
		if done := wait(t, rt, "alice", q.ID, 20*time.Second); done.Answer == nil || done.Answer.Text == "What I can do for you here" {
			t.Fatalf("%s: an answer is kept: %+v", question, done.Answer)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("the fallback is read for a refusal only: %d", calls.Load())
	}
	q, _ = rt.Ask("alice", "c1", "refuse again", nil)
	if done := wait(t, rt, "alice", q.ID, 20*time.Second); done.Answer == nil || !Refused(*done.Answer) {
		t.Fatalf("no fallback, the refusal stays: %+v", done.Answer)
	}
	if !Refused(wire.Answer{Gated: true, Text: "I don't know: the documentation does not cover waf."}) || Refused(wire.Answer{Text: "I don't know the exact value, but 3."}) {
		t.Fatal("a refusal: the gate's, or the model's whole text")
	}
}

// TestAskNotes: the program's notes of an ask reach the answer, whatever the plugin wrote.
func TestAskNotes(t *testing.T) {
	h := setup(t, 0, 1<<20)
	rt := New(h)
	defer rt.Close()
	q, err := rt.Ask("alice", "c1", "noted", nil)
	if err != nil {
		t.Fatal(err)
	}
	done := wait(t, rt, "alice", q.ID, 20*time.Second)
	if done.Answer == nil || !slices.Contains(done.Answer.Notes, "Create app abandoned.") {
		t.Fatalf("%+v", done.Answer)
	}
}

// TestActionsKeptOffered: of the actions a plugin's answer offers, the runtime keeps the API call the
// ask offered (its own copy) and the location on a page of the ask; a forged call (another path)
// and a location on a page the user may not open are dropped.
func TestActionsKeptOffered(t *testing.T) {
	h := setup(t, 0, 1<<20)
	rt := New(h)
	defer rt.Close()
	q, err := rt.Ask("alice", "c1", "actions", nil)
	if err != nil {
		t.Fatal(err)
	}
	done := wait(t, rt, "alice", q.ID, 20*time.Second)
	if done.Answer == nil || len(done.Answer.Actions) != 2 {
		t.Fatalf("%+v", done.Answer)
	}
	call, open := done.Answer.Actions[0], done.Answer.Actions[1]
	if call.Kind != wire.ActionCall || call.Path != "/api/clusters/c1/servers/1/actions/start-slave" || call.Label != "Start the replication of db1:3306" {
		t.Fatalf("the offered call: %+v", call)
	}
	if open.Kind != wire.ActionOpen || open.Open == nil || open.Open.Page != wire.PageSetup {
		t.Fatalf("the location on the ask's page: %+v", open)
	}
}

// TestKeepOffered: the checks one by one.
func TestKeepOffered(t *testing.T) {
	ask := wire.Ask{Pages: []string{wire.PageSetup}, Actions: []wire.Action{{Kind: wire.ActionCall, Name: "n", Target: "t", Method: "POST", Path: "/p", Label: "core's"}}}
	bad := fakeOpen(wire.PageSetup)
	bad.Target = "another-setting"
	long := fakeOpen(wire.PageSetup)
	long.Open.Label = strings.Repeat("x", 300)
	many := []wire.Action{
		{Kind: wire.ActionCall, Name: "n", Target: "t", Method: "POST", Path: "/p", Label: "the plugin's"},
		{Kind: wire.ActionCall, Name: "n", Target: "t", Method: "POST", Path: "/other"},
		{Kind: "exec", Name: "n", Target: "t"},
		bad, long, fakeOpen(wire.PageMaintenance),
		fakeOpen(wire.PageSetup), fakeOpen(wire.PageSetup), fakeOpen(wire.PageSetup), fakeOpen(wire.PageSetup),
	}
	got := KeepOffered(many, ask)
	if len(got) != 2 || got[0].Label != "core's" {
		t.Fatalf("each kept once: %d kept: %+v", len(got), got)
	}
	var four []wire.Action
	for _, k := range []string{"a-1", "b-2", "c-3", "d-4", "e-5"} {
		o := fakeOpen(wire.PageSetup)
		o.Target, o.Open.Setting = k, k
		four = append(four, o)
	}
	if got := KeepOffered(four, ask); len(got) != MaxActions {
		t.Fatalf("bounded: %d", len(got))
	}
	for _, a := range got[1:] {
		if a.Kind != wire.ActionOpen || a.Target != "failover-limit" || len(a.Open.Label) > maxLocationText {
			t.Fatalf("%+v", a)
		}
	}
	// a run the ask offered: kept as the ask's own copy, its tool call whole even when the plugin's
	// copy lost it (a plugin built before the field); one the ask did not offer: dropped
	run := wire.Action{Kind: wire.ActionRun, Name: "cluster-start", Target: "c1",
		Run: &wire.RunAction{Tool: "cluster-start", Arguments: map[string]string{"cluster_name": "c1"}}}
	runAsk := wire.Ask{Actions: []wire.Action{run}}
	got = KeepOffered([]wire.Action{{Kind: wire.ActionRun, Name: "cluster-start", Target: "c1"},
		{Kind: wire.ActionRun, Name: "cluster-failover", Target: "c1"}}, runAsk)
	if len(got) != 1 || got[0].Run == nil || got[0].Run.Arguments["cluster_name"] != "c1" {
		t.Fatalf("the offered run, whole: %+v", got)
	}
}

// TestAnswered: an answer of the program (which cluster) is a done request its user reads, and
// only its user; a flow is kept only when the ask offered it.
func TestAnswered(t *testing.T) {
	h := setup(t, 0, 1<<20)
	rt := New(h)
	defer rt.Close()
	q, err := rt.Answered("alice", "", "Why is dev red?", wire.Answer{Text: "Which cluster do you mean: dev3, dev4?"})
	if err != nil || q.Phase != wire.PhaseDone || q.Answer == nil || q.Answer.Writer != wire.WriterProgram || q.Answer.ID != q.ID {
		t.Fatalf("%+v %v", q, err)
	}
	if got, err := rt.Get("alice", q.ID); err != nil || got.Answer.Text != "Which cluster do you mean: dev3, dev4?" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := rt.Get("bob", q.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("another user must not read it")
	}
	flow := wire.Action{Kind: wire.ActionFlow, Name: wire.FlowCreateCluster, Label: "Create a cluster"}
	if got := KeepOffered([]wire.Action{flow}, wire.Ask{Actions: []wire.Action{flow}}); len(got) != 1 {
		t.Fatalf("an offered flow is kept: %+v", got)
	}
	if got := KeepOffered([]wire.Action{flow}, wire.Ask{}); len(got) != 0 {
		t.Fatalf("a flow not offered is dropped: %+v", got)
	}
}

// TestAnswerThenExit: a plugin that writes its answer and exits at once: the answer is read, never
// "the assistant process ended" (the pipes are read to their end before Wait closes them), and the
// next question starts a fresh process. A plugin that floods its stderr (a line far over the bound
// first) never blocks: it answers.
func TestAnswerThenExit(t *testing.T) {
	h := setup(t, 0, 1<<20)
	rt := New(h)
	defer rt.Close()
	for i := 0; i < 5; i++ {
		q, err := rt.Ask("alice", "c1", "last words", nil)
		if err != nil {
			t.Fatal(err)
		}
		done := wait(t, rt, "alice", q.ID, 20*time.Second)
		if done.Error != "" || done.Answer == nil || done.Answer.Text != "echo: last words" {
			t.Fatalf("run %d: %+v", i, done)
		}
	}
	q, err := rt.Ask("alice", "c1", "noisy", nil)
	if err != nil {
		t.Fatal(err)
	}
	if done := wait(t, rt, "alice", q.ID, 20*time.Second); done.Error != "" || done.Answer == nil {
		t.Fatalf("a plugin flooding its stderr: %+v", done)
	}
	// late frames that nobody reads (more than the channel holds) and an exit: the exit is seen,
	// the next question gets a fresh process and its answer
	for _, question := range []string{"flood", "after the flood"} {
		q, err := rt.Ask("alice", "c1", question, nil)
		if err != nil {
			t.Fatal(err)
		}
		if done := wait(t, rt, "alice", q.ID, 20*time.Second); done.Error != "" || done.Answer == nil || done.Answer.Text != "echo: "+question {
			t.Fatalf("%q: %+v", question, done)
		}
	}
}

// TestQueueBounded: QueueSize waiting, the next refused (counted), the queue order kept.
func TestQueueBounded(t *testing.T) {
	h := setup(t, 0, 1<<20)
	rt := New(h)
	defer rt.Close()
	// the first question holds the worker
	first, _ := rt.Ask("alice", "c1", "slow", nil)
	for i := 0; i < 400; i++ {
		if q, _ := rt.Get("alice", first.ID); q.Phase != wire.PhaseQueued {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	var ids []string
	for i := 0; i < QueueSize; i++ {
		q, err := rt.Ask("alice", "c1", fmt.Sprintf("q%d", i), nil)
		if err != nil {
			t.Fatalf("question %d refused: %v", i, err)
		}
		if q.Position != i+1 {
			t.Fatalf("position %d, want %d", q.Position, i+1)
		}
		ids = append(ids, q.ID)
	}
	if _, err := rt.Ask("alice", "c1", "one more", nil); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("want ErrQueueFull, got %v", err)
	}
	if st := rt.Status(); st.Refused != 1 || st.QueueLength != QueueSize || !st.Busy {
		t.Fatalf("%+v", st)
	}
	// a queued question cancelled leaves the queue
	if err := rt.Cancel("alice", ids[0]); err != nil {
		t.Fatal(err)
	}
	if q, _ := rt.Get("alice", ids[1]); q.Position != 1 {
		t.Fatalf("after a cancel the next is first: %+v", q)
	}
	cancelGrace = 300 * time.Millisecond
	defer func() { cancelGrace = 5 * time.Second }()
	rt.Cancel("alice", first.ID)
	done := wait(t, rt, "alice", first.ID, 10*time.Second)
	if done.Error != ErrCancelled.Error() {
		t.Fatalf("the running question cancelled: %+v", done)
	}
}

// TestCancelKillsAStuckPlugin: a plugin that ignores the cancel is killed after the grace, and the
// next question starts a fresh process.
func TestCancelKillsAStuckPlugin(t *testing.T) {
	h := setup(t, 0, 1<<20)
	rt := New(h)
	defer rt.Close()
	cancelGrace = 300 * time.Millisecond
	defer func() { cancelGrace = 5 * time.Second }()
	q, _ := rt.Ask("alice", "c1", "slow", nil)
	var p *Process
	for i := 0; i < 400 && p == nil; i++ {
		time.Sleep(50 * time.Millisecond)
		rt.mu.Lock()
		if rq, ok := rt.byID[q.ID]; ok && rq.Phase == wire.PhaseRetrieval {
			p = rt.proc
		}
		rt.mu.Unlock()
	}
	if p == nil {
		t.Fatal("no process")
	}
	rt.Cancel("alice", q.ID)
	wait(t, rt, "alice", q.ID, 10*time.Second)
	if p.Alive() || !strings.Contains(p.ExitReason(), "killed by replication-manager: cancelled") {
		t.Fatalf("the stuck plugin must be killed: %s", p.ExitReason())
	}
	q2, _ := rt.Ask("alice", "c1", "again", nil)
	if done := wait(t, rt, "alice", q2.ID, 20*time.Second); done.Error != "" || done.Answer == nil {
		t.Fatalf("a fresh process answers: %+v", done)
	}
}

// TestMemoryCapKills: a plugin over its memory cap is killed, the question fails with the reason,
// and replication-manager (this test) goes on.
func TestMemoryCapKills(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("VmRSS is read on linux")
	}
	h := setup(t, 0, 1<<20)
	saved := testEnv
	testEnv = append(saved, "GOGC=off")
	p, err := StartProcess(filepath.Join(h.dirs[0], PluginName), wire.Init{Wire: wire.WireVersion, DataDir: h.data, Writer: wire.WriterLocal},
		Limits{Threads: 1, MemoryCapBytes: 200 << 20, ReadyTimeout: 20 * time.Second}, h.Logf)
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Ask(t.Context(), wire.Ask{ID: "x", Question: "eat"}, nil)
	if err == nil || !strings.Contains(err.Error(), "over the cap") {
		t.Fatalf("want a kill over the cap, got %v (%s)", err, p.ExitReason())
	}
	// killed by the core before any frame of the question: never asked again to a fresh process
	if errors.Is(err, ErrEndedUnread) {
		t.Fatalf("a process the cap killed must not make the question asked again: %v", err)
	}
	if _, peak := p.RSS(); peak < 200<<20 {
		t.Fatalf("peak %d", peak)
	}
}

// TestWireRefused: a plugin whose manifest speaks another wire is refused, the refusal names both
// versions and is recorded as a plugin refusal (WARN0206).
func TestWireRefused(t *testing.T) {
	h := setup(t, wire.WireVersion+1, 1<<20)
	rt := New(h)
	defer rt.Close()
	q, _ := rt.Ask("alice", "c1", "hello", nil)
	done := wait(t, rt, "alice", q.ID, 20*time.Second)
	want := fmt.Sprintf("speaks assistant wire %d, replication-manager speaks assistant wire %d", wire.WireVersion+1, wire.WireVersion)
	if !strings.Contains(done.Error, want) {
		t.Fatalf("the refusal must name both versions: %q", done.Error)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.refused) == 0 || !strings.Contains(h.refused[0], want) {
		t.Fatalf("the refusal must be recorded as a plugin refusal: %v", h.refused)
	}
}

// TestVariantByMemory: the fastest variant that fits the memory less the reserve, then the next;
// none: the reason names the need and the memory available.
func TestModelByMemory(t *testing.T) {
	// the model of the data directory runs when its file plus the plugin's overhead fits the memory
	// available less the reserve, else a state that says what it needs and what is available
	mem := func(avail int64) hostres.Memory {
		return hostres.Memory{LimitBytes: 4 << 30, UsedBytes: 4<<30 - avail, AvailableBytes: avail, Source: "cgroup v2"}
	}
	const size, overhead = 380 << 20, 220 << 20
	for _, c := range []struct {
		avail int64
		runs  bool
	}{
		{8 << 30, true},
		{ReserveBytes + 600<<20, true},  // just enough, the reserve kept
		{ReserveBytes + 400<<20, false}, // a cgroup limit too low: a state, nothing started
	} {
		got, err := ChooseModel("m-q4_k_m.gguf", size, overhead, mem(c.avail))
		if (got.Model != "") != c.runs || got.NeedBytes != size+overhead {
			t.Fatalf("available %s: %+v (%v)", MB(c.avail), got, err)
		}
		if !c.runs && (!errors.Is(err, ErrNoVariant) || !strings.Contains(err.Error(), "local model (m-q4_k_m): it needs 600 MB, 400 MB available")) {
			t.Fatalf("the refusal names the need and the memory: %v", err)
		}
	}
}

// TestFindData: the data as git delivers it, nothing read: the index under its name and one model;
// a missing index, no model or several say so.
func TestFindData(t *testing.T) {
	d := t.TempDir()
	if _, _, err := FindData(d); !errors.Is(err, ErrNoData) || !strings.Contains(err.Error(), wire.IndexFile) {
		t.Fatalf("no index: %v", err)
	}
	os.WriteFile(filepath.Join(d, wire.IndexFile), []byte("i"), 0o644)
	if _, _, err := FindData(d); !errors.Is(err, ErrNoData) || !strings.Contains(err.Error(), "no model") {
		t.Fatalf("no model: %v", err)
	}
	os.WriteFile(filepath.Join(d, "a.gguf"), []byte("model"), 0o644)
	os.WriteFile(filepath.Join(d, ".hidden.gguf"), []byte("x"), 0o644)
	if m, size, err := FindData(d); err != nil || m != "a.gguf" || size != 5 {
		t.Fatalf("%s %d %v", m, size, err)
	}
	os.WriteFile(filepath.Join(d, "b.gguf"), []byte("model"), 0o644)
	if _, _, err := FindData(d); !errors.Is(err, ErrNoData) || !strings.Contains(err.Error(), "2 models") {
		t.Fatalf("several models: %v", err)
	}
}

func TestBinaryFor(t *testing.T) {
	if BinaryFor(hostres.BaselineAVX2) != "assistantplugin-rag" || BinaryFor(hostres.BaselineAVX) != "assistantplugin-rag-avx" ||
		BinaryFor(hostres.BaselineARM64) != "assistantplugin-rag" || BinaryFor(hostres.BaselineNone) != "" {
		t.Fatal("build names")
	}
}

// TestNotInstalled: no plugin delivered: nothing is shown, no state (a free instance).
func TestNotInstalled(t *testing.T) {
	h := &fakeHost{settings: Settings{Enabled: true}, dirs: []string{t.TempDir()}, data: t.TempDir()}
	rt := New(h)
	defer rt.Close()
	if st := rt.Status(); st.Installed || st.Available {
		t.Fatalf("%+v", st)
	}
	if rt.CannotAnswer() != nil {
		t.Fatal("no state on an instance without the plugin")
	}
}

// TestForget: a new conversation forgets every request of its user, and only theirs.
func TestForget(t *testing.T) {
	h := setup(t, 0, 1<<20)
	rt := New(h)
	defer rt.Close()
	a1, _ := rt.Answered("alice", "", "q1", wire.Answer{Text: "a1"})
	a2, _ := rt.Answered("alice", "", "q2", wire.Answer{Text: "a2"})
	b1, _ := rt.Answered("bob", "", "q3", wire.Answer{Text: "b1"})
	if n := rt.Forget("alice"); n != 2 {
		t.Fatalf("alice's two requests forgotten, got %d", n)
	}
	for _, id := range []string{a1.ID, a2.ID} {
		if _, err := rt.Get("alice", id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s is forgotten: %v", id, err)
		}
	}
	if _, err := rt.Get("bob", b1.ID); err != nil {
		t.Fatalf("bob's request stays: %v", err)
	}
	if n := rt.Forget("alice"); n != 0 {
		t.Fatalf("nothing left: %d", n)
	}
}
