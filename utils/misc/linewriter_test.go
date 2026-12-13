package misc

import (
	"io"
	"strings"
	"testing"
	"time"
)

type gotLine struct {
	line      string
	truncated bool
}

func collect(max int, input string) []gotLine {
	var got []gotLine
	ReadLines(strings.NewReader(input), max, func(l string, tr bool) { got = append(got, gotLine{l, tr}) })
	return got
}

func TestLineWriterLongLineWhole(t *testing.T) {
	long := strings.Repeat("x", 300*1024) // over bufio.Scanner's 64 KB default (#2537)
	got := collect(1<<20, "a\n"+long+"\nb\r\nlast")
	if len(got) != 4 || got[0].line != "a" || got[1].line != long || got[1].truncated || got[2].line != "b" || got[3].line != "last" {
		t.Fatalf("unexpected lines: %d", len(got))
	}
}

func TestLineWriterCutsAndGoesOn(t *testing.T) {
	long := strings.Repeat("y", 200*1024)
	got := collect(0, long+"\nnext\n")
	if len(got) != 2 {
		t.Fatalf("got %d lines", len(got))
	}
	if !got[0].truncated || len(got[0].line) != DefaultMaxLineLength {
		t.Fatalf("long line: truncated=%v len=%d", got[0].truncated, len(got[0].line))
	}
	if got[1].line != "next" || got[1].truncated {
		t.Fatalf("line after the cut one: %+v", got[1])
	}
}

func TestLineWriterSplitWrites(t *testing.T) {
	var got []string
	w := &LineWriter{Max: 4, Fn: func(l string, _ bool) { got = append(got, l) }}
	for _, p := range []string{"ab", "cdef", "g\nh", "i\n", "\n"} {
		if n, err := w.Write([]byte(p)); n != len(p) || err != nil {
			t.Fatalf("write %q: %d %v", p, n, err)
		}
	}
	w.Flush()
	want := []string{"abcd", "hi", ""}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q want %q", got, want)
	}
}

// TestReadLinesNeverBlocksTheWriter: the writer of a pipe (a child process) ends whatever it
// writes; a bufio.Scanner stopped at the first line over 64 KB and left it blocked (#2537).
func TestReadLinesNeverBlocksTheWriter(t *testing.T) {
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		pw.Write([]byte(strings.Repeat("z", 1<<20) + "\n"))
		pw.Write([]byte("tail\n"))
		pw.Close()
	}()
	go ReadLines(pr, 0, func(string, bool) {})
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the writer is blocked: the reader stopped reading")
	}
}
