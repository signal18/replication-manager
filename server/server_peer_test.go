// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"io"
	"net/http"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func peerAnswer(encoding string, body io.Reader) *http.Response {
	h := http.Header{}
	if encoding != "" {
		h.Set("Content-Encoding", encoding)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(body)}
}

func encodePeerBody(t *testing.T, encoding string, plain []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	var w io.WriteCloser
	switch encoding {
	case "zstd":
		zw, err := zstd.NewWriter(&b)
		if err != nil {
			t.Fatal(err)
		}
		w = zw
	case "gzip":
		w = gzip.NewWriter(&b)
	case "deflate":
		w = zlib.NewWriter(&b)
	default:
		return plain
	}
	if _, err := w.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// The answer of another instance is decoded whatever its Content-Encoding.
func TestPeerResponseHandlerDecodes(t *testing.T) {
	plain := []byte(`{"token":"t"}`)
	repman := &ReplicationManager{}
	for _, enc := range []string{"", "zstd", "gzip", "deflate"} {
		status, body := repman.PeerResponseHandler(peerAnswer(enc, bytes.NewReader(encodePeerBody(t, enc, plain))))
		if status != http.StatusOK || !bytes.Equal(body, plain) {
			t.Errorf("Content-Encoding %q: got %d %q, want 200 %q", enc, status, body, plain)
		}
	}
}

// A body its decoder cannot read is an error of the request, never the peer's status
// with what was decoded before the failure.
func TestPeerResponseHandlerMalformedBody(t *testing.T) {
	plain := bytes.Repeat([]byte(`{"cluster":"c1","state":"running"},`), 2000)
	half := func(b []byte) []byte { return b[:len(b)/2] }
	corrupted := append([]byte(nil), encodePeerBody(t, "zstd", plain)...)
	for i := len(corrupted) / 3; i < len(corrupted)/3+16; i++ {
		corrupted[i] ^= 0xff
	}
	repman := &ReplicationManager{}
	for _, c := range []struct {
		name, encoding string
		body           []byte
	}{
		{"zstd, not a frame", "zstd", plain[:64]},
		{"zstd, a truncated frame", "zstd", half(encodePeerBody(t, "zstd", plain))},
		{"zstd, a corrupted block", "zstd", corrupted},
		{"gzip, a truncated stream", "gzip", half(encodePeerBody(t, "gzip", plain))},
		{"deflate, a truncated stream", "deflate", half(encodePeerBody(t, "deflate", plain))},
	} {
		status, body := repman.PeerResponseHandler(peerAnswer(c.encoding, bytes.NewReader(c.body)))
		if status != http.StatusInternalServerError || !bytes.HasPrefix(body, []byte("Failed to ")) {
			t.Errorf("%s: got %d %q, want 500 and an error", c.name, status, body)
		}
	}
}

// failingReader fails inside whichever decoder reads it, the hard way.
type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { panic("peer body read failure") }

// The body is decoded in the request's goroutine, and a decoder that fails there, however
// it fails, makes this request fail: the test process going on is the proof (a failure in
// a decoder's own goroutine would end it).
func TestPeerResponseHandlerDecodesInCallerGoroutine(t *testing.T) {
	repman := &ReplicationManager{}
	for _, enc := range []string{"", "zstd", "gzip", "deflate"} {
		status, body := repman.PeerResponseHandler(peerAnswer(enc, failingReader{}))
		if status != http.StatusInternalServerError {
			t.Errorf("Content-Encoding %q: got %d %q, want 500", enc, status, body)
		}
	}
}
