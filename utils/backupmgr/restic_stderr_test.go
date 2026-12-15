package backupmgr

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"testing"
)

// The classifications callers made on the whole stderr before #2542, verbatim: the oracles the
// streaming scanner must agree with.

// isResticInitRequiredError returns true when restic stderr indicates the repository
// is not yet initialized (as opposed to a credential or network failure).
func isResticInitRequiredError(stderr string) bool {
	lower := strings.ToLower(stderr)
	return strings.Contains(lower, "repository does not exist") ||
		strings.Contains(lower, "is there a repository") ||
		strings.Contains(lower, "please initialize the repository")
}

func oracleFatalLine(stderr string) bool { // UnlockRepo before #2542
	fatal := false
	for _, line := range strings.FieldsFunc(stderr, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if strings.HasPrefix(strings.TrimSpace(line), "Fatal:") {
			fatal = true
		}
	}
	return fatal
}

type stderrFacts struct {
	blank, initRequired, fatal, wrongPassword, doesNotExist, isThere bool
}

func oracleFacts(s string) stderrFacts {
	msg := strings.TrimSpace(s)
	return stderrFacts{
		blank:         msg == "",
		initRequired:  isResticInitRequiredError(strings.TrimSpace(s)), // validateRepoAccessReadOnly trimmed first
		fatal:         oracleFatalLine(s),
		wrongPassword: strings.Contains(msg, "wrong password"),
		doesNotExist:  strings.Contains(msg, "does not exist"),
		isThere:       strings.Contains(msg, "Is there a repository at the following location"),
	}
}

func scanFacts(i ResticStderrInfo) stderrFacts {
	return stderrFacts{i.Blank, i.InitRequired, i.FatalLine, i.WrongPassword, i.DoesNotExist, i.IsThereARepository}
}

// scanSplit feeds s to a scanner in the given write sizes (cycled).
func scanSplit(s string, sizes ...int) ResticStderrInfo {
	sc := newResticStderrScanner(0)
	b := []byte(s)
	for i := 0; len(b) > 0; i++ {
		n := len(b)
		if len(sizes) > 0 {
			n = sizes[i%len(sizes)]
			if n > len(b) {
				n = len(b)
			}
		}
		sc.Write(b[:n])
		b = b[n:]
	}
	return sc.finish()
}

var stderrClassifyCases = []string{
	"",
	" \t\r\n ",
	"\u0085  　", // Unicode white space only: blank
	"Fatal: wrong password or no key found\n",
	"Fatal: unable to open config file: stat /r/config: no such file or directory\nIs there a repository at the following location?\n/r\n",
	"Fatal: repository does not exist: unable to open config file\n",
	"IS THERE A REPOSİTORY",                  // U+0130 lowers to 'i' (unicode.ToLower)
	"PLEASE INİTİALİZE THE REPOSİTORY",       // U+0130 several times
	"Kelvin repository does not exist",       // U+212A KELVIN SIGN lowers to 'k'
	"REPOSITORY DOES NOT EXIST",              // case-insensitive for init only
	"Repository Does Not Exist",              // ... but "does not exist" (probe) is case-sensitive
	"WRONG PASSWORD",                         // case-sensitive: no
	"is there a reposi\xfftory",              // invalid UTF-8 inside the phrase: no
	"\xc4",                                   // lone lead byte
	"\xe2\x80",                               // truncated sequence at the end
	"x\xf0\x9f\x98\x80is there a repository", // valid 4-byte rune before the phrase
	"\u0085Fatal: after NEL",                 // NEL is TrimSpace white space
	"    Fatal: after NBSP/EM SPACE",
	"warning\rFatal: CR-only line break",
	"line one\nnot Fatal: mid-line",
	"Fatal", // incomplete prefix
	"  \t",
	"Fatal:",
	"\xffFatal: invalid byte before",
	`{"message_type":"exit_error","code":10,"message":"Fatal: repository does not exist: x\nIs there a repository at the following location?\n/r"}` + "\n",
}

