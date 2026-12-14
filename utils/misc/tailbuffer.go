package misc

// DefaultTailSize is the number of bytes a TailBuffer keeps when its size is not set: the size of
// a log line (DefaultMaxLineLength), enough for the end of a command's standard error (#2542).
const DefaultTailSize = 64 * 1024

// MaxTailSize is the most a TailBuffer keeps, whatever size it is asked for.
const MaxTailSize = 1 << 20

// TailBuffer keeps the last bytes written to it, at most its size: the diagnostic end of a
// command's output, bounded whatever the command prints (F4, T18: there is no unbounded mode).
// Write always takes all of p and returns len(p), nil, so a copy from a child's pipe into it never
// stops early and the child is never left blocked. It never holds more than its size: once full,
// it is a ring of exactly that size. Not safe for concurrent writes (exec writes from one goroutine
// per stream; read it after the command has returned).
type TailBuffer struct {
	max   int
	buf   []byte // the bytes kept; a ring of len max once full
	start int    // when full: index of the oldest byte
	total int64  // bytes written
}

// NewTailBuffer returns a TailBuffer keeping the last size bytes: DefaultTailSize when size <= 0,
// MaxTailSize when size is larger.
func NewTailBuffer(size int) *TailBuffer {
	if size <= 0 {
		size = DefaultTailSize
	}
	if size > MaxTailSize {
		size = MaxTailSize
	}
	return &TailBuffer{max: size}
}

// Write implements io.Writer: it keeps the last bytes of p and never fails.
func (t *TailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	t.total += int64(n)
	switch {
	case n == 0:
	case n >= t.max: // p alone fills the buffer: keep its end
		t.full()
		copy(t.buf, p[n-t.max:])
		t.start = 0
	case len(t.buf) < t.max && len(t.buf)+n <= t.max: // still filling
		if len(t.buf)+n > cap(t.buf) {
			c := 2 * cap(t.buf)
			if c < len(t.buf)+n {
				c = len(t.buf) + n
			}
			if c < 512 {
				c = 512
			}
			if c > t.max {
				c = t.max
			}
			nb := make([]byte, len(t.buf), c)
			copy(nb, t.buf)
			t.buf = nb
		}
		t.buf = append(t.buf, p...)
	case len(t.buf) < t.max: // the write fills it: becomes a ring of the last max bytes
		keep := t.max - n
		nb := make([]byte, t.max)
		copy(nb, t.buf[len(t.buf)-keep:])
		copy(nb[keep:], p)
		t.buf, t.start = nb, 0
	default: // full: overwrite the oldest bytes
		for len(p) > 0 {
			k := copy(t.buf[t.start:], p)
			p = p[k:]
			t.start = (t.start + k) % t.max
		}
	}
	return n, nil
}

// full makes buf a ring of exactly max bytes.
func (t *TailBuffer) full() {
	if cap(t.buf) >= t.max {
		t.buf = t.buf[:t.max]
		return
	}
	t.buf = make([]byte, t.max)
}

// Bytes returns a copy of the bytes kept, oldest first (at most the buffer's size).
func (t *TailBuffer) Bytes() []byte {
	if len(t.buf) < t.max {
		return append([]byte(nil), t.buf...)
	}
	out := make([]byte, 0, t.max)
	out = append(out, t.buf[t.start:]...)
	return append(out, t.buf[:t.start]...)
}

// Size is the most the buffer keeps.
func (t *TailBuffer) Size() int { return t.max }

// Total is the number of bytes written.
func (t *TailBuffer) Total() int64 { return t.total }

// Dropped is the number of bytes written and not kept.
func (t *TailBuffer) Dropped() int64 { return t.total - int64(len(t.buf)) }
