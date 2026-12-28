// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// The cpimport loader (CDC_CORE.md, "The cpimport loader"): a version's init into a ColumnStore
// table (ColumnstoreCpimport) is not loaded part by part with LOAD DATA, which the server pipes row
// by row from one of its threads into a cpimport child (about 200k rows/s, one core), but by one
// cpimport run on the database node, fed the rows of every part over one TCP connection (about 2M
// rows/s). The plugin opens a receiver for the version's table, asks replication-manager for the
// load in its status (wire.CpimportRequest, repeated until answered), and streams the parts into it
// in their order as the apply reaches them; at the init's end it closes the stream and waits for the
// load's result (wire.InputCpimportResult on its stdin). The init is done only once cpimport loaded
// every row the parts carried; any failure after the first row was streamed fails the version, built
// again from scratch with LOAD DATA (a cpimport that failed once on a table is not tried again by
// this process). A load that never started (no connection within cpimportPickup, or replication-
// manager's fallback: the database node's preflight failed) loses nothing: the parts go through LOAD
// DATA as before.
//
// Never two loaders on one ColumnStore table: a second LOAD DATA or cpimport waits for the table
// lock about 10 s, then fails with ERROR 1030 and its rows are lost. One session per table
// (cpimportRegistry.open refuses a second), and no LOAD DATA into a table a session holds.

// cpimportPickup: how long the first part waits for the database node's connection before the
// init goes on with LOAD DATA (dbjobs polls its tasks every few seconds)
var cpimportPickup = 3 * time.Minute

// cpimportResultWait: how long the init's end waits for the load's result once its stream is
// closed (cpimport commits its extents after the last row)
var cpimportResultWait = 30 * time.Minute

// cpimportTokenWait: how long a connection has to send its token
const cpimportTokenWait = 10 * time.Second

// cpimportChunk: the rows encoded at once into cpimport's text (the buffer is about this size)
const cpimportChunk = 4 << 20

// errCpimportFallback: the load did not start, nothing was streamed: the part goes through LOAD DATA
var errCpimportFallback = errors.New("cpimport did not start")

// versionFailedError fails a version: it is dropped and built again from scratch (failVersion),
// never retried from its position.
type versionFailedError struct{ why string }

func (e *versionFailedError) Error() string { return e.why }

// cpimportSession is the load of one table: its receiver, the connection of the loader, the rows
// streamed, its result.
type cpimportSession struct {
	req      wire.CpimportRequest
	ln       net.Listener
	accepted chan net.Conn
	result   chan wire.CpimportResult
	conn     net.Conn
	rows     int64
	buf      []byte
}

// cpimportRegistry: the sessions of this process, by schema.table, and the tables whose cpimport
// failed (LOAD DATA for them from then on).
type cpimportRegistry struct {
	mu       sync.Mutex
	sessions map[string]*cpimportSession
	byID     map[string]*cpimportSession
	failed   map[string]string
}

var cpimports = &cpimportRegistry{sessions: map[string]*cpimportSession{}, byID: map[string]*cpimportSession{}, failed: map[string]string{}}

func cpimportKey(schema, table string) string { return strings.ToLower(schema + "." + table) }

// requests are the loads waiting for their result, for the status line.
func (r *cpimportRegistry) requests() []wire.CpimportRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []wire.CpimportRequest
	for _, s := range r.sessions {
		out = append(out, s.req)
	}
	slices.SortFunc(out, func(a, b wire.CpimportRequest) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// busy: a session holds schema.table.
func (r *cpimportRegistry) busy(schema, table string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessions[cpimportKey(schema, table)] != nil
}

// session is the open session of schema.table, nil none.
func (r *cpimportRegistry) session(schema, table string) *cpimportSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessions[cpimportKey(schema, table)]
}

// failedOn is why cpimport failed on schema.table in this process, "" never.
func (r *cpimportRegistry) failedOn(schema, table string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failed[cpimportKey(schema, table)]
}

func (r *cpimportRegistry) markFailed(schema, table, why string) {
	r.mu.Lock()
	r.failed[cpimportKey(schema, table)] = why
	r.mu.Unlock()
}

