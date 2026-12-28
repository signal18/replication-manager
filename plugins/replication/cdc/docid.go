// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
	"sync"

	gmysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The document id of an index (CDC_CORE.md, "The document id of an index"): each row of an index
// whose doc_id is on carries, as its last column (wire.DocIDColumn), a 64-bit number computed
// from its primary key, the same in every destination and in SQL (dbhelper.DocIDExpr):
//   - a key of one integer column: its value as is (above 0);
//   - any other key: the first 8 bytes, big-endian, of the MD5 of the key values joined by '|',
//     each value the bytes MariaDB's text protocol gives (CONCAT_WS('|', ...)); a NULL part is
//     refused (CONCAT_WS skips it: two keys would give one id).

// DocID is the document id of a key (its values as the source sent them: []byte, nil for NULL).
func DocID(key []interface{}, singleInteger bool) (uint64, error) {
	if singleInteger && len(key) == 1 {
		b, ok := key[0].([]byte)
		if !ok || b == nil {
			return 0, fmt.Errorf("a NULL key")
		}
		id, err := strconv.ParseUint(string(b), 10, 64)
		if err != nil || id == 0 {
			return 0, fmt.Errorf("the integer key %q is not above 0: no document id", b)
		}
		return id, nil
	}
	h := md5.New()
	for i, v := range key {
		b, ok := v.([]byte)
		if !ok || b == nil {
			return 0, fmt.Errorf("key part %d is NULL: no document id", i+1)
		}
		if i > 0 {
			h.Write([]byte{'|'})
		}
		h.Write(b)
	}
	return binary.BigEndian.Uint64(h.Sum(nil)[:8]), nil
}

// docIDKey is how an index computes its document id: the positions of its key in the result
// (its primary key before a partition column is added) and whether it is one integer column.
type docIDKey struct {
	pos           []int
	singleInteger bool
}

// newDocIDKey: the document id of meta, nil when its doc_id is off.
func newDocIDKey(meta *indexMeta) *docIDKey {
	if !meta.idx.DocIDOn() {
		return nil
	}
	k := &docIDKey{pos: append([]int(nil), meta.keyPos...)}
	if len(k.pos) == 1 && k.pos[0] < len(meta.fields) {
		k.singleInteger = isIntegerField(meta.fields[k.pos[0]].typ)
	}
	return k
}

// idOfRaw is the document id of a row of raw values (nil a NULL), as its decimal text appended
// to buf.
func (k *docIDKey) idOfRaw(buf []byte, vals [][]byte) ([]byte, error) {
	key := make([]interface{}, len(k.pos))
	for i, p := range k.pos {
		if p < len(vals) && vals[p] != nil {
			key[i] = vals[p]
		}
	}
	id, err := DocID(key, k.singleInteger)
	if err != nil {
		return nil, err
	}
	return strconv.AppendUint(buf, id, 10), nil
}

// appendTo appends the row's document id to r, as its decimal text.
func (k *docIDKey) appendTo(r []interface{}) ([]interface{}, error) {
	key := make([]interface{}, len(k.pos))
	for i, p := range k.pos {
		key[i] = r[p]
	}
	id, err := DocID(key, k.singleInteger)
	if err != nil {
		return nil, err
	}
	return append(r, []byte(strconv.FormatUint(id, 10))), nil
}

func isIntegerField(t byte) bool {
	switch t {
	case gmysql.MYSQL_TYPE_TINY, gmysql.MYSQL_TYPE_SHORT, gmysql.MYSQL_TYPE_INT24, gmysql.MYSQL_TYPE_LONG, gmysql.MYSQL_TYPE_LONGLONG:
		return true
	}
	return false
}

// docIDColumn is the document id's column of a destination table.
func docIDColumn() wire.Column {
	return wire.Column{Name: wire.DocIDColumn, Type: "bigint(20) unsigned", Nullable: false}
}

