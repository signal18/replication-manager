// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// The sort key of a version (CDC_CORE.md "The sort key of a version"): each part of an init is
// sorted by the index's sort_key columns before it is handed to its upload, in this process, never
// by an ORDER BY sent to the source (F1, F2: a sort of a non-indexed column on the client's
// server). The source is read in its primary key's order; a column store writes a string of 9
// characters or more into a dictionary that deduplicates a value only when it comes back close by,
// so a value scattered in that order (an item's name among 214M sales) wrote about one dictionary
// entry per row. A part (restore_batch_mb, 1 GB) holds each value many times: sorted, its rows
// come together.
//
// Bounded (F3, F4, T18): the sort holds one entry per row (sortEntryBytes), at most
// sort_key_memory_mb at once, and one part is sorted at a time in the process (sortMu). A part
// with more rows is sorted in runs of what the memory holds, each run sorted alone (the rows of a
// value come together within a run), and the status says so (Status.SortKeyNotes, WARN0385). The
// sorted part is written into a new spool file (disk) when the part was spooled, the old one
// released: never a second copy of a spooled part in memory.

// sortEntry is one row of a part being sorted: where its line is, and its first key's value (an
// integer column parsed, any other column the bytes of its field).
type sortEntry struct {
	off  int64  // the line's offset in the part
	n    uint32 // the line's length, its newline included
	kOff uint32 // the first key's offset in the line (sortNoNum set: an integer that did not parse)
	kLen uint32 // its length; sortNull: NULL
	num  int64  // the first key, an integer column: its value (unsigned: sign bit flipped)
}

// sortNoNum marks (kOff) a key of an integer column that did not parse: compared by its bytes
const sortNoNum = uint32(1) << 31

// sortEntryBytes: the memory of one sortEntry
const sortEntryBytes = 32

// sortNull marks a NULL key (kLen)
const sortNull = ^uint32(0)

// sortCol is one column of a sort key: its place in the rows, and how it compares.
type sortCol struct {
	name     string
	pos      int
	integer  bool
	unsigned bool
}

// sortKey is the sort key of an init, resolved on its rows' columns.
type sortKey struct {
	index, table string
	cols         []sortCol
}

// sortMu: one part sorted at a time in the process, its entries the only ones held
var sortMu sync.Mutex

// sortKeyMemoryMB is sort_key_memory_mb (Config.SortKeyMemoryMB), set at the plugin's start; 0
// the default.
var sortKeyMemoryMB int

// sortKeyRows: the most rows one run of a sort holds (sort_key_memory_mb over sortEntryBytes).
func sortKeyRows() int {
	mb := sortKeyMemoryMB
	if mb <= 0 {
		mb = wire.SortKeyMemoryMBDefault
	}
	return max(1, (mb<<20)/sortEntryBytes)
}

// sortKeyRowsFn is sortKeyRows (a test bounds it)
var sortKeyRowsFn = sortKeyRows

// sortKeyNotes: per index, then per destination table, why the parts of its current build are not
// all sorted whole; a table's note is set again (or cleared) when its init starts
var (
	sortKeyNotesMu sync.Mutex
	sortKeyNotes   = map[string]map[string]string{}
)

func setSortKeyNote(index, table, note string) {
	sortKeyNotesMu.Lock()
	defer sortKeyNotesMu.Unlock()
	if note == "" {
		delete(sortKeyNotes[index], table)
		if len(sortKeyNotes[index]) == 0 {
			delete(sortKeyNotes, index)
		}
		return
	}
	if sortKeyNotes[index] == nil {
		sortKeyNotes[index] = map[string]string{}
	}
	sortKeyNotes[index][table] = note
}

// sortKeyNotesCopy is the notes for the status line, one per index (its tables' joined), nil when
// none.
func sortKeyNotesCopy() map[string]string {
	sortKeyNotesMu.Lock()
	defer sortKeyNotesMu.Unlock()
	if len(sortKeyNotes) == 0 {
		return nil
	}
	out := make(map[string]string, len(sortKeyNotes))
	for index, tables := range sortKeyNotes {
		var notes []string
		for _, t := range slices.Sorted(maps.Keys(tables)) {
			notes = append(notes, t+": "+tables[t])
		}
		out[index] = strings.Join(notes, "; ")
	}
	return out
}

