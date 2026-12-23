// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

func newTestRegistry(t *testing.T) {
	t.Helper()
	old := cpimports
	cpimports = &cpimportRegistry{sessions: map[string]*cpimportSession{}, byID: map[string]*cpimportSession{}, failed: map[string]string{}}
	t.Cleanup(func() { cpimports = old })
}

// loader is the database node's side: it connects, sends the token, reads the stream to its end.
func loader(t *testing.T, req wire.CpimportRequest, token string) <-chan []byte {
	out := make(chan []byte, 1)
	go func() {
		c, err := net.Dial("tcp", req.Addr)
		if err != nil {
			out <- nil
			return
		}
		defer c.Close()
		io.WriteString(c, token+"\n")
		b, _ := io.ReadAll(c)
		out <- b
	}()
	return out
}

func deliverResult(res wire.CpimportResult) {
	b, _ := json.Marshal(res)
	var buf bytes.Buffer
	wire.WriteInput(&buf, wire.Input{Type: wire.InputCpimportResult}, b)
	readInputs(&buf, nil, nil)
}

// TestCpimportGuard: never two loaders on one table; the table busy while its load is open.
func TestCpimportGuard(t *testing.T) {
	newTestRegistry(t)
	s, err := cpimports.open("db", "t_v1", "127.0.0.1", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cpimports.open("DB", "T_V1", "127.0.0.1", ""); err == nil || !strings.Contains(err.Error(), "never two loaders") {
		t.Fatalf("a second load of the table: %v", err)
	}
	if !cpimports.busy("db", "t_v1") || len(cpimports.requests()) != 1 {
		t.Fatal("the open load holds its table and is requested")
	}
	cpimports.abortTable("db", "t_v1")
	if cpimports.busy("db", "t_v1") || len(cpimports.requests()) != 0 {
		t.Fatal("aborted: the table free, the request out of the status")
	}
	if _, err := net.Dial("tcp", s.req.Addr); err == nil {
		t.Fatal("the receiver of an aborted load still listens")
	}
}

// TestCpimportStream: the rows of every part reach the loader that sent the token, in order, in
// cpimport's text; a connection with another token gets nothing; the result frame ends the load.
func TestCpimportStream(t *testing.T) {
	newTestRegistry(t)
	s, err := cpimports.open("db", "t_v1", "127.0.0.1", "")
	if err != nil {
		t.Fatal(err)
	}
	bad := loader(t, s.req, "wrong")
	if b := <-bad; len(b) != 0 {
		t.Fatalf("a connection without the token got %q", b)
	}
	got := loader(t, s.req, s.req.Token)
	ctx := context.Background()
	p1 := wire.EncodeTSV(nil, []interface{}{"1", nil})
	p2 := wire.EncodeTSV(nil, []interface{}{"2", "a\tb"})
	if err := s.write(ctx, p1, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.write(ctx, p2, 1); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		deliverResult(wire.CpimportResult{ID: s.req.ID, Rows: 2})
	}()
	if _, err := s.finish(ctx); err != nil {
		t.Fatal(err)
	}
	if b := string(<-got); b != "1\t\\N\n2\t\"a\tb\"\n" {
		t.Fatalf("streamed %q", b)
	}
	cpimports.close(s)
}

// TestCpimportRowsChecked: a result short of the rows streamed, or with refused rows, fails.
func TestCpimportRowsChecked(t *testing.T) {
	newTestRegistry(t)
	for _, res := range []wire.CpimportResult{{Rows: 1}, {Rows: 2, Errors: 1}, {Rows: 2, Exit: 1}} {
		s, err := cpimports.open("db", "t_v1", "127.0.0.1", "")
		if err != nil {
			t.Fatal(err)
		}
		got := loader(t, s.req, s.req.Token)
		if err := s.write(context.Background(), wire.EncodeTSV(wire.EncodeTSV(nil, []interface{}{"1"}), []interface{}{"2"}), 2); err != nil {
			t.Fatal(err)
		}
		res.ID = s.req.ID
		go func() { <-got; deliverResult(res) }()
		if _, err := s.finish(context.Background()); err == nil {
			t.Fatalf("%+v accepted", res)
		}
		cpimports.close(s)
	}
}

// TestCpimportFallback: replication-manager's fallback, or no connection in time, before any row:
// errCpimportFallback, nothing streamed.
func TestCpimportFallback(t *testing.T) {
	newTestRegistry(t)
	s, err := cpimports.open("db", "t_v1", "127.0.0.1", "")
	if err != nil {
		t.Fatal(err)
	}
	go deliverResult(wire.CpimportResult{ID: s.req.ID, Fallback: true, Message: "preflight: /dev/shm 512 MB"})
	if err := s.write(context.Background(), []byte("1\n"), 1); !errors.Is(err, errCpimportFallback) || !strings.Contains(err.Error(), "/dev/shm") {
		t.Fatalf("fallback: %v", err)
	}
	cpimports.close(s)
	old := cpimportPickup
	cpimportPickup = 100 * time.Millisecond
	defer func() { cpimportPickup = old }()
	s, err = cpimports.open("db", "t_v1", "127.0.0.1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.write(context.Background(), []byte("1\n"), 1); !errors.Is(err, errCpimportFallback) {
		t.Fatalf("pickup timeout: %v", err)
	}
	cpimports.close(s)
	// a result of a load no longer open is dropped
	deliverResult(wire.CpimportResult{ID: s.req.ID})
}

// TestCpimportPorts: the receiver takes the first free port of the list.
func TestCpimportPorts(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	free, _ := net.Listen("tcp", "127.0.0.1:0")
	fp := free.Addr().(*net.TCPAddr).Port
	free.Close()
	bp := busy.Addr().(*net.TCPAddr).Port
	ln, err := cpimportListen("127.0.0.1", strings.Join([]string{itoa(bp), itoa(fp)}, ","))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if ln.Addr().(*net.TCPAddr).Port != fp {
		t.Fatalf("listens on %s, want port %d", ln.Addr(), fp)
	}
	if _, err := cpimportListen("127.0.0.1", itoa(bp)); err == nil {
		t.Fatal("every port busy: an error")
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
