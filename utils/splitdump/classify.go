package splitdump

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// classifyMaxLineSize is the hard ceiling on a single buffered line.
// 1073741824 (1GiB) is not an arbitrary guess: it is MySQL/MariaDB's own
// absolute protocol ceiling for max_allowed_packet (the hard ceiling both
// client and server enforce; a server will reject any single statement
// larger than this regardless of configuration). No legitimate mysqldump
// line -- including one extended-INSERT statement -- can ever need to exceed
// it, since the destination `mysql` client would be unable to send it
// anyway. Bounding on this bright line turns "one arbitrarily large
// allocation" into "a hard ceiling with an explicit failure," per repo law
// T18 (never build an unbounded in-memory buffer).
const classifyMaxLineSize = 1024 * 1024 * 1024

// scanLineKeepTerminator is a bufio.SplitFunc like bufio.ScanLines, except it
// keeps the trailing '\n' (and any preceding '\r') on the returned token.
// ClassifyStream forwards raw bytes byte-for-byte to whichever writer a line
// is routed to, so it must not lose or reconstruct line terminators.
func scanLineKeepTerminator(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[0 : i+1], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	if atEOF {
		return 0, nil, nil
	}
	return 0, nil, nil
}

// ClassifyOptions routes ClassifyStream's two output streams.
type ClassifyOptions struct {
	ApplicationWriter io.Writer
	SystemWriter      io.Writer
	// Skip, when set, leaves out of the application stream each line outside table data it
	// reports; the system stream is written as classified.
	Skip func(line string) bool
}

// ClassifyResult reports whether any mysql.system-all content was found, and
// any GTID/binlog-position metadata observed anywhere in the stream.
type ClassifyResult struct {
	HasSystemContent bool
	Metadata         Metadata
	// Skipped counts the lines Skip left out.
	Skipped int
}

// ClassifyStream splits a single mariadb-dump/mysqldump stream into
// application SQL and system-catalogue SQL (mysql.system-all), reusing the
// exact section-header rules SplitDumpLineParser already uses
// (isSystemSectionBoundary, isNonSystemSectionHeader) so both call sites
// share one boundary contract (Design Contract #12 in
// SYSTEM_ALL_RESEED_FIX_PLAN.md). It reads r exactly once and writes each
// line to exactly one of ApplicationWriter or SystemWriter as soon as that
// line is classified — no full-stream or full-section accumulation, so
// overall memory does not grow with the size of the dump. Per-line buffering
// is bounded, not unbounded: classifyMaxLineSize is a hard ceiling
// (bufio.Scanner returns bufio.ErrTooLong, surfaced as a normal
// classify-stream error) grounded in MySQL/MariaDB's own max_allowed_packet
// protocol ceiling — see its doc comment.
//
// Boundary contract, confirmed against SplitDumpLineParser's own proven
// dispatch (which opens mysql.system-all in append mode, same as the
// routine/event/trigger sections, precisely because it can be re-entered):
// the system section is not a single EOF-bounded run. Any line matching
// isSystemSectionBoundary switches routing to SystemWriter; any line matching
// one of the OTHER recognized section headers (USE, table schema/data, view,
// routine, event, trigger) switches routing back to ApplicationWriter. This
// toggles as many times as the dump actually does. A concrete case this
// exists for: mariadb-dump's --system=all "stats" component dumps
// mysql.innodb_table_stats/column_stats/etc. as ordinary tables (USE mysql;
// followed by normal table-structure/data sections) after the
// INSTALL PLUGIN/CREATE USER/GRANT statements that opened the system
// section — that is expected re-entry into application-style content, not an
// ambiguous boundary.
func ClassifyStream(r io.Reader, opts ClassifyOptions) (ClassifyResult, error) {
	return classifyStream(r, opts, classifyMaxLineSize)
}

// classifyStream is ClassifyStream's implementation with the line-size
// ceiling as a parameter, so tests can verify the ceiling is actually
// enforced (bufio.ErrTooLong triggers and is wrapped correctly) with a small
// cap instead of needing to construct a real ~1GiB line.
func classifyStream(r io.Reader, opts ClassifyOptions, maxLineSize int) (ClassifyResult, error) {
	if opts.ApplicationWriter == nil || opts.SystemWriter == nil {
		return ClassifyResult{}, errors.New("splitdump: ClassifyStream requires both ApplicationWriter and SystemWriter")
	}

	var result ClassifyResult
	sourceDataDisabled := false
	var bgtid, bfile, bpos string

	initialBufSize := 64 * 1024
	if maxLineSize < initialBufSize {
		initialBufSize = maxLineSize
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, initialBufSize), maxLineSize)
	scanner.Split(scanLineKeepTerminator)
	inSystemSection := false
	// inTableData mirrors SplitDumpLineParser's onTableData gate (split.go):
	// between "LOCK TABLES `" and "UNLOCK TABLES;" the reference parser
	// evaluates nothing but that closing prefix, so a row value that happens
	// to start with a recognized header prefix on its own physical line can
	// never flip section state there. ClassifyStream must apply the same
	// gate to stay a faithful mirror of that boundary contract, not just of
	// the header-prefix list itself.
	inTableData := false
	for scanner.Scan() {
		line := scanner.Text()
		if inTableData {
			if strings.HasPrefix(line, "UNLOCK TABLES;") {
				inTableData = false
			}
		} else {
			switch {
			case isSystemSectionBoundary(line):
				inSystemSection = true
				result.HasSystemContent = true
			case isNonSystemSectionHeader(line):
				inSystemSection = false
			}
			if strings.HasPrefix(line, "LOCK TABLES `") {
				inTableData = true
			}
		}

		dest := opts.ApplicationWriter
		toSystem := inSystemSection && !isDumpSessionWrapper(line)
		if toSystem {
			dest = opts.SystemWriter
		}
		if !toSystem && !inTableData && opts.Skip != nil && opts.Skip(line) {
			result.Skipped++
			continue
		}
		if _, writeErr := io.WriteString(dest, line); writeErr != nil {
			return ClassifyResult{}, fmt.Errorf("splitdump: classify stream write: %w", writeErr)
		}

		if !sourceDataDisabled {
			captureStreamMetadata(line, &sourceDataDisabled, &bgtid, &bfile, &bpos)
		}
	}
	if err := scanner.Err(); err != nil {
		return ClassifyResult{}, fmt.Errorf("splitdump: classify stream read: %w", err)
	}

	if sourceDataDisabled {
		result.Metadata.SourceData = 0
	} else {
		result.Metadata.File = bfile
		result.Metadata.GTID = bgtid
		if bpos != "" {
			if pos, err := strconv.ParseUint(bpos, 10, 64); err == nil {
				result.Metadata.Position = pos
			}
		}
	}

	return result, nil
}

