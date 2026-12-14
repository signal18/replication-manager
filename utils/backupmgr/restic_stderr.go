package backupmgr

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"unicode"
	"unicode/utf8"

	"github.com/signal18/replication-manager/utils/misc"
)

// resticStderrDefaultMax is the standard error a restic run keeps for its diagnostics (#2542): a
// provisional internal default. The maintainer's decision on making it a setting (T16/T18) is
// pending; until then ResticManager.stderrMaxSize stays 0 and this default applies. The bound
// itself is always on (T14): misc.TailBuffer has no unbounded mode.
const resticStderrDefaultMax = misc.DefaultTailSize

// ResticStderrInfo is what a restic run's standard error said. Text is only the end of it, for
// messages; every other field is computed over the complete stream, whatever its length, and is
// what callers classify on (a marker at any position is seen even when Text no longer holds it).
type ResticStderrInfo struct {
	Text    []byte            // the last bytes (resticStderrDefaultMax), a "[restic stderr: …]" line first when cut
	Bytes   int64             // length of the complete stderr
	Dropped int64             // bytes of it not in Text
	Sum     [sha256.Size]byte // SHA-256 of the complete stderr (of "" when there was none)
	// Blank: strings.TrimSpace(stderr) == "".
	Blank bool
	// InitRequired: what isResticInitRequiredError tested on the whole stderr:
	// strings.ToLower(stderr) contains "repository does not exist", "is there a repository" or
	// "please initialize the repository".
	InitRequired bool
	// FatalLine: some line (split on '\n' and '\r') starts with "Fatal:" once trimmed
	// (strings.TrimSpace): restic's own fatal error line.
	FatalLine bool
	// Case-sensitive substrings of the whole stderr.
	WrongPassword      bool // "wrong password"
	DoesNotExist       bool // "does not exist"
	IsThereARepository bool // "Is there a repository at the following location"
}

// Truncated says whether Text lost the beginning of the stderr.
func (i ResticStderrInfo) Truncated() bool { return i.Dropped > 0 }

// ResticCommandError is the error of a failed restic run: Error and Unwrap are those of the error
// the runner always returned (errors.Is/As still find context.Canceled, context.DeadlineExceeded,
// *exec.ExitError), with what its standard error said.
type ResticCommandError struct {
	Err    error
	Stderr ResticStderrInfo
}

func (e *ResticCommandError) Error() string { return e.Err.Error() }
func (e *ResticCommandError) Unwrap() error { return e.Err }

// ResticStderrFacts returns the standard-error facts of a restic run: those carried by err when it
// is a *ResticCommandError (computed over the complete stream), else those of stderr itself.
func ResticStderrFacts(err error, stderr []byte) ResticStderrInfo {
	var rce *ResticCommandError
	if errors.As(err, &rce) {
		return rce.Stderr
	}
	s := newResticStderrScanner(0)
	s.Write(stderr)
	return s.finish()
}

// --- complete-stream scanner ---

// streamFinder finds a fixed pattern anywhere in a stream written in pieces: each write is
// searched (bytes.Contains), and so is its junction with the last len(pattern)-1 bytes of the
// stream before it, so a pattern split across writes is found.
type streamFinder struct {
	pat   []byte
	keep  []byte // the last len(pat)-1 bytes of the stream
	join  []byte // scratch: keep + the first len(pat)-1 bytes of a write
	found bool
}

func newStreamFinder(p string) *streamFinder {
	m := len(p) - 1
	return &streamFinder{pat: []byte(p), keep: make([]byte, 0, m), join: make([]byte, 0, 2*m)}
}

func (f *streamFinder) write(p []byte) {
	if f.found || len(p) == 0 {
		return
	}
	m := len(f.pat) - 1
	if len(f.keep) > 0 {
		f.join = append(append(f.join[:0], f.keep...), p[:min(len(p), m)]...)
		if bytes.Contains(f.join, f.pat) {
			f.found = true
			return
		}
	}
	if bytes.Contains(p, f.pat) {
		f.found = true
		return
	}
	if len(p) >= m {
		f.keep = append(f.keep[:0], p[len(p)-m:]...)
		return
	}
	f.keep = append(f.keep, p...)
	if over := len(f.keep) - m; over > 0 {
		f.keep = append(f.keep[:0], f.keep[over:]...)
	}
}