// deliver hands a result frame to its session; a result of no session (ended, aborted) is dropped.
func (r *cpimportRegistry) deliver(payload []byte) {
	var res wire.CpimportResult
	if json.Unmarshal(payload, &res) != nil || res.ID == "" {
		return
	}
	r.mu.Lock()
	s := r.byID[res.ID]
	r.mu.Unlock()
	if s == nil {
		return
	}
	select {
	case s.result <- res:
	default: // one result per load: a repeated frame is dropped
	}
}

// open opens the receiver of schema.table (bind, the first free port of ports, none: any) and its
// request. A session already open on the table is refused: never two loaders.
func (r *cpimportRegistry) open(schema, table, bind, ports string) (*cpimportSession, error) {
	key := cpimportKey(schema, table)
	r.mu.Lock()
	if r.sessions[key] != nil {
		r.mu.Unlock()
		return nil, fmt.Errorf("a cpimport load of %s.%s is open already: never two loaders on one ColumnStore table", schema, table)
	}
	r.mu.Unlock()
	ln, err := cpimportListen(bind, ports)
	if err != nil {
		return nil, err
	}
	id, token := randomHex(16), randomHex(32)
	s := &cpimportSession{
		req:      wire.CpimportRequest{ID: id, Schema: schema, Table: table, Addr: ln.Addr().String(), Token: token},
		ln:       ln,
		accepted: make(chan net.Conn, 1),
		result:   make(chan wire.CpimportResult, 1),
	}
	r.mu.Lock()
	if r.sessions[key] != nil {
		r.mu.Unlock()
		ln.Close()
		return nil, fmt.Errorf("a cpimport load of %s.%s is open already: never two loaders on one ColumnStore table", schema, table)
	}
	r.sessions[key], r.byID[id] = s, s
	r.mu.Unlock()
	go s.acceptLoop()
	return s, nil
}

// close ends the session of schema.table: its receiver and connection closed, its request out of
// the status.
func (r *cpimportRegistry) close(s *cpimportSession) {
	r.mu.Lock()
	if cur := r.sessions[cpimportKey(s.req.Schema, s.req.Table)]; cur == s {
		delete(r.sessions, cpimportKey(s.req.Schema, s.req.Table))
	}
	delete(r.byID, s.req.ID)
	r.mu.Unlock()
	s.ln.Close()
	if s.conn != nil {
		s.conn.Close()
	}
}

// abortTable ends the session of schema.table if one is open (its version dropped): the loader's
// stream breaks, cpimport fails and rolls its load back.
func (r *cpimportRegistry) abortTable(schema, table string) {
	if s := r.session(schema, table); s != nil {
		r.close(s)
	}
}

// cpimportListen listens on bind at the first port of ports (comma separated) that is free, any
// port when ports is empty.
func cpimportListen(bind, ports string) (net.Listener, error) {
	var tried []string
	for _, p := range strings.Split(ports, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		ln, err := net.Listen("tcp", net.JoinHostPort(bind, p))
		if err == nil {
			return ln, nil
		}
		tried = append(tried, p)
	}
	if len(tried) > 0 {
		return nil, fmt.Errorf("no free port for the cpimport receiver among %s", strings.Join(tried, ","))
	}
	return net.Listen("tcp", net.JoinHostPort(bind, "0"))
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// acceptLoop takes the first connection that sends the session's token; any other is closed.
func (s *cpimportSession) acceptLoop() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		c.SetReadDeadline(time.Now().Add(cpimportTokenWait))
		line, err := bufio.NewReaderSize(c, 128).ReadString('\n')
		if err != nil || subtle.ConstantTimeCompare([]byte(strings.TrimSpace(line)), []byte(s.req.Token)) != 1 {
			c.Close()
			continue
		}
		c.SetReadDeadline(time.Time{})
		s.ln.Close() // one loader
		s.accepted <- c
		return
	}
}