// TestResticStderrScannerMatchesOracles: every fact equals the original whole-string test, for
// any split of the stream into writes (each byte boundary, markers and UTF-8 sequences split).
func TestResticStderrScannerMatchesOracles(t *testing.T) {
	for _, s := range stderrClassifyCases {
		want := oracleFacts(s)
		if got := scanFacts(scanSplit(s)); got != want {
			t.Fatalf("%q whole: got %+v want %+v", s, got, want)
		}
		for cut := 0; cut <= len(s); cut++ { // two writes split at every byte
			sc := newResticStderrScanner(0)
			sc.Write([]byte(s[:cut]))
			sc.Write([]byte(s[cut:]))
			if got := scanFacts(sc.finish()); got != want {
				t.Fatalf("%q split at %d: got %+v want %+v", s, cut, got, want)
			}
		}
		if got := scanFacts(scanSplit(s, 1)); got != want {
			t.Fatalf("%q byte by byte: got %+v want %+v", s, got, want)
		}
	}
}

// Deterministic Unicode cases named in the review (F1).
func TestResticStderrScannerUnicode(t *testing.T) {
	for _, c := range []struct {
		in   string
		init bool
	}{
		{"IS THERE A REPOSİTORY", true},
		{"PLEASE INİTİALİZE THE REPOSİTORY", true},
		{"repository does not exist", true},
		{"repository does not exiKt", false}, // K lowers to k: "exikt"
		{"is there a reposi\xfftory", false},
	} {
		if got := scanSplit(c.in, 1).InitRequired; got != c.init || got != isResticInitRequiredError(c.in) {
			t.Fatalf("%q: InitRequired %v, oracle %v, want %v", c.in, got, isResticInitRequiredError(c.in), c.init)
		}
	}
}

// Random inputs over an alphabet of marker pieces, Unicode white space, special runes and
// invalid bytes, cut into random writes.
func TestResticStderrScannerRandomDifferential(t *testing.T) {
	pieces := []string{"Fatal:", "fatal:", "F", "atal:", "wrong password", "does not exist", "Is there a repository at the following location",
		"is there a repository", "REPOSİTORY", "repository does not exist", "please initialize the repository", "İ", "K", " ", "\t",
		"\n", "\r", "\u0085", " ", " ", "\xff", "\xc4", "\xe2\x80", "\xf0\x9f\x98\x80", "x", "Is", "wrong ", "password"}
	rng := rand.New(rand.NewSource(2542))
	for iter := 0; iter < 20000; iter++ {
		var b strings.Builder
		for n := rng.Intn(12); n >= 0; n-- {
			b.WriteString(pieces[rng.Intn(len(pieces))])
		}
		s := b.String()
		sizes := []int{rng.Intn(7) + 1, rng.Intn(3) + 1, rng.Intn(40) + 1}
		if got, want := scanFacts(scanSplit(s, sizes...)), oracleFacts(s); got != want {
			t.Fatalf("%q (writes %v): got %+v want %+v", s, sizes, got, want)
		}
	}
}

func FuzzResticStderrScanner(f *testing.F) {
	for _, s := range stderrClassifyCases {
		f.Add(s, uint8(3))
	}
	f.Fuzz(func(t *testing.T, s string, step uint8) {
		n := int(step%16) + 1
		if got, want := scanFacts(scanSplit(s, n)), oracleFacts(s); got != want {
			t.Fatalf("%q (writes of %d): got %+v want %+v", s, n, got, want)
		}
	})
}

// The kept text is the end of the stream, marked when cut; the facts still see the whole stream.
func TestResticStderrScannerBoundedText(t *testing.T) {
	big := "Fatal: wrong password or no key found\n" + strings.Repeat("Load(<data/0>) returned error, retrying\n", 50000) + "tail\n"
	i := scanSplit(big, 32*1024)
	if !i.WrongPassword || !i.FatalLine || !i.Truncated() || i.Bytes != int64(len(big)) {
		t.Fatalf("facts %+v", scanFacts(i))
	}
	kept := i.Bytes - i.Dropped
	if kept != resticStderrDefaultMax || !strings.HasSuffix(string(i.Text), big[len(big)-int(kept):]) ||
		!strings.HasPrefix(string(i.Text), "[restic stderr: last 65536 of ") || strings.Contains(string(i.Text), "wrong password") {
		t.Fatalf("text %d bytes, kept %d", len(i.Text), kept)
	}
	if i.Sum != sha256.Sum256([]byte(big)) {
		t.Fatal("Sum is not the SHA-256 of the complete stderr")
	}
	small := "Fatal: x\n"
	if j := scanSplit(small); string(j.Text) != small || j.Truncated() {
		t.Fatalf("untruncated text changed: %q", j.Text)
	}
}