const resticFatalPrefix = "Fatal:"

// resticScanSegment bounds the lower-cased copy the scanner makes of each piece it scans.
const resticScanSegment = 32 * 1024

// resticStderrScanner is the stderr writer of a restic run: it keeps the diagnostic tail and
// computes ResticStderrInfo over every byte, with bounded state (the tail, a 32 KiB scratch,
// a few bytes per pattern). Write never fails and takes all of p.
type resticStderrScanner struct {
	tail *misc.TailBuffer
	sum  hash.Hash

	// raw, case-sensitive substrings, searched in the stream as written
	wrongPassword, doesNotExist, isThere *streamFinder
	// substrings of the lower-cased stream (unicode.ToLower per rune, an invalid byte as
	// U+FFFD: what strings.ToLower makes of it)
	initPhrases []*streamFinder
	lower       []byte // scratch: the lower-cased form of the segment being scanned

	// rune decoding across writes: a UTF-8 sequence may be split between two writes
	carry  [utf8.UTFMax]byte
	ncarry int

	nonSpace bool // a rune that is not unicode.IsSpace was seen

	// the "Fatal:" line rule
	lineSkipping bool // at the start of a line, skipping its leading white space
	fatalK       int  // bytes of "Fatal:" matched on this line, -1 when the line cannot match
	fatal        bool
}

func newResticStderrScanner(tailSize int) *resticStderrScanner {
	return &resticStderrScanner{
		tail:          misc.NewTailBuffer(tailSize),
		sum:           sha256.New(),
		wrongPassword: newStreamFinder("wrong password"),
		doesNotExist:  newStreamFinder("does not exist"),
		isThere:       newStreamFinder("Is there a repository at the following location"),
		initPhrases: []*streamFinder{
			newStreamFinder("repository does not exist"),
			newStreamFinder("is there a repository"),
			newStreamFinder("please initialize the repository"),
		},
		lineSkipping: true,
	}
}

func (s *resticStderrScanner) Write(p []byte) (int, error) {
	s.tail.Write(p)
	s.sum.Write(p)
	s.wrongPassword.write(p)
	s.doesNotExist.write(p)
	s.isThere.write(p)
	for rest := p; len(rest) > 0; {
		seg := rest[:min(len(rest), resticScanSegment)]
		rest = rest[len(seg):]
		s.lower = s.lower[:0]
		s.scan(seg)
		for _, f := range s.initPhrases {
			f.write(s.lower)
		}
	}
	return len(p), nil
}

// scan decodes p rune by rune (an ASCII byte without decoding), appends its lower-cased form to
// s.lower and applies the white space and "Fatal:" rules. A UTF-8 sequence cut at the end of p
// waits in carry for the next write.
func (s *resticStderrScanner) scan(p []byte) {
	for i := 0; i < len(p); {
		if s.ncarry > 0 {
			s.carry[s.ncarry] = p[i]
			s.ncarry++
			i++
			s.decode(false)
			continue
		}
		b := p[i]
		if b < utf8.RuneSelf && s.lineSettled() {
			// Nothing more to learn from this line: lower-case its ASCII bytes up to the next
			// line break without the per-rune rules.
			j := i
			for j < len(p) && p[j] < utf8.RuneSelf && p[j] != '\n' && p[j] != '\r' {
				s.lower = append(s.lower, asciiLower[p[j]])
				j++
			}
			if j > i {
				i = j
				continue
			}
		}
		if b < utf8.RuneSelf {
			s.lower = append(s.lower, asciiLower[b])
			s.step(rune(b), p[i:i+1])
			i++
			continue
		}
		if !utf8.FullRune(p[i:]) { // the sequence goes on in the next write
			s.ncarry = copy(s.carry[:], p[i:])
			return
		}
		r, size := utf8.DecodeRune(p[i:])
		s.lowerRune(r)
		s.step(r, p[i:i+size])
		i += size
	}
}

var asciiLower = func() (t [utf8.RuneSelf]byte) {
	for i := range t {
		t[i] = byte(unicode.ToLower(rune(i)))
	}
	return
}()

