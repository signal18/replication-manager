package backupmgr

import (
	"bytes"
	"encoding/json"
	"io"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// #2542: decodeResticSnapshots accepts and rejects exactly what json.Unmarshal into
// []BackupSnapshot did, with the same result.
func TestDecodeResticSnapshotsMatchesUnmarshal(t *testing.T) {
	one := `{"time":"2026-01-01T00:00:00Z","tree":"t","paths":["/b"],"hostname":"h","username":"u","uid":1000,"gid":1000,"tags":["a","b"],"program_version":"restic 0.18.1","summary":{"files_new":1},"id":"` + strings.Repeat("a", 64) + `","short_id":"aaaaaaaa"}`
	for _, in := range []string{
		"null", "null\n", " \n null \t\n", "[]", "[]\n", "[ ]", "[" + one + "]\n", "[" + one + "," + one + "]",
		"[" + one + "]\n\n \t\r\n",                         // trailing white space
		`[{"ID":"x","Short_Id":"y"}]`,                      // case-insensitive keys
		`[{"unknown":{"deep":[1,2,{"x":null}]},"id":"x"}]`, // unknown fields
		`[null]`,                     // element null: zero snapshot
		"",                           // empty output
		"   \n",                      // white space only
		`[{"id": }]`,                 // malformed
		"[" + one,                    // truncated
		"[" + one[:40],               // truncated inside an element
		"[" + one + "]garbage\n",     // trailing garbage
		"[] []",                      // a second value
		"[]\n{}",                     // a second value
		"null null",                  //
		`[{"uid":"x"}]`,              // type mismatch
		`{}`, `"text"`, `42`, `true`, // not an array
		"\xef\xbb\xbf[]",  // BOM
		`[{"id":"\xff"}]`, // invalid UTF-8 in a string
	} {
		var want []BackupSnapshot
		werr := json.Unmarshal([]byte(in), &want)
		got, gerr := decodeResticSnapshots(strings.NewReader(in))
		if (werr == nil) != (gerr == nil) {
			t.Fatalf("%q: Unmarshal err %v, decode err %v", in, werr, gerr)
		}
		if werr != nil {
			if got != nil {
				t.Fatalf("%q: a list returned with an error", in)
			}
			continue
		}
		if (want == nil) != (got == nil) || !reflect.DeepEqual(want, got) {
			t.Fatalf("%q: Unmarshal %#v (nil %v), decode %#v (nil %v)", in, want, want == nil, got, got == nil)
		}
	}
}

// The same output cut into reads of any size decodes the same.
func TestDecodeResticSnapshotsSmallReads(t *testing.T) {
	in := `[{"id":"a","tags":["x"]},{"id":"b","paths":["/p"]}]` + "\n"
	for n := 1; n < len(in); n++ {
		got, err := decodeResticSnapshots(&chunkReader{s: in, n: n})
		if err != nil || len(got) != 2 || got[1].Id != "b" {
			t.Fatalf("reads of %d: %v %v", n, got, err)
		}
	}
}

type chunkReader struct {
	s string
	n int
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if r.s == "" {
		return 0, io.EOF
	}
	k := r.n
	if k > len(p) {
		k = len(p)
	}
	if k > len(r.s) {
		k = len(r.s)
	}
	copy(p, r.s[:k])
	r.s = r.s[k:]
	return k, nil
}

// countingReader counts what the decoder read and repeats a byte pattern up to n bytes.
type patternReader struct {
	head, fill, tail string
	n                int64 // fill bytes
	pos              int64
	read             int64
}

func (r *patternReader) Read(p []byte) (int, error) {
	total := int64(len(r.head)) + r.n + int64(len(r.tail))
	if r.pos >= total {
		return 0, io.EOF
	}
	k := 0
	for k < len(p) && r.pos < total {
		switch {
		case r.pos < int64(len(r.head)):
			p[k] = r.head[r.pos]
		case r.pos < int64(len(r.head))+r.n:
			p[k] = r.fill[(r.pos-int64(len(r.head)))%int64(len(r.fill))]
		default:
			p[k] = r.tail[r.pos-int64(len(r.head))-r.n]
		}
		k++
		r.pos++
	}
	r.read += int64(k)
	return k, nil
}

func allocDuring(f func()) uint64 {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	f()
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc
}

// F5: pathological inputs — what the decoder reads and allocates (reported; json.Decoder still
// buffers a single oversized token).
func TestDecodeResticSnapshotsPathological(t *testing.T) {
	const big = 32 << 20
	for _, c := range []struct {
		name    string
		r       *patternReader
		wantErr bool
		maxRead int64 // -1: whole input expected to be read
	}{
		{"32MiB leading white space then []", &patternReader{fill: " \n\t", n: big, tail: "[]"}, false, -1},
		{"32MiB trailing white space", &patternReader{head: "[]", fill: " \n", n: big}, false, -1},
		{"32MiB trailing garbage", &patternReader{head: "[]", fill: "garbage", n: big}, true, 64 << 10},
		{"second value of 32MiB", &patternReader{head: "[] [", fill: `"x",`, n: big, tail: `"x"]`}, true, 64 << 10},
		{"32MiB invalid top-level string", &patternReader{head: `"`, fill: "abcdefgh", n: big, tail: `"`}, true, -1},
		{"32MiB unterminated array element string", &patternReader{head: `[{"id":"`, fill: "abcdefgh", n: big}, true, -1},
	} {
		var err error
		alloc := allocDuring(func() { _, err = decodeResticSnapshots(c.r) })
		total := int64(len(c.r.head)) + c.r.n + int64(len(c.r.tail))
		t.Logf("RESULT %s: err=%v read=%d of %d bytes, allocated=%d bytes", c.name, err, c.r.read, total, alloc)
		if (err != nil) != c.wantErr {
			t.Fatalf("%s: err %v", c.name, err)
		}
		if c.maxRead > 0 && c.r.read > c.maxRead {
			t.Fatalf("%s: read %d bytes, the trailing content must not be consumed whole", c.name, c.r.read)
		}
	}
}

// The decoder never needs the whole output: a list of n snapshots is decoded with the decoder's
// buffer sized by one element (allocations reported for a large list).
func TestDecodeResticSnapshotsLargeList(t *testing.T) {
	var b bytes.Buffer
	b.WriteString("[")
	el := `{"time":"2026-01-01T00:00:00Z","tree":"` + strings.Repeat("t", 64) + `","paths":["/var/lib/replication-manager/c1/db1/backup"],"hostname":"h","tags":["logical"],"id":"` + strings.Repeat("a", 64) + `","short_id":"aaaaaaaa"}`
	for i := 0; i < 20000; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(el)
	}
	b.WriteString("]\n")
	raw := b.Len()
	var list []BackupSnapshot
	var err error
	alloc := allocDuring(func() { list, err = decodeResticSnapshots(&b) })
	if err != nil || len(list) != 20000 {
		t.Fatalf("%d %v", len(list), err)
	}
	t.Logf("RESULT 20000 snapshots, %d bytes of JSON: allocated %d bytes while decoding", raw, alloc)
}

