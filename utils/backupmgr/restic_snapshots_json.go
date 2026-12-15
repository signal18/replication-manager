package backupmgr

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
)

// errSnapshotsUnexpectedEnd is json.Unmarshal's message for an output that ends too early.
var errSnapshotsUnexpectedEnd = errors.New("unexpected end of JSON input")

// decodeResticSnapshots reads the output of `restic snapshots --json` one snapshot at a time,
// instead of holding the whole output (one JSON line holding the list) in memory (#2542). It
// accepts exactly what json.Unmarshal into []BackupSnapshot accepted: null gives a nil list, []
// an empty non-nil one, unknown fields are ignored, only white space may follow the value; each
// snapshot goes through the same decoder as before (encoding/json).
//
// Memory: no copy of the whole output. json.Decoder buffers the value it is decoding, so its
// buffer grows to the largest single snapshot element (or the largest malformed token) it meets.
//
// Known difference: json.Unmarshal counted the array's own level against encoding/json's nesting
// limit (10000); each element decoded alone is allowed the full limit. A list whose single
// deepest element nests exactly 10000 levels (overall depth 10001) was rejected and is now
// accepted; one level deeper is rejected by both. restic prints flat snapshot objects.
// Leading white space is skipped before the decoder sees it; white space between elements is
// buffered by the decoder (restic prints none). Trailing content is checked without being decoded.
//
// On success r has been read to EOF. On error it returns at once: the caller (runResticWith's
// consumer goroutine) reads the rest of r.
func decodeResticSnapshots(r io.Reader) ([]BackupSnapshot, error) {
	r, err := skipLeadingJSONSpace(r)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(r)
	tok, err := dec.Token()
	if err != nil {
		return nil, snapshotsDecodeErr(err)
	}
	var list []BackupSnapshot
	switch tok {
	case nil: // null: a nil list, as json.Unmarshal
	case json.Delim('['):
		list = make([]BackupSnapshot, 0)
		for dec.More() {
			var s BackupSnapshot
			if err := dec.Decode(&s); err != nil {
				return nil, snapshotsDecodeErr(err)
			}
			list = append(list, s)
		}
		if _, err := dec.Token(); err != nil { // the closing ]
			return nil, snapshotsDecodeErr(err)
		}
	default:
		return nil, &json.UnmarshalTypeError{Value: jsonTokenKind(tok), Type: reflect.TypeOf(list), Offset: dec.InputOffset()}
	}
	if err := requireOnlyJSONSpace(io.MultiReader(dec.Buffered(), r)); err != nil {
		return nil, err
	}
	return list, nil
}

func snapshotsDecodeErr(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return errSnapshotsUnexpectedEnd
	}
	return err
}

func jsonTokenKind(tok json.Token) string {
	switch tok.(type) {
	case json.Delim:
		return "object"
	case string:
		return "string"
	case bool:
		return "bool"
	default:
		return "number"
	}
}

func isJSONSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

// skipLeadingJSONSpace reads past the white space r starts with, in a fixed buffer, and returns a
// reader starting at the first other byte; errSnapshotsUnexpectedEnd when there is nothing else.
func skipLeadingJSONSpace(r io.Reader) (io.Reader, error) {
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		for i := 0; i < n; i++ {
			if !isJSONSpace(buf[i]) {
				return io.MultiReader(bytes.NewReader(buf[i:n]), r), nil
			}
		}
		if err == io.EOF {
			return nil, errSnapshotsUnexpectedEnd
		}
		if err != nil {
			return nil, err
		}
	}
}

// requireOnlyJSONSpace reads r to EOF in a fixed buffer and fails at the first byte that is not
// JSON white space, as json.Unmarshal fails on content after the top-level value. A following
// value is never decoded, whatever its size.
func requireOnlyJSONSpace(r io.Reader) error {
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		for i := 0; i < n; i++ {
			if !isJSONSpace(buf[i]) {
				return fmt.Errorf("invalid character %q after top-level value", buf[i])
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