// F3: an empty stderr (also a run that never started) has the SHA-256 of "", never a zero array,
// and is Blank.
func TestResticStderrEmptyIsCanonical(t *testing.T) {
	i := newResticStderrScanner(0).finish()
	if i.Sum != sha256.Sum256(nil) || !i.Blank || i.Bytes != 0 || i.Text != nil || i.Truncated() {
		t.Fatalf("empty info %+v", i)
	}
}

// F3 and the backoff identity: setInitErrorBackoff counts a repeat exactly when the complete
// error texts are equal.
func TestInitErrorIdentity(t *testing.T) {
	long := func(first, last byte) ResticStderrInfo {
		b := []byte(strings.Repeat("Fatal: create repository failed: synthetic\n", 100000))
		b[0], b[len(b)-2] = first, last
		return scanSplit(string(b), 32*1024)
	}
	a1, a2 := long('F', 'c'), long('F', 'c')
	dropped := long('f', 'c') // differs only in a byte the kept end no longer holds
	if !a1.Truncated() || string(a1.Text) != string(dropped.Text) {
		t.Fatal("test setup: the two errors must differ only in dropped bytes")
	}
	empty := newResticStderrScanner(0).finish()
	id := func(e error) initErrorKey { return initErrorIdentity(e) }
	for _, c := range []struct {
		name string
		a, b error
		same bool
	}{
		{"identical long restic errors", newResticStderrError(a1), newResticStderrError(a2), true},
		{"differing only in dropped bytes", newResticStderrError(a1), newResticStderrError(dropped), false},
		{"short identical", newResticStderrError(scanSplit("Fatal: x\n")), newResticStderrError(scanSplit("Fatal: x\n")), true},
		{"short differing", newResticStderrError(scanSplit("Fatal: x\n")), newResticStderrError(scanSplit("Fatal: y\n")), false},
		{"empty restic errors", newResticStderrError(empty), newResticStderrError(empty), true},
		{"restic empty vs errors.New(\"\")", newResticStderrError(empty), errors.New(""), true},
		{"restic short vs internal same text", newResticStderrError(scanSplit("repo config is missing")), errors.New("repo config is missing"), true},
		{"internal vs internal", errors.New("repo config is missing"), errors.New("repo config is missing but data exists"), false},
	} {
		if got := id(c.a) == id(c.b); got != c.same {
			t.Fatalf("%s: same=%v want %v", c.name, got, c.same)
		}
	}
	if newResticStderrError(scanSplit("Fatal: x\n")).Error() != "Fatal: x\n" {
		t.Fatal("an untruncated init error must keep its exact text")
	}
}

// F3 in place: repeated init errors through InitRepoWithOptions and setInitErrorBackoff.
func TestInitRepoBackoffIdentityThroughRunner(t *testing.T) {
	dir := t.TempDir()
	sel := dir + "/select"
	write := func(name, content string) string {
		p := dir + "/" + name
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	long := strings.Repeat("Fatal: create repository failed: synthetic\n", 100000)
	a := write("a", long)
	b := write("b", "f"+long[1:]) // differs only in the first, dropped byte
	empty := write("empty", "")
	repo := fakeRestic(t, `cat "$(cat '`+sel+`')" >&2; exit 1`)
	counts := []int{}
	for _, f := range []string{a, a, b, b, empty, empty} {
		write("select", f)
		repo.InitRepoWithOptions(ResticInitOption{})
		repo.errorMutex.Lock()
		counts = append(counts, repo.initErrorCount)
		repo.errorMutex.Unlock()
	}
	if got := fmt.Sprint(counts); got != "[1 2 1 2 1 2]" {
		t.Fatalf("repeat counts %s, want [1 2 1 2 1 2]", got)
	}
	// command start failure: an empty error, the same identity as an empty stderr
	repo.BinaryPath = dir + "/no-such-restic"
	repo.InitRepoWithOptions(ResticInitOption{})
	repo.errorMutex.Lock()
	n := repo.initErrorCount
	repo.errorMutex.Unlock()
	if n != 3 {
		t.Fatalf("start failure after two empty stderr errors: count %d, want 3 (same empty error)", n)
	}
}