// docIDRefusal says why the key columns of e cannot give a document id, "" when they can: a
// FLOAT or DOUBLE (its text form is not stable), a character set whose bytes the SQL form would
// not hash the same (anything but utf8mb4, utf8mb3, utf8, ascii, binary).
func docIDRefusal(cols []wire.Column, key []string) string {
	for _, k := range key {
		for _, c := range cols {
			if !strings.EqualFold(c.Name, k) {
				continue
			}
			t := strings.ToLower(c.Type)
			if strings.HasPrefix(t, "float") || strings.HasPrefix(t, "double") || strings.HasPrefix(t, "real") {
				return fmt.Sprintf("the key column %s is a %s: its text form is not stable, no document id can be computed from it; cast it in the query, or set doc_id off", c.Name, c.Type)
			}
			switch strings.ToLower(c.Charset) {
			case "", "utf8mb4", "utf8mb3", "utf8", "ascii", "binary":
			default:
				return fmt.Sprintf("the key column %s is in %s: the document id hashes utf8mb4 bytes; convert it in the query (CONVERT(%s USING utf8mb4)), or set doc_id off", c.Name, c.Charset, c.Name)
			}
		}
	}
	return ""
}

// DocIDChecker is a destination that checks its document ids itself (Manticore: the id is its
// document, a REPLACE of another key overwrites it): Holders gives, for each id of ids held on
// the target, the key of its row as text, in key order; Count the documents and distinct ids of
// the table. Without it the core asks the target in SQL (dbhelper.DocIDHolders, DocIDCount).
type DocIDChecker interface {
	DocIDHolders(ctx context.Context, conn *sqlx.Conn, schema, table string, keyCols []string, ids []uint64) (map[uint64][]string, error)
	DocIDCount(ctx context.Context, conn *sqlx.Conn, schema, table string) (rows, distinct int64, err error)
}

// docIDHolders: the rows of schema.table holding ids, by id, each with its keys (several keys
// under one id is a collision).
func docIDHolders(ctx context.Context, dest Destination, conn *sqlx.Conn, schema, table string, keyCols []string, ids []uint64) (map[uint64][][]string, error) {
	out := map[uint64][][]string{}
	if c, ok := dest.(DocIDChecker); ok {
		m, err := c.DocIDHolders(ctx, conn, schema, table, keyCols, ids)
		for id, k := range m {
			out[id] = append(out[id], k)
		}
		return out, err
	}
	rows, q, err := dbhelper.DocIDHolders(ctx, conn, schema, table, wire.DocIDColumn, keyCols, ids)
	if err != nil {
		return nil, fmt.Errorf("%w (%s)", err, q)
	}
	for _, r := range rows {
		id, err := strconv.ParseUint(r[0], 10, 64)
		if err != nil {
			continue
		}
		out[id] = append(out[id], r[1:])
	}
	return out, nil
}

// docIDCount: the rows of schema.table and its distinct document ids.
func docIDCount(ctx context.Context, dest Destination, conn *sqlx.Conn, schema, table string) (int64, int64, error) {
	if c, ok := dest.(DocIDChecker); ok {
		return c.DocIDCount(ctx, conn, schema, table)
	}
	rows, distinct, q, err := dbhelper.DocIDCount(ctx, conn, schema, table, wire.DocIDColumn)
	if err != nil {
		return 0, 0, fmt.Errorf("%w (%s)", err, q)
	}
	return rows, distinct, nil
}

// docIDsOfRows: the document ids of a TSV file of an index's rows (the last field of each) and,
// by id, the key of the row written (its key columns' values, joined by '|' as the id's text is).
func docIDsOfRows(rows []byte, keyPos []int) ([]uint64, map[uint64]string) {
	var ids []uint64
	keys := map[uint64]string{}
	forEachTSV(rows, func(f [][]byte) {
		if len(f) == 0 {
			return
		}
		id, err := strconv.ParseUint(string(f[len(f)-1]), 10, 64)
		if err != nil {
			return
		}
		parts := make([][]byte, 0, len(keyPos))
		for _, p := range keyPos {
			if p < len(f) {
				parts = append(parts, f[p])
			}
		}
		if _, dup := keys[id]; !dup {
			ids = append(ids, id)
		}
		keys[id] = string(bytes.Join(parts, []byte{'|'}))
	})
	return ids, keys
}

// collisionsOf: the ids held on the target under another key than the one written.
func collisionsOf(index string, written map[uint64]string, held map[uint64][][]string) []string {
	var out []string
	for id, holders := range held {
		for _, k := range holders {
			if got := strings.Join(k, "|"); got != written[id] {
				out = append(out, fmt.Sprintf("index %s: document id %d is held by key (%s) and written for key (%s)", index, id, got, written[id]))
				break
			}
		}
	}
	return out
}