// decode handles the complete runes of carry; at the end of the stream (eof) an incomplete
// sequence is handled byte by byte as invalid, as strings functions decode it.
func (s *resticStderrScanner) decode(eof bool) {
	for s.ncarry > 0 {
		if !eof && s.ncarry < utf8.UTFMax && !utf8.FullRune(s.carry[:s.ncarry]) {
			return // wait for the rest of the sequence
		}
		r, size := utf8.DecodeRune(s.carry[:s.ncarry])
		s.lowerRune(r)
		s.step(r, s.carry[:size])
		copy(s.carry[:], s.carry[size:s.ncarry])
		s.ncarry -= size
	}
}

// lowerRune appends what strings.ToLower writes for r: unicode.ToLower(r), utf8.RuneError for
// an invalid byte (which arrives here as utf8.RuneError).
func (s *resticStderrScanner) lowerRune(r rune) {
	s.lower = utf8.AppendRune(s.lower, unicode.ToLower(r))
}

// lineSettled: a non-space rune was seen and the current line can no longer start with
// "Fatal:" (or a fatal line was already found): until the next line break only the lower-cased
// stream matters.
func (s *resticStderrScanner) lineSettled() bool {
	return s.nonSpace && (s.fatal || (!s.lineSkipping && (s.fatalK < 0 || s.fatalK >= len(resticFatalPrefix))))
}

// step applies the white space and "Fatal:" rules to one rune; raw is its bytes in the stream.
func (s *resticStderrScanner) step(r rune, raw []byte) {
	// "Fatal:" rule: fields split on '\n'/'\r' (strings.FieldsFunc), each trimmed (strings.TrimSpace)
	if r == '\n' || r == '\r' {
		s.lineSkipping, s.fatalK = true, 0
		return
	}
	if s.lineSettled() {
		return // nothing left to learn from the rest of this line
	}
	space := unicode.IsSpace(r)
	if !space {
		s.nonSpace = true
	}
	if s.fatal {
		return
	}
	if s.lineSkipping {
		if space {
			return
		}
		s.lineSkipping, s.fatalK = false, 0
	}
	if s.fatalK < 0 || s.fatalK >= len(resticFatalPrefix) {
		return
	}
	for _, c := range raw {
		if c != resticFatalPrefix[s.fatalK] {
			s.fatalK = -1
			return
		}
		s.fatalK++
		if s.fatalK == len(resticFatalPrefix) {
			s.fatal = true
			return
		}
	}
}

// finish returns the facts of the complete stream (call once, after the last Write).
func (s *resticStderrScanner) finish() ResticStderrInfo {
	s.decode(true)
	i := ResticStderrInfo{
		Bytes:              s.tail.Total(),
		Dropped:            s.tail.Dropped(),
		Blank:              !s.nonSpace,
		FatalLine:          s.fatal,
		WrongPassword:      s.wrongPassword.found,
		DoesNotExist:       s.doesNotExist.found,
		IsThereARepository: s.isThere.found,
	}
	copy(i.Sum[:], s.sum.Sum(nil))
	for _, m := range s.initPhrases {
		i.InitRequired = i.InitRequired || m.found
	}
	tail := s.tail.Bytes()
	if i.Dropped > 0 {
		head := fmt.Sprintf("[restic stderr: last %d of %d bytes]\n", len(tail), i.Bytes)
		i.Text = append([]byte(head), tail...)
	} else {
		i.Text = tail
	}
	return i
}

// --- init-backoff identity ---

// initErrorKey identifies an init error by its complete content: length and SHA-256. Two errors
// are the same when their complete texts are equal, up to a SHA-256 collision (cryptographically
// negligible, not impossible).
type initErrorKey struct {
	n   int64
	sum [sha256.Size]byte
}

// resticStderrError is an error made of a restic run's standard error (the init error): Error()
// is its diagnostic text (the stderr itself when not cut), identity its complete stderr.
type resticStderrError struct {
	text string
	key  initErrorKey
}

func (e *resticStderrError) Error() string { return e.text }

func newResticStderrError(i ResticStderrInfo) error {
	return &resticStderrError{text: string(i.Text), key: initErrorKey{n: i.Bytes, sum: i.Sum}}
}

// initErrorIdentity is the key setInitErrorBackoff compares: the complete stderr of a restic
// error, the text of any other error (an error repman builds itself).
func initErrorIdentity(err error) initErrorKey {
	var r *resticStderrError
	if errors.As(err, &r) {
		return r.key
	}
	s := err.Error()
	return initErrorKey{n: int64(len(s)), sum: sha256.Sum256([]byte(s))}
}
