package misc

import (
	"bytes"
	"io"
)

// DefaultMaxLineLength is the longest line a LineWriter hands on when its Max is not set:
// what bufio.Scanner allowed by default, so a log line keeps the size it always had.
const DefaultMaxLineLength = 64 * 1024

// LineWriter splits what is written to it into lines and hands each one to Fn, without the
// "token too long" stop of a bufio.Scanner (#2537). A line longer than Max is cut at Max, Fn
// gets it with truncated set, and the rest of that line is read and dropped: memory stays
// bounded whatever the writer sends, and the writer is never left blocked on a full pipe.
//
// Use it as exec.Cmd.Stdout / Stderr (the exec package drains the pipe into it until EOF), or
// through ReadLines for an io.Reader. Write never returns an error, so a copy into it always
// reads its source to the end. Call Flush once the source is done, for a last line without a
// newline. A LineWriter is not safe for concurrent writes (exec uses one goroutine per writer).
type LineWriter struct {
	Fn  func(line string, truncated bool)
	Max int

	buf  []byte
	over bool
}

func (w *LineWriter) max() int {
	if w.Max <= 0 {
		return DefaultMaxLineLength
	}
	return w.Max
}

// Write implements io.Writer: it always consumes all of p and returns len(p), nil.
func (w *LineWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		chunk := p
		if i >= 0 {
			chunk = p[:i]
		}
		if !w.over {
			room := w.max() - len(w.buf)
			if len(chunk) > room {
				w.buf = append(w.buf, chunk[:room]...)
				w.over = true
			} else {
				w.buf = append(w.buf, chunk...)
			}
		}
		if i < 0 {
			break
		}
		w.emit()
		p = p[i+1:]
	}
	return n, nil
}

// Flush hands on a last line that had no newline.
func (w *LineWriter) Flush() {
	if len(w.buf) > 0 || w.over {
		w.emit()
	}
}

func (w *LineWriter) emit() {
	line := bytes.TrimSuffix(w.buf, []byte{'\r'})
	if w.Fn != nil {
		w.Fn(string(line), w.over)
	}
	// A cut line grew the buffer up to Max: do not keep that array for the lines after it.
	if cap(w.buf) > 64*1024 {
		w.buf = nil
	} else {
		w.buf = w.buf[:0]
	}
	w.over = false
}

// ReadLines reads r to EOF and hands each line to fn (cut at max bytes, truncated set, max <= 0
// = DefaultMaxLineLength). It always reads r to its end, whatever the line lengths: a child
// process writing into r is never left blocked on a pipe nobody reads (#2537). It returns the
// read error, nil at EOF.
func ReadLines(r io.Reader, max int, fn func(line string, truncated bool)) error {
	w := &LineWriter{Fn: fn, Max: max}
	_, err := io.Copy(w, r)
	w.Flush()
	if err != nil {
		// The source failed: drop what is left so a writer on the other end is not blocked.
		io.Copy(io.Discard, r)
	}
	return err
}