// isDumpSessionWrapper reports a line of the session wrapper mariadb-dump/mysqldump puts
// around the dumped statements, whose opening half sits in the header, before any system
// section: the footer restoring the saved session (`/*!40103 SET
// TIME_ZONE=@OLD_TIME_ZONE */`, `/*M!100616 SET NOTE_VERBOSITY=@OLD_NOTE_VERBOSITY */`)
// and the closing of the account-import role bracket (`SET ROLE NONE`, `DROP ROLE
// mariadb_dump_import_role`, `EXECUTE IMMEDIATE CONCAT('SET ROLE ', @current_role)`).
// They stay with their header on the application side: in the system artifact, replayed
// alone, every @OLD_* and @current_role is NULL and the replay fails (1231 on time_zone,
// #1980).
func isDumpSessionWrapper(line string) bool {
	t := strings.TrimSpace(line)
	if (strings.HasPrefix(t, "/*!") || strings.HasPrefix(t, "/*M!")) && strings.Contains(t, "=@OLD_") {
		return true
	}
	return strings.Contains(t, "mariadb_dump_import_role") || strings.Contains(t, "@current_role") || t == "SET ROLE NONE;"
}

// importRoleBracket are the statements of the account-import role bracket mariadb-dump (11.x)
// puts around the accounts it dumps, one per line, as it writes them. SET ROLE NONE is the one
// not naming the role: the skip is for dumps this client wrote (outside table data, application
// side only), never for SQL files written by hand.
var importRoleBracket = map[string]bool{
	"SELECT COALESCE(CURRENT_ROLE(),'NONE') into @current_role;":          true,
	"CREATE ROLE IF NOT EXISTS mariadb_dump_import_role;":                 true,
	"GRANT mariadb_dump_import_role TO CURRENT_USER();":                   true,
	"SET ROLE mariadb_dump_import_role;":                                  true,
	"SET ROLE NONE;":                                                      true,
	"DROP ROLE mariadb_dump_import_role;":                                 true,
	"/*M!100203 EXECUTE IMMEDIATE CONCAT('SET ROLE ', @current_role) */;": true,
}

// IsImportRoleBracket reports a line that is one of the statements of the account-import role
// bracket (importRoleBracket), whole: a view, routine or row that mentions the role is not one.
// A restore without the accounts leaves the bracket out: on a master its binary log would carry
// GRANT ... TO CURRENT_USER() to the replicas, where the applier is no account.
func IsImportRoleBracket(line string) bool {
	return importRoleBracket[strings.TrimSpace(line)]
}

// systemSchemaDrop matches a DROP DATABASE (or SCHEMA) of a system schema, as mariadb-dump and
// mysqldump write it with --add-drop-database (`/*!40000 DROP DATABASE IF EXISTS `mysql`*/;`).
var systemSchemaDrop = regexp.MustCompile("(?i)^\\s*(/\\*!\\d+\\s+)?DROP\\s+(DATABASE|SCHEMA)\\s+(IF\\s+EXISTS\\s+)?`?(mysql|sys|performance_schema|information_schema)`?\\s*(\\*/)?\\s*;")

// IsSystemSchemaDrop reports a dump line that drops a system schema (mysql, sys,
// performance_schema, information_schema). A restore never replays it: with --all-databases
// --add-drop-database, the dump drops the target's mysql schema, and with --system=users (the
// accounts as statements, replayed only with restore-user) nothing creates its grant tables
// again: the server runs on the accounts it loaded before, and the next start fails on
// mysql.db missing.
func IsSystemSchemaDrop(line string) bool {
	return systemSchemaDrop.MatchString(line)
}

// captureStreamMetadata mirrors the GTID/binlog-position capture in
// SplitDumpLineParser (same regexes, same "source-data=0 disables capture"
// rule), reused rather than reimplemented.
func captureStreamMetadata(line string, sourceDataDisabled *bool, bgtid, bfile, bpos *string) {
	if strings.Contains(strings.ToLower(line), "source-data=0") {
		*sourceDataDisabled = true
		*bgtid, *bfile, *bpos = "", "", ""
		return
	}
	if matches := gtidRegexMariaDB.FindStringSubmatch(line); matches != nil {
		*bgtid = matches[1]
	}
	if matches := gtidRegexMySQL.FindStringSubmatch(line); matches != nil {
		*bgtid = matches[1]
	}
	if matches := binlogRegexMariaDB.FindStringSubmatch(line); matches != nil {
		*bfile, *bpos = matches[1], matches[2]
	}
	if matches := binlogRegexMySQL.FindStringSubmatch(line); matches != nil {
		*bfile, *bpos = matches[1], matches[2]
	}
}