// addDocIDCollisions records collisions for the status (bounded, the newest kept).
func (a *applier) addDocIDCollisions(c []string) {
	if len(c) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.collisions = append(a.collisions, c...)
	if n := len(a.collisions); n > wire.MaxDocIDCollisions {
		a.collisions = append([]string(nil), a.collisions[n-wire.MaxDocIDCollisions:]...)
	}
}

// checkDocIDsWritten: after the rows of t are applied (in the checkpoint's transaction), the ids
// written are looked up on the target; one held by another key is a collision. Rows of a table
// whose index has no document id are not checked.
func (a *applier) checkDocIDsWritten(ctx context.Context, conn *sqlx.Conn, t wire.TableFiles, files map[string][]byte) error {
	idx, ok := a.indexOfDest(t.Schema, t.Table)
	if !ok || !idx.DocIDOn() || t.Inserts == "" || len(t.KeyColumns) == 0 {
		return nil
	}
	if _, own := a.dest.(CollisionReporter); own {
		return nil // checked by the destination before it writes
	}
	var cols []string
	for _, m := range a.indexes {
		if m.idx.Name == idx.Name {
			cols = m.columns
		}
	}
	if cols == nil {
		return nil // an apply without the index resolved on a source: the counts check it
	}
	var keyPos []int
	for _, k := range t.KeyColumns {
		for i, c := range cols {
			if strings.EqualFold(c, k) {
				keyPos = append(keyPos, i)
			}
		}
	}
	ids, written := docIDsOfRows(files[t.Inserts], keyPos)
	for start := 0; start < len(ids); start += docIDLookupBatch {
		end := min(start+docIDLookupBatch, len(ids))
		held, err := docIDHolders(ctx, a.dest, conn, t.Schema, t.Table, t.KeyColumns, ids[start:end])
		if err != nil {
			return fmt.Errorf("document ids of %s.%s: %w", t.Schema, t.Table, err)
		}
		a.addDocIDCollisions(collisionsOf(idx.Name, written, held))
	}
	return nil
}

// docIDLookupBatch: the ids of one lookup.
const docIDLookupBatch = 1000

// the document id checks due: an init done, counted once its table serves (after its switch), one at
// a time in the background on a session of its own (docIDChecksInBackground)
var (
	docIDChecksMu sync.Mutex
	docIDChecks   = map[string]wire.Index{}
	docIDChecking bool
)

// docIDCheckDue records that idx's table is counted once it serves.
func docIDCheckDue(idx wire.Index) {
	docIDChecksMu.Lock()
	docIDChecks[indexID(idx)] = idx
	docIDChecksMu.Unlock()
}

// docIDChecksInBackground starts the count of one due index whose table serves (no version of it
// building), in a goroutine of its own, never two at once: the switch never waits for it.
func (a *applier) docIDChecksInBackground(ctx context.Context, db *sqlx.DB, done wire.Applied) {
	if db == nil {
		return
	}
	docIDChecksMu.Lock()
	defer docIDChecksMu.Unlock()
	if docIDChecking {
		return
	}
	for id, idx := range docIDChecks {
		if building(&done, idx.Schema, idx.Table) != nil {
			continue // still building: counted once switched in
		}
		delete(docIDChecks, id)
		docIDChecking = true
		go func() {
			defer func() {
				docIDChecksMu.Lock()
				docIDChecking = false
				docIDChecksMu.Unlock()
			}()
			c, err := a.session(ctx, db)
			if err != nil {
				return
			}
			defer closeConn(c)
			a.checkDocIDCount(ctx, c, idx, idx.Schema, idx.Table)
		}()
		return
	}
}

// checkDocIDCount: fewer distinct document ids than rows in an index's table is a collision (the
// end of an init, after a merge).
func (a *applier) checkDocIDCount(ctx context.Context, conn *sqlx.Conn, idx wire.Index, schema, table string) error {
	if !idx.DocIDOn() {
		return nil
	}
	counted := timeStage(stageDocIDCheck)
	rows, distinct, err := docIDCount(ctx, a.dest, conn, schema, table)
	counted()
	if err != nil {
		return fmt.Errorf("document ids of %s.%s: %w", schema, table, err)
	}
	if distinct < rows {
		a.addDocIDCollisions([]string{fmt.Sprintf("index %s: %s.%s holds %d rows under %d distinct document ids", idx.Name, schema, table, rows, distinct)})
	}
	return nil
}
