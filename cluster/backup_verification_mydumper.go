// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	stdgzip "compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/klauspost/compress/zstd"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// mydumper verification of a backup kept in its archive (backup_verification_archive.go).
//
// integrity (verifyMydumperIntegrity): the folder is opened (decrypted, its HMAC checked first,
// when encrypted); the metadata is finished ("Finished dump at"), a table file exists, and the
// position the restore reads (JobMyLoaderParseMeta) is the recorded one, GTID included; then every
// dump file (.sql, .sql.gz, .sql.zst) is read to its end: a compressed file is checked by its
// format's checksum, a plain file is only read, as mydumper writes no size or digest of its
// files. It is not a SQL parse and not a restore.
//
// restore (loadMydumperForVerification): the files' SQL is loaded in-process by the loader the
// mysqldump and splitdump test restores use, with mydumper's statement boundary (a line that ends
// with ";" and nothing after it, as myloader: the bodies of triggers, routines and events carry no
// DELIMITER and their inner statements end in "; "), in the order myloader documents (schemas,
// tables and sequences, data, then triggers, routines and events, then views), and the rows and
// objects of the result are compared with what the files hold (statement and row counts).
//
// It is not myloader, and its verdict is not myloader's: no threads, no session settings of
// myloader, no --checksum (the checksums of the metadata are not compared), no per-table row count
// of the metadata, no CHANGE SOURCE; the system schemas (mysql, sys, ...) are not loaded, as the
// reseed of a fresh node does not load them. Two folders the product's myloader restore does not
// support fail at this level, with nothing loaded, instead of passing: a schema with no -schema-create
// file (MYDUMPER_INTERNAL_LOAD_ANALYSIS.md, read from myloader 0.17.1; not run here), and a folder
// taken with mydumper's LOAD DATA format (.dat files: no statement of it would load rows). The
// result states the other limits.

// the compression suffixes of a mydumper file
const mydumperCompression = `(?:\.gz|\.zst)?`

var (
	mydumperSchemaCreateFile   = regexp.MustCompile(`^(.+)-schema-create\.sql` + mydumperCompression + `$`)
	mydumperSchemaPostFile     = regexp.MustCompile(`^(.+)-schema-post\.sql` + mydumperCompression + `$`)
	mydumperSchemaViewFile     = regexp.MustCompile(`^(.+?)\..+-schema-view\.sql` + mydumperCompression + `$`)
	mydumperSchemaTriggerFile  = regexp.MustCompile(`^(.+?)\..+-schema-triggers\.sql` + mydumperCompression + `$`)
	mydumperSchemaSequenceFile = regexp.MustCompile(`^(.+?)\..+-schema-sequence\.sql` + mydumperCompression + `$`)
	mydumperSchemaTableFile    = regexp.MustCompile(`^(.+?)\..+-schema\.sql` + mydumperCompression + `$`)
	mydumperDataFile           = regexp.MustCompile(`^(.+?)\..+\.sql` + mydumperCompression + `$`)
	// the data of a backup taken with mydumper's LOAD DATA format (--load-data, --csv)
	mydumperLoadDataFile = regexp.MustCompile(`^(.+?)\..+\.(?:dat|csv)` + mydumperCompression + `$`)
)

// the load order of the files of a mydumper folder
const (
	mydumperPhaseSchemaCreate = iota
	mydumperPhaseTable
	mydumperPhaseData
	mydumperPhaseTrigger
	mydumperPhasePost
	mydumperPhaseView
)

// mydumperDumpFile is a dump file of a mydumper folder.
type mydumperDumpFile struct {
	name     string
	schema   string
	phase    int
	loadData bool // a LOAD DATA data file (.dat, .csv): no SQL
}

// classifyMydumperFile returns what a file of a mydumper folder is, ok false for a file that is
// not part of the load (metadata, a renamed .skip file, anything else).
func classifyMydumperFile(name string) (mydumperDumpFile, bool) {
	for _, c := range []struct {
		re    *regexp.Regexp
		phase int
	}{
		{mydumperSchemaCreateFile, mydumperPhaseSchemaCreate},
		{mydumperSchemaPostFile, mydumperPhasePost},
		{mydumperSchemaViewFile, mydumperPhaseView},
		{mydumperSchemaTriggerFile, mydumperPhaseTrigger},
		{mydumperSchemaSequenceFile, mydumperPhaseTable},
		{mydumperSchemaTableFile, mydumperPhaseTable},
		{mydumperDataFile, mydumperPhaseData},
		{mydumperLoadDataFile, mydumperPhaseData},
	} {
		if m := c.re.FindStringSubmatch(name); m != nil {
			return mydumperDumpFile{name: name, schema: m[1], phase: c.phase, loadData: c.re == mydumperLoadDataFile}, true
		}
	}
	return mydumperDumpFile{}, false
}