// write streams rows (LOAD DATA's text) into the load, in cpimport's text. The first write waits
// for the loader's connection: errCpimportFallback when it does not come (cpimportPickup) or
// replication-manager answers a fallback, nothing streamed then.
func (s *cpimportSession) write(ctx context.Context, rows []byte, n int64) error {
	if s.conn == nil {
		pickup := time.NewTimer(cpimportPickup)
		defer pickup.Stop()
		select {
		case c := <-s.accepted:
			s.conn = c
		case res := <-s.result:
			if res.Fallback {
				return fmt.Errorf("%w: %s", errCpimportFallback, res.Message)
			}
			// an end before any row: the loader failed before it connected
			return fmt.Errorf("%w: %s (exit %d)", errCpimportFallback, res.Message, res.Exit)
		case <-pickup.C:
			return fmt.Errorf("%w: no connection from the database node within %s", errCpimportFallback, cpimportPickup)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// written in chunks of whole rows, as they are when they are cpimport's text already
	// (CpimportVerbatim), else encoded: a part of a gigabyte is never copied whole
	for len(rows) > 0 {
		cut := len(rows)
		if cut > cpimportChunk {
			if i := bytes.IndexByte(rows[cpimportChunk:], '\n'); i >= 0 {
				cut = cpimportChunk + i + 1
			}
		}
		out := rows[:cut]
		if !wire.CpimportVerbatim(out) {
			s.buf = wire.EncodeCpimport(s.buf[:0], out)
			out = s.buf
		}
		rows = rows[cut:]
		s.conn.SetWriteDeadline(time.Now().Add(initPartDeadline))
		if _, err := s.conn.Write(out); err != nil {
			return fmt.Errorf("the stream to cpimport: %w", err)
		}
	}
	s.rows += n
	return nil
}

// finish ends the stream and waits for the load's result: an error unless cpimport loaded every
// row streamed and refused none.
func (s *cpimportSession) finish(ctx context.Context) (wire.CpimportResult, error) {
	if s.conn != nil {
		if tc, ok := s.conn.(interface{ CloseWrite() error }); ok {
			tc.CloseWrite()
		} else {
			s.conn.Close()
		}
	}
	wait := time.NewTimer(cpimportResultWait)
	defer wait.Stop()
	select {
	case res := <-s.result:
		switch {
		case res.Fallback || s.conn == nil:
			return res, fmt.Errorf("cpimport did not load %s.%s: %s", s.req.Schema, s.req.Table, res.Message)
		case !res.OK():
			return res, fmt.Errorf("cpimport into %s.%s: exit %d, %d rows refused: %s", s.req.Schema, s.req.Table, res.Exit, res.Errors, res.Message)
		case res.Rows != s.rows:
			return res, fmt.Errorf("cpimport into %s.%s: %d rows loaded, %d streamed", s.req.Schema, s.req.Table, res.Rows, s.rows)
		}
		return res, nil
	case <-wait.C:
		return wire.CpimportResult{}, fmt.Errorf("cpimport into %s.%s: no result within %s of the end of its stream", s.req.Schema, s.req.Table, cpimportResultWait)
	case <-ctx.Done():
		return wire.CpimportResult{}, ctx.Err()
	}
}

// stdinFrames is the plugin's stdin, read by one reader at a time: the restore's frames first, then
// readInputs (one buffer: a frame the restore's read buffered is not lost)
var stdinFrames = bufio.NewReaderSize(os.Stdin, 1<<20)

// readInputs reads the frames replication-manager writes on stdin until it ends: the S3 keys
// (keys nil: no S3 transport), the stream's cap (q nil: no cap), the cpimport results.
func readInputs(r io.Reader, keys *S3Keys, q *S3Queue) {
	br, ok := r.(*bufio.Reader)
	if !ok {
		br = bufio.NewReader(r)
	}
	for {
		in, payload, err := wire.ReadInput(br)
		if err != nil {
			return
		}
		switch in.Type {
		case wire.InputCpimportResult:
			cpimports.deliver(payload)
		case wire.InputStreamCap:
			var c wire.StreamCap
			if q != nil && json.Unmarshal(payload, &c) == nil {
				q.SetCap(c)
			}
		case wire.InputS3Credentials:
			var c wire.S3Credentials
			if keys != nil && json.Unmarshal(payload, &c) == nil && c.AccessKey != "" && c.SecretKey != "" {
				keys.Set(c)
			}
		}
	}
}

// cpimportFor: the init part of key (an init of idx into v) is loaded by cpimport: the setting on,
// a ColumnStore index's version not partitioned, its table made by this process (no delete
// pass), and cpimport never failed on it here.
func (a *applier) cpimportFor(idx wire.Index, v *wire.IndexVersion, key string) bool {
	if !a.cfg.ColumnstoreCpimport || v == nil || !IsColumnstoreEngine(idx.TargetEngineName()) || a.initPartDeletes(key) {
		return false
	}
	if p, _ := newPartitioning(idx); p != nil {
		return false
	}
	return true
}

// cpimportPart streams the rows of an init part into the load of its version's table, the load
// opened at its first part; at the init's last part, the load's end. It returns the rows streamed.
// errCpimportFallback: nothing was streamed, the part goes through LOAD DATA; a versionFailedError:
// the version is built again.
func (a *applier) cpimportPart(ctx context.Context, schema string, v *wire.IndexVersion, m wire.Manifest, files map[string][]byte) (int64, error) {
	in := m.Init
	s := cpimports.session(schema, v.Table)
	hasRows := false
	for _, t := range m.Tables {
		hasRows = hasRows || (t.Inserts != "" && len(files[t.Inserts]) > 0)
	}
	if s == nil && !hasRows {
		return 0, nil // no load open and nothing to load (an empty last part)
	}
	if s == nil {
		if cpimports.failedOn(schema, in.Table) != "" || cpimports.failedOn(schema, v.Table) != "" {
			return 0, errCpimportFallback
		}
		var err error
		if s, err = cpimports.open(schema, v.Table, a.cfg.CpimportBind, a.cfg.CpimportPorts); err != nil {
			a.setVersionNote(fmt.Sprintf("cpimport of %s.%s: %s; LOAD DATA", schema, v.Table, err))
			return 0, fmt.Errorf("%w: %s", errCpimportFallback, err)
		}
	}
	var n int64
	for _, t := range m.Tables {
		if t.Inserts == "" || len(files[t.Inserts]) == 0 {
			continue
		}
		if err := s.write(ctx, files[t.Inserts], t.InsertRows); err != nil {
			if errors.Is(err, errCpimportFallback) {
				cpimports.close(s)
				cpimports.markFailed(schema, v.Table, err.Error())
				a.setVersionNote(fmt.Sprintf("cpimport of %s.%s: %s; LOAD DATA", schema, v.Table, err))
				return 0, err
			}
			return 0, a.cpimportFailed(s, schema, in.Table, err)
		}
		n += t.InsertRows
	}
	if in.Last {
		res, err := s.finish(ctx)
		if err != nil {
			if s.conn == nil {
				// the load never started: nothing streamed, the init goes on with LOAD DATA
				cpimports.close(s)
				cpimports.markFailed(schema, v.Table, err.Error())
				return 0, fmt.Errorf("%w: %s", errCpimportFallback, err)
			}
			return 0, a.cpimportFailed(s, schema, in.Table, err)
		}
		cpimports.close(s)
		a.setVersionNote(fmt.Sprintf("cpimport loaded %d rows into %s.%s", res.Rows, schema, v.Table))
	}
	return n, nil
}

// cpimportFailed ends a load that streamed rows and failed: the version is built again, with LOAD
// DATA for its destination table (schema.base) in this process.
func (a *applier) cpimportFailed(s *cpimportSession, schema, base string, err error) error {
	cpimports.close(s)
	why := fmt.Sprintf("cpimport of %s.%s failed after %d rows: %s", s.req.Schema, s.req.Table, s.rows, err)
	cpimports.markFailed(schema, base, why)
	return &versionFailedError{why: why + "; the version is built again with LOAD DATA"}
}