// newSortKey resolves idx's sort_key on the columns of its init's rows (e: its -schema element).
// nil: no sort key, or the index's engine takes none (the plugin's own check: repman refuses it at
// the put), or a column is not in the rows: the note says why, the parts go unsorted.
func newSortKey(idx wire.Index, e wire.SchemaElement) (*sortKey, string) {
	names := wire.SortKeyColumns(idx.SortKey)
	if len(names) == 0 {
		return nil, ""
	}
	// an engine named: checked again here (repman refuses the others at the put); none, the
	// destination's own engine (a DuckDB or S3 destination), as repman accepted it
	if eng := idx.TargetEngineName(); eng != "" {
		if why := wire.SortKeyRefusal(eng); why != "" {
			return nil, why + ": its parts are loaded unsorted"
		}
	}
	if se := strings.TrimSpace(idx.ShadowReloadEngine); se != "" && !strings.EqualFold(se, idx.TargetEngineName()) {
		return nil, "sort-key with shadow-reload-engine " + se + ": the version moved to its target engine by an ALTER is copied in its primary key's order: its parts are loaded unsorted"
	}
	k := &sortKey{index: idx.Name, table: e.Schema + "." + e.Table}
	for _, n := range names[:min(len(names), wire.SortKeyMax)] {
		pos := slices.IndexFunc(e.Columns, func(c wire.Column) bool { return strings.EqualFold(c.Name, n) })
		if pos < 0 {
			return nil, fmt.Sprintf("sort-key column %s is not a column of the index's rows: its parts are loaded unsorted", n)
		}
		integer, unsigned := integerType(e.Columns[pos].Type)
		k.cols = append(k.cols, sortCol{name: e.Columns[pos].Name, pos: pos, integer: integer, unsigned: unsigned})
	}
	return k, ""
}

// integerType: a column of type t holds an integer (compared by value), unsigned or not.
func integerType(t string) (integer, unsigned bool) {
	u := strings.ToUpper(strings.TrimSpace(t))
	for _, p := range []string{"TINYINT", "SMALLINT", "MEDIUMINT", "INT", "INTEGER", "BIGINT"} {
		if u == p || strings.HasPrefix(u, p+"(") || strings.HasPrefix(u, p+" ") {
			return true, strings.Contains(u, "UNSIGNED")
		}
	}
	return false, false
}

// sortKeyField is the bytes of column pos of a TSV line (without its newline), ok false when the line has
// fewer columns.
func sortKeyField(line []byte, pos int) ([]byte, int, bool) {
	start := 0
	for i := 0; i < pos; i++ {
		j := bytes.IndexByte(line[start:], '\t')
		if j < 0 {
			return nil, 0, false
		}
		start += j + 1
	}
	end := bytes.IndexByte(line[start:], '\t')
	if end < 0 {
		end = len(line) - start
	}
	return line[start : start+end], start, true
}

// isNull: an encoded field is SQL NULL.
func isNull(f []byte) bool { return len(f) == 2 && f[0] == '\\' && f[1] == 'N' }

// integerKey is an integer field's value in an order-preserving int64 (an unsigned value's sign
// bit flipped); ok false when it does not parse (compared by its bytes then).
func integerKey(f []byte, unsigned bool) (int64, bool) {
	if unsigned {
		u, err := strconv.ParseUint(string(f), 10, 64)
		if err != nil {
			return 0, false
		}
		return int64(u ^ (1 << 63)), true
	}
	v, err := strconv.ParseInt(string(f), 10, 64)
	return v, err == nil
}

// compareFields compares two encoded values of col: NULL first, an integer by value, any other
// value by its bytes (equal values together; a date or a datetime in time order).
func compareFields(col sortCol, a, b []byte) int {
	an, bn := isNull(a), isNull(b)
	switch {
	case an && bn:
		return 0
	case an:
		return -1
	case bn:
		return 1
	}
	if col.integer {
		av, aok := integerKey(a, col.unsigned)
		bv, bok := integerKey(b, col.unsigned)
		if aok && bok {
			switch {
			case av < bv:
				return -1
			case av > bv:
				return 1
			}
			return 0
		}
	}
	return bytes.Compare(a, b)
}