// encoding/json's nesting limit (scanner.go maxNestingDepth).
const jsonMaxNestingDepth = 10000

// Nesting depth (F7, documented limitation): json.Unmarshal of the whole list counted the array's
// own level, the streamed decoder counts from each element. Every depth gives the same result as
// before except one: a list whose deepest element nests exactly jsonMaxNestingDepth levels
// (overall depth jsonMaxNestingDepth+1) was rejected and is accepted. One level deeper both reject.
func TestDecodeResticSnapshotsNestingDepth(t *testing.T) {
	deep := func(levels int) string { // an unknown field nested levels deep (plus the object itself)
		return `{"id":"x","deep":` + strings.Repeat("[", levels) + strings.Repeat("]", levels) + `}`
	}
	type in struct {
		doc   string
		total int // overall depth (0: shallow)
	}
	inputs := []in{{`[{"id":"long","paths":["` + strings.Repeat("p", 3*jsonMaxNestingDepth) + `"]}]`, 0}}
	for total := jsonMaxNestingDepth - 1; total <= jsonMaxNestingDepth+3; total++ {
		inputs = append(inputs, in{"[" + deep(total-2) + "]\n", total}, in{`[{"id":"first"},` + deep(total-2) + "]", total})
	}
	for _, c := range inputs {
		var want []BackupSnapshot
		werr := json.Unmarshal([]byte(c.doc), &want)
		got, gerr := decodeResticSnapshots(strings.NewReader(c.doc))
		if c.total == jsonMaxNestingDepth+1 { // the documented difference
			if werr == nil || gerr != nil || len(got) != len(want)+strings.Count(c.doc, `"id"`) {
				t.Fatalf("depth %d: Unmarshal err %v, decode err %v (%d snapshots)", c.total, werr, gerr, len(got))
			}
			continue
		}
		if (werr == nil) != (gerr == nil) || (werr == nil && !reflect.DeepEqual(want, got)) {
			t.Fatalf("depth %d (%d bytes): Unmarshal err %v, decode err %v", c.total, len(c.doc), werr, gerr)
		}
	}
}
