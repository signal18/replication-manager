// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
)

// The event-stream destinations (Kafka, RabbitMQ) publish row changes into a log that cannot be
// read back by key: they share the index's description (kvSchema, its document id and encoder) and
// the computation of what one table of a checkpoint publishes (T2).

// streamSchemaOf is the description of an index a stream destination takes, or why it refuses it:
// every source table keyed by the index key (a joined table's change reaches rows a log cannot find).
func streamSchemaOf(product string, e wire.SchemaElement, format, payload string) (*kvSchema, error) {
	s, err := kvSchemaOf(e, format, payload)
	if err != nil {
		return nil, err
	}
	if j := s.joined(); len(j) > 0 {
		return nil, fmt.Errorf("a %s index carries rows keyed by the index key: the source table %s is joined (its key %s is not the index's), and a %s stream cannot be looked up to find the rows its change reaches: write this index into Elasticsearch or Valkey, or index the driving table alone", product, j[0].Table, strings.Join(j[0].Columns, ","), product)
	}
	return s, nil
}

// streamRow is a row a stream destination publishes, its document id known.
type streamRow struct {
	ID     uint64
	Values [][]byte // the schema's columns, the document id excluded
}

// streamChanges is what one table of a checkpoint publishes: the document ids deleted (the keys
// deleted and the driving keys changed whose row is not written again in this checkpoint: a row
// deleted and written again is one message), in id order, and the rows written, in their order.
func streamChanges(s *kvSchema, table string, t wire.TableFiles, files map[string][]byte) ([]uint64, []streamRow, error) {
	del := map[uint64]bool{}
	var ferr error
	if t.Deletes != "" {
		forEachTSV(files[t.Deletes], func(f [][]byte) {
			if ferr != nil {
				return
			}
			id, err := s.idOf(t.KeyColumns, f)
			if err != nil {
				ferr = fmt.Errorf("a deleted key of %s: %w", table, err)
				return
			}
			del[id] = true
		})
	}
	for _, sk := range t.SourceKeys {
		if !s.direct(sk.Columns) {
			return nil, nil, fmt.Errorf("a changed key of the joined table %s: a stream index takes no joined table", sk.Table)
		}
		forEachTSV(files[sk.Keys], func(f [][]byte) {
			if ferr != nil || len(f) != len(sk.Columns) {
				return
			}
			id, err := s.idOf(sk.Columns, f)
			if err != nil {
				ferr = fmt.Errorf("a changed key of %s: %w", sk.Table, err)
				return
			}
			del[id] = true
		})
	}
	if ferr != nil {
		return nil, nil, ferr
	}
	var rows []streamRow
	written := map[uint64]bool{}
	if t.Inserts != "" {
		forEachTSV(files[t.Inserts], func(f [][]byte) {
			if ferr != nil {
				return
			}
			if len(f) != len(s.Columns)+1 {
				ferr = fmt.Errorf("a row of %d values for the %d columns and the id of %s", len(f), len(s.Columns), table)
				return
			}
			id, err := strconv.ParseUint(string(f[len(f)-1]), 10, 64)
			if err != nil {
				ferr = fmt.Errorf("document id %q: %w", f[len(f)-1], err)
				return
			}
			written[id] = true
			rows = append(rows, streamRow{ID: id, Values: f[:len(s.Columns)]})
		})
	}
	if ferr != nil {
		return nil, nil, ferr
	}
	var dels []uint64
	for id := range del {
		if !written[id] {
			dels = append(dels, id)
		}
	}
	sort.Slice(dels, func(i, j int) bool { return dels[i] < dels[j] })
	return dels, rows, nil
}
