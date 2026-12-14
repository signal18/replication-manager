package misc

import (
	"bytes"
	"math/rand"
	"testing"
)

// #2542: a TailBuffer keeps exactly the last bytes written, whatever the write sizes, and never
// holds more than its size.
func TestTailBufferKeepsTheEnd(t *testing.T) {
	rng := rand.New(rand.NewSource(2542))
	for _, size := range []int{1, 7, 512, 4096, 65536} {
		for _, total := range []int{0, 1, size - 1, size, size + 1, 3*size + 5, 200000} {
			if total < 0 {
				continue
			}
			data := make([]byte, total)
			rng.Read(data)
			tb := NewTailBuffer(size)
			for off := 0; off < total; {
				n := rng.Intn(2*size+3) + 1 // writes smaller and larger than the buffer
				if off+n > total {
					n = total - off
				}
				if w, err := tb.Write(data[off : off+n]); w != n || err != nil {
					t.Fatalf("Write returned %d, %v for %d bytes", w, err, n)
				}
				off += n
			}
			want := data
			if total > size {
				want = data[total-size:]
			}
			if got := tb.Bytes(); !bytes.Equal(got, want) {
				t.Fatalf("size %d total %d: kept %d bytes, not the last %d", size, total, len(got), len(want))
			}
			if tb.Total() != int64(total) || tb.Dropped() != int64(total-len(want)) {
				t.Fatalf("size %d total %d: Total %d Dropped %d", size, total, tb.Total(), tb.Dropped())
			}
			if cap(tb.buf) > size {
				t.Fatalf("size %d: backing array of %d bytes", size, cap(tb.buf))
			}
		}
	}
}

func TestTailBufferSizeBounds(t *testing.T) {
	if NewTailBuffer(0).Size() != DefaultTailSize || NewTailBuffer(-5).Size() != DefaultTailSize {
		t.Fatal("size <= 0 must give the default, never an unbounded buffer")
	}
	if NewTailBuffer(MaxTailSize*4).Size() != MaxTailSize {
		t.Fatal("size above MaxTailSize must be capped")
	}
	tb := NewTailBuffer(16)
	tb.Write(make([]byte, 10<<20)) // one write far larger than the buffer
	if len(tb.Bytes()) != 16 || cap(tb.buf) != 16 || tb.Dropped() != 10<<20-16 {
		t.Fatalf("kept %d, cap %d, dropped %d", len(tb.Bytes()), cap(tb.buf), tb.Dropped())
	}
	if NewTailBuffer(8).Bytes() != nil {
		t.Fatal("an empty buffer returns nil")
	}
}
