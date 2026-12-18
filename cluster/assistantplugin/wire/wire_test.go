// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package wire

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster/pluginsig"
)

func TestWireIsTheFamilyVersion(t *testing.T) {
	if WireVersion != pluginsig.AssistantWireVersion || BinaryPrefix != pluginsig.AssistantBinaryPrefix {
		t.Fatal("the wire package must speak the assistant family's version and prefix")
	}
	if f, w, err := pluginsig.FamilyOf(BinaryPrefix + "rag"); err != nil || f != pluginsig.FamilyAssistant || w != WireVersion {
		t.Fatalf("FamilyOf: %s %d %v", f, w, err)
	}
}

func TestFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	in := []Frame{
		{Type: FrameInit, Init: &Init{Wire: WireVersion, Writer: WriterLocal, Variant: "q4_k_m", APIKey: "k", Threads: 2, MaxTokens: 200}},
		{Type: FrameAsk, Ask: &Ask{ID: "a1", Question: "What does WARN0084 mean?", Cluster: "c", States: []State{{Code: "WARN0084", Severity: "WARNING", Message: "m"}},
			Live:  &Live{Topology: "master-slave", Servers: []Server{{URL: "db1:3306", State: "Slave", Replication: []Replication{{SlaveIORunning: "No", SlaveSQLRunning: "Yes"}}}}},
			Pages: []string{PageSetup}}},
		{Type: FrameAnswer, Answer: &Answer{ID: "a1", Text: "t", Sources: []Source{{Kind: "state", Ref: "WARN0084"}},
			Actions: []Action{{Kind: ActionOpen, Name: "open-setting", Target: "failover-limit", Open: &Location{Setting: "failover-limit", Page: PageSetup, Tabs: []string{"Setup"}}}}}},
	}
	for _, f := range in {
		if err := WriteFrame(&buf, f); err != nil {
			t.Fatal(err)
		}
	}
	r := NewReader(&buf)
	for i, want := range in {
		got, err := ReadFrame(r)
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("frame %d: %+v, want %+v", i, got, want)
		}
	}
	if got, _ := ReadFrame(r); got.Type != "" {
		t.Fatal("nothing after the last frame")
	}
	if _, err := ReadFrame(r); err != io.EOF {
		t.Fatalf("want EOF, got %v", err)
	}
}

// TestReadFrameBounded: a line over MaxFrameBytes is dropped whole, never buffered, and the next
// line still reads (F4).
func TestReadFrameBounded(t *testing.T) {
	long := `{"type":"answer","answer":{"id":"x","text":"` + strings.Repeat("a", MaxFrameBytes+10) + `"}}`
	var buf bytes.Buffer
	buf.WriteString(long + "\n")
	WriteFrame(&buf, Frame{Type: FrameProgress, Progress: &Progress{ID: "x", Phase: PhaseDecode}})
	r := NewReader(&buf)
	if _, err := ReadFrame(r); !errors.Is(err, ErrFrameTooLong) {
		t.Fatalf("want ErrFrameTooLong, got %v", err)
	}
	f, err := ReadFrame(r)
	if err != nil || f.Type != FrameProgress {
		t.Fatalf("the next line must read: %v %+v", err, f)
	}
	if err := WriteFrame(io.Discard, Frame{Type: FrameAnswer, Answer: &Answer{Text: strings.Repeat("b", MaxFrameBytes)}}); err == nil {
		t.Fatal("a frame over the bound must not be written")
	}
}

func TestManifestRefusesAnotherWire(t *testing.T) {
	m := Manifest{Name: "assistantplugin-rag", Build: BuildAVX2, ModelOverheadBytes: 220 << 20, IndexFormat: 1}
	var buf bytes.Buffer
	if err := WriteManifest(&buf, m); err != nil {
		t.Fatal(err)
	}
	got, err := ReadManifest(bytes.NewReader(buf.Bytes()))
	if err != nil || got.WireVersion != WireVersion {
		t.Fatalf("%v %+v", err, got)
	}
	other := strings.Replace(buf.String(), `"wireVersion":1`, `"wireVersion":99`, 1)
	if WireVersion == 99 {
		t.Skip()
	}
	_, err = ReadManifest(strings.NewReader(other))
	if !errors.Is(err, ErrWire) || !strings.Contains(err.Error(), "wire 99") || !strings.Contains(err.Error(), "replication-manager speaks assistant wire 1") {
		t.Fatalf("the refusal must name both versions: %v", err)
	}
	if got.ModelOverheadBytes != 220<<20 || got.IndexFormat != 1 {
		t.Fatalf("the plugin's needs: %+v", got)
	}
}
