// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package assistantplugin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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
			wire.WriteFrame(os.Stdout, wire.Frame{Type: wire.FrameAnswer, Answer: &wire.Answer{ID: f.Ask.ID, Text: "echo: " + f.Ask.Question,
				Writer: wire.WriterLocal, Sources: []wire.Source{{Kind: "state", Ref: "WARN0084"}}}})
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
	return wire.Ask{Live: "Cluster " + q.Cluster + ", topology master-slave.\n"}, nil
}
func (h *fakeHost) Logf(level int, format string, args ...any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.logs = append(h.logs, fmt.Sprintf(format, args...))
}

func sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// setup installs the fake plugin under both build names, an index and two model files, and the
// manifest the fake prints (wireVersion of the manifest: wireOverride when not 0).
func setup(t *testing.T, wireOverride int, rss int64) *fakeHost {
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
	index, q8, q4 := []byte("index"), []byte("model q8"), []byte("model q4")
	os.WriteFile(filepath.Join(data, "index.db"), index, 0o644)
	os.WriteFile(filepath.Join(data, "q8.gguf"), q8, 0o644)
	os.WriteFile(filepath.Join(data, "q4.gguf"), q4, 0o644)
	m := wire.Manifest{WireVersion: wire.WireVersion, Name: PluginName, Tier: "enterprise", Build: "avx2", Engine: "fake",
		Index:    wire.DataFile{File: "index.db", SHA256: sha(index), Size: int64(len(index))},
		Models:   []wire.DataFile{{File: "q8.gguf", SHA256: sha(q8), Size: int64(len(q8))}, {File: "q4.gguf", SHA256: sha(q4), Size: int64(len(q4))}},
		Variants: []wire.Variant{{Name: "q8_0", Model: "q8.gguf", RSSBytes: rss}, {Name: "q4_k_m", Model: "q4.gguf", RSSBytes: 1 << 20}}}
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
	if !st.Installed || !st.Running || !st.Available || st.Variant != "q8_0" {
		t.Fatalf("%+v", st)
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
func TestVariantByMemory(t *testing.T) {
	m := &wire.Manifest{
		Models: []wire.DataFile{{File: "q8.gguf"}, {File: "q4.gguf"}},
		Variants: []wire.Variant{
			{Name: "q8_0-repack", Model: "q8.gguf", RSSBytes: 1150 << 20},
			{Name: "q8_0", Model: "q8.gguf", RSSBytes: 660 << 20},
			{Name: "q4_k_m", Model: "q4.gguf", RSSBytes: 535 << 20}}}
	ok := func(wire.DataFile) error { return nil }
	mem := func(avail int64) hostres.Memory {
		return hostres.Memory{LimitBytes: 4 << 30, UsedBytes: 4<<30 - avail, AvailableBytes: avail, Source: "cgroup v2"}
	}
	for _, c := range []struct {
		avail int64
		want  string
	}{
		{8 << 30, "q8_0-repack"},
		{ReserveBytes + 1000<<20, "q8_0"},
		{ReserveBytes + 600<<20, "q4_k_m"}, // a cgroup limit that forces Q4
		{ReserveBytes + 400<<20, ""},
	} {
		got, err := ChooseVariant(m, mem(c.avail), ok)
		if got.Variant.Name != c.want {
			t.Fatalf("available %s: got %q (%v), want %q", MB(c.avail), got.Variant.Name, err, c.want)
		}
		if c.want == "" && (!errors.Is(err, ErrNoVariant) || !strings.Contains(err.Error(), "q4_k_m) needs 535 MB, 400 MB available")) {
			t.Fatalf("the refusal names the need and the memory: %v", err)
		}
	}
	// the Q8 model not delivered: Q4 even with all the memory
	got, _ := ChooseVariant(m, mem(8<<30), func(f wire.DataFile) error {
		if f.File == "q8.gguf" {
			return errors.New("missing")
		}
		return nil
	})
	if got.Variant.Name != "q4_k_m" {
		t.Fatalf("got %q", got.Variant.Name)
	}
}

func TestVerifier(t *testing.T) {
	d := t.TempDir()
	b := []byte("model bytes")
	os.WriteFile(filepath.Join(d, "m.gguf"), b, 0o644)
	v := NewVerifier()
	f := wire.DataFile{File: "m.gguf", SHA256: sha(b), Size: int64(len(b))}
	if err := v.Verify(d, f); err != nil {
		t.Fatal(err)
	}
	if err := v.Verify(d, wire.DataFile{File: "../m.gguf", SHA256: sha(b)}); err == nil {
		t.Fatal("a path out of the data dir must be refused")
	}
	// tampered: same size, new content and time
	time.Sleep(10 * time.Millisecond)
	os.WriteFile(filepath.Join(d, "m.gguf"), []byte("model bytez"), 0o644)
	os.Chtimes(filepath.Join(d, "m.gguf"), time.Now(), time.Now().Add(time.Second))
	if err := v.Verify(d, f); err == nil || !strings.Contains(err.Error(), "does not match the sha256") {
		t.Fatalf("a modified model must be refused: %v", err)
	}
	if err := v.Verify(d, wire.DataFile{File: "absent.gguf", SHA256: "x"}); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("%v", err)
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