// sortedTSV writes the lines of data (TSV rows, each ending with a newline) sorted by k into w, in
// runs of at most maxRows rows each sorted alone. It returns the runs: more than one, the part
// was over the sort's memory. A row missing a key column is an error (the rows are the init's own).
func (k *sortKey) sortedTSV(data []byte, maxRows int, w func([]byte) error) (int, error) {
	first := k.cols[0]
	entries := make([]sortEntry, 0, min(maxRows, max(1, bytes.Count(data, []byte{'\n'}))))
	runs := 0
	flush := func() error {
		if len(entries) == 0 {
			return nil
		}
		runs++
		slices.SortStableFunc(entries, func(x, y sortEntry) int { return k.compare(data, &x, &y, first) })
		for i := range entries {
			e := &entries[i]
			if err := w(data[e.off : e.off+int64(e.n)]); err != nil {
				return err
			}
		}
		entries = entries[:0]
		return nil
	}
	for off := int64(0); off < int64(len(data)); {
		end := bytes.IndexByte(data[off:], '\n')
		if end < 0 {
			end = len(data) - int(off) // a last line without its newline: kept as it is
		} else {
			end++
		}
		line := data[off : off+int64(end)]
		f, at, ok := sortKeyField(bytes.TrimSuffix(line, []byte{'\n'}), first.pos)
		if !ok {
			return runs, fmt.Errorf("sort-key of %s: a row without column %s", k.index, first.name)
		}
		e := sortEntry{off: off, n: uint32(end), kOff: uint32(at), kLen: uint32(len(f))}
		if isNull(f) {
			e.kLen = sortNull
		} else if first.integer {
			if v, ok := integerKey(f, first.unsigned); ok {
				e.num = v
			} else {
				e.kOff |= sortNoNum
			}
		}
		entries = append(entries, e)
		off += int64(end)
		if len(entries) >= maxRows {
			if err := flush(); err != nil {
				return runs, err
			}
		}
	}
	return runs, flush()
}

// compare orders two entries: the first key from the entry, the next ones read from the lines.
func (k *sortKey) compare(data []byte, x, y *sortEntry, first sortCol) int {
	xn, yn := x.kLen == sortNull, y.kLen == sortNull
	switch {
	case xn && !yn:
		return -1
	case yn && !xn:
		return 1
	case !xn && !yn:
		if first.integer && x.kOff&sortNoNum == 0 && y.kOff&sortNoNum == 0 {
			if x.num != y.num {
				if x.num < y.num {
					return -1
				}
				return 1
			}
		} else {
			xo, yo := x.off+int64(x.kOff&^sortNoNum), y.off+int64(y.kOff&^sortNoNum)
			if c := bytes.Compare(data[xo:xo+int64(x.kLen)], data[yo:yo+int64(y.kLen)]); c != 0 {
				return c
			}
		}
	}
	if len(k.cols) == 1 {
		return 0
	}
	xl := bytes.TrimSuffix(data[x.off:x.off+int64(x.n)], []byte{'\n'})
	yl := bytes.TrimSuffix(data[y.off:y.off+int64(y.n)], []byte{'\n'})
	for _, col := range k.cols[1:] {
		xf, _, _ := sortKeyField(xl, col.pos)
		yf, _, _ := sortKeyField(yl, col.pos)
		if c := compareFields(col, xf, yf); c != 0 {
			return c
		}
	}
	return 0
}

// sortPart sorts the rows of pp (one destination partition of a part) by k: a spooled part into a
// new spool file, the old one released; a part in memory into a new buffer. It returns the runs
// the sort took (0: nothing to sort).
func (k *sortKey) sortPart(pp *initPart) (int, error) {
	if k == nil || pp == nil || pp.n < 2 {
		return 0, nil
	}
	sortMu.Lock()
	defer sortMu.Unlock()
	defer timeStage(stageSort)()
	if pp.sf == nil {
		out := make([]byte, 0, len(pp.rows))
		runs, err := k.sortedTSV(pp.rows, sortKeyRowsFn(), func(b []byte) error { out = append(out, b...); return nil })
		if err != nil {
			return runs, err
		}
		pp.rows = out
		return runs, nil
	}
	data, err := pp.sf.mapped()
	if err != nil {
		return 0, err
	}
	sorted, err := newSpoolFile()
	if err != nil {
		return 0, err
	}
	runs, err := k.sortedTSV(data, sortKeyRowsFn(), func(b []byte) error { _, err := sorted.Write(b); return err })
	if err == nil {
		err = sorted.seal()
	}
	if err != nil {
		sorted.release()
		return runs, err
	}
	pp.sf.release()
	pp.sf = sorted
	return runs, nil
}

// sortCut sorts every partition of a part cut from the init of k (nil: none). A part sorted in
// several runs is noted for the index (WARN0385); the note stays until its next build starts.
func (k *sortKey) sortCut(c cutPart) error {
	if k == nil {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(c.parts)) {
		pp := c.parts[name]
		runs, err := k.sortPart(pp)
		if err != nil {
			return err
		}
		if runs > 1 {
			setSortKeyNote(k.index, k.table, fmt.Sprintf("a part of %d rows was sorted in %d runs of at most %d rows (replication-plugin-sort-key-memory-mb %d MB): its values are grouped within each run only", pp.n, runs, sortKeyRowsFn(), sortKeyRowsFn()*sortEntryBytes>>20))
		}
	}
	return nil
}
