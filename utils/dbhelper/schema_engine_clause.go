// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"strings"
	"sync/atomic"
)

// s3Compression is the COMPRESSION_ALGORITHM a table moved to MariaDB's S3 engine gets: zlib by
// default; none switches it off (replication-plugin-s3-compression, set by a CDC plugin at its
// start: SetS3Compression).
var s3Compression atomic.Pointer[string]

// SetS3Compression sets the compression of the tables moved to S3: zlib or none; empty is zlib.
func SetS3Compression(algorithm string) {
	a := strings.ToLower(strings.TrimSpace(algorithm))
	if a != "none" {
		a = "zlib"
	}
	s3Compression.Store(&a)
}

// S3Compression is the compression of the tables moved to S3 (zlib unless set to none).
func S3Compression() string {
	if p := s3Compression.Load(); p != nil {
		return *p
	}
	return "zlib"
}

// EngineAriaPacked is the pack engine of packed Aria (a rebuilt partition's next table, before
// aria_pack seals it): an Aria table not transactional.
const EngineAriaPacked = "AriaPacked"

// EngineClause is the "ENGINE=<engine>" of a CREATE or an ALTER TABLE, the engine's options
// added: an S3 table compressed (COMPRESSION_ALGORITHM=zlib, S3Compression). Every statement
// that moves a table to an engine builds its clause here (T1). The engine is checked by the caller.
func EngineClause(engine string) string {
	if strings.EqualFold(engine, EngineAriaPacked) {
		// a table aria_pack will pack: Aria, not transactional (its files closed and whole), no page
		// checksum (written once, packed, rebuilt from its delta after a crash: never repaired)
		return "ENGINE=Aria TRANSACTIONAL=0 PAGE_CHECKSUM=0 ROW_FORMAT=PAGE"
	}
	c := "ENGINE=" + engine
	if strings.EqualFold(engine, "S3") {
		c += " COMPRESSION_ALGORITHM=" + S3Compression()
	}
	return c
}