// mydumperDumpFiles lists the dump files of dir in load order.
func mydumperDumpFiles(dir string) ([]mydumperDumpFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []mydumperDumpFile
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if f, ok := classifyMydumperFile(e.Name()); ok {
			files = append(files, f)
		}
	}
	sort.SliceStable(files, func(i, j int) bool {
		if files[i].phase != files[j].phase {
			return files[i].phase < files[j].phase
		}
		return files[i].name < files[j].name
	})
	return files, nil
}

// openDumpFile opens a dump file, decompressing it by its suffix (.gz, .zst), or by the gzip
// magic of a file without one. Close releases the decompressor and the file.
func openDumpFile(path string) (io.ReadCloser, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(path, ".zst") {
		zr, err := zstd.NewReader(f)
		if err != nil {
			f.Close()
			return nil, err
		}
		return &dumpFileReader{Reader: zr, closers: []func(){zr.Close, func() { f.Close() }}}, nil
	}
	if strings.HasSuffix(path, ".gz") {
		// by its name: a .gz file that is not gzip is damaged, not plain text
		gr, err := stdgzip.NewReader(f)
		if err != nil {
			f.Close()
			return nil, err
		}
		return &dumpFileReader{Reader: gr, closers: []func(){func() { gr.Close() }, func() { f.Close() }}}, nil
	}
	r, closeGz, err := gunzipIfCompressed(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	return &dumpFileReader{Reader: r, closers: []func(){closeGz, func() { f.Close() }}}, nil
}

type dumpFileReader struct {
	io.Reader
	closers []func()
}

func (d *dumpFileReader) Close() error {
	for _, c := range d.closers {
		c()
	}
	return nil
}

// verifyMydumperIntegrity is the integrity level of a mydumper backup: see the contract above.
func (server *ServerMonitor) verifyMydumperIntegrity(meta *backupmgr.BackupMetadata) ([]string, error) {
	cluster := server.ClusterGroup
	var notes []string
	dir, cleanup, err := cluster.resolveRestoreArtifactPath(meta.Dest)
	if err != nil {
		return notes, fmt.Errorf("open mydumper folder %s: %w", meta.Dest, err)
	}
	defer cleanup()
	if err := cluster.checkStagedMydumper(meta, dir); err != nil {
		return notes, err
	}
	files, err := mydumperDumpFiles(dir)
	if err != nil {
		return notes, err
	}
	if len(files) == 0 {
		return notes, fmt.Errorf("no dump file (.sql, .sql.gz, .sql.zst) in %s", filepath.Base(meta.Dest))
	}
	var bytesRead int64
	compressed, plain, loadData := 0, 0, 0
	for _, f := range files {
		if f.loadData {
			loadData++
		}
		rc, err := openDumpFile(filepath.Join(dir, f.name))
		if err != nil {
			return notes, fmt.Errorf("%s: %w", f.name, err)
		}
		n, err := io.Copy(io.Discard, rc)
		rc.Close()
		if err != nil {
			return notes, fmt.Errorf("%s: %w", f.name, err)
		}
		bytesRead += n
		if strings.HasSuffix(f.name, ".gz") || strings.HasSuffix(f.name, ".zst") {
			compressed++
		} else {
			plain++
		}
	}
	notes = append(notes, fmt.Sprintf("mydumper folder: finished metadata, position, table file, %d file(s) read to their end (%d bytes)", len(files), bytesRead))
	if missing := schemasWithoutCreateFile(files, nil); len(missing) > 0 {
		notes = append(notes, "no -schema-create file for schema(s) "+strings.Join(missing, ", ")+": the product's myloader restore does not support such a folder; the restore level fails it")
	}
	if loadData > 0 {
		notes = append(notes, fmt.Sprintf("%d LOAD DATA file(s) (.dat, .csv): read to their end only; the restore level does not load this format", loadData))
	}
	if plain > 0 {
		notes = append(notes, fmt.Sprintf("%d plain file(s) carry no checksum: a truncated one is not detected (mydumper records no file size or digest); %d compressed file(s) were checked by their checksum", plain, compressed))
	}
	return notes, nil
}

// schemasWithoutCreateFile lists the schemas of the folder (the system schemas and the ones
// replication-manager keeps out of a load excepted) that have files and no <schema>-schema-create file.
func schemasWithoutCreateFile(files []mydumperDumpFile, skip map[string]bool) []string {
	has, want := map[string]bool{}, map[string]bool{}
	for _, f := range files {
		if backupVerificationSystemSchemas[strings.ToLower(f.schema)] || skip[f.schema] {
			continue
		}
		want[f.schema] = true
		if f.phase == mydumperPhaseSchemaCreate {
			has[f.schema] = true
		}
	}
	var missing []string
	for _, sch := range sortedKeys(want) {
		if !has[sch] {
			missing = append(missing, sch)
		}
	}
	return missing
}

// loadMydumperForVerification loads the files of a mydumper folder, plain or encrypted, in
// myloader's order. See the contract above.
func (server *ServerMonitor) loadMydumperForVerification(l *backupVerificationLoad, path string) error {
	cluster := server.ClusterGroup
	dir, cleanup, err := cluster.resolveRestoreArtifactPath(path)
	if err != nil {
		return err
	}
	defer cleanup()
	files, err := mydumperDumpFiles(dir)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("no dump file (.sql, .sql.gz, .sql.zst) in %s", filepath.Base(path))
	}
	for _, f := range files {
		if f.loadData {
			return fmt.Errorf("%s is a LOAD DATA file: a folder taken with mydumper's LOAD DATA format (.dat, .csv) can not be loaded by this test restore (its SQL files carry no rows); only myloader restores it", f.name)
		}
	}
	l.scan = forEachMydumperStatement
	l.notes = append(l.notes, "mydumper folder loaded in-process, not by myloader: no threads, no myloader session settings, no --checksum, no row counts of the metadata (a myloader restore may still fail, or succeed where this one failed)")
	// a schema of the folder with no -schema-create file: the product restores a mydumper folder with
	// myloader, which does not support it (MYDUMPER_INTERNAL_LOAD_ANALYSIS.md, read from myloader
	// 0.17.1), so it is not reported as a restore that passed. Nothing is loaded.
	if missing := schemasWithoutCreateFile(files, l.skipSchemas); len(missing) > 0 {
		return fmt.Errorf("no -schema-create file for schema(s) %s: the product's myloader restore does not support a mydumper folder without it, so this folder is not a restorable backup (nothing was loaded)", strings.Join(missing, ", "))
	}
	left := map[string]bool{}
	for _, f := range files {
		if backupVerificationSystemSchemas[strings.ToLower(f.schema)] {
			left[f.schema] = true
			continue
		}
		if l.skipSchemas[f.schema] {
			continue // replication-manager's own state, not data
		}
		if f.phase != mydumperPhaseSchemaCreate {
			// myloader's session: the schema of the file, as the file has no USE
			query, err := dbhelper.UseDatabaseConn(l.ctx, l.conn, l.ver, f.schema)
			l.logSQL(query, err, config.LvlDbg, "Backup verification could not use %s: %s", f.schema, err)
			if err != nil {
				return fmt.Errorf("%s: %w", f.name, err)
			}
		}
		if err := l.loadFile(filepath.Join(dir, f.name), f.schema); err != nil {
			return fmt.Errorf("%s: %w", f.name, err)
		}
	}
	if len(left) > 0 {
		names := make([]string, 0, len(left))
		for n := range left {
			names = append(names, n)
		}
		sort.Strings(names)
		l.notes = append(l.notes, "system schema(s) of the folder not loaded, as the reseed of a fresh node does not: "+strings.Join(names, ", "))
	}
	return nil
}

// forEachMydumperStatement segments the SQL of a mydumper file: a statement ends at a line that ends
// with the delimiter and nothing after it (see forEachDumpStatement).
func forEachMydumperStatement(r io.Reader, emit func(string) error) error {
	return forEachDumpStatement(r, true, emit)
}
