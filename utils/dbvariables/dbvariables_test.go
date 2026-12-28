// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbvariables

import (
	"reflect"
	"testing"
)

const helpExcerpt = `mariadbd  Ver 11.4.5-MariaDB for debian-linux-gnu on x86_64
Usage: mariadbd [OPTIONS]

Default options are read from the following files in the given order:
/etc/my.cnf ~/.my.cnf

  --allow-suspicious-udfs
                      Allows use of user-defined functions (UDFs) consisting of
                      only one symbol xxx() without corresponding xxx_init() or
                      xxx_deinit(). (Defaults to on; use --skip-allow-suspicious-udfs to disable.)
  -h, --datadir=name  Path to the database root directory
  --plugin-load-add=name
                      Optional semicolon-separated list of plugins to load.
  -?, --help          Display this help and exit.

Variables (--variable-name=value)
and boolean options {FALSE|TRUE}                           Value (after reading options)
---------------------------------------------------------- ---------------------
allow-suspicious-udfs                                      FALSE
datadir                                                    /var/lib/mysql/
innodb-buffer-pool-size                                    134217728
rocksdb-block-size                                         4096

To see what values a running MariaDB server is using, type
'mysqladmin variables' instead of 'mariadbd --verbose --help'.
`

func TestParseHelp(t *testing.T) {
	got := ParseHelp(helpExcerpt)
	want := []string{"allow_suspicious_udfs", "datadir", "help", "innodb_buffer_pool_size", "plugin_load_add", "rocksdb_block_size"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseHelp = %v, want %v", got, want)
	}
}

func TestListKnows(t *testing.T) {
	l := Parse("mariadb", "11.4", []byte("# comment\ninnodb_buffer_pool_size\nname_resolve\n\nslave_parallel_threads\nignore_db_dirs\n"))
	if l.Len() != 4 {
		t.Fatalf("Len = %d", l.Len())
	}
	for _, n := range []string{"innodb_buffer_pool_size", "loose-innodb-buffer-pool-size", "INNODB_BUFFER_POOL_SIZE", "skip-name-resolve", "maximum_slave_parallel_threads", "ignore-db-dir"} {
		if !l.Knows(n) {
			t.Errorf("Knows(%q) = false", n)
		}
	}
	for _, n := range []string{"innodb_log_files_in_group", "skip_innodb_log_files_in_group"} {
		if l.Knows(n) {
			t.Errorf("Knows(%q) = true", n)
		}
	}
	for n, want := range map[string]bool{"innodb_log_files_in_group": true, "skip_innodb_x": true, "spider_bka_mode": false, "loose_rocksdb_max_row_locks": false, "slave_x": true} {
		if got := l.Judges(n); got != want {
			t.Errorf("Judges(%q) = %v", n, got)
		}
	}
	var none *List
	if !none.Knows("anything") || none.Len() != 0 || none.Judges("anything") {
		t.Fatal("a nil list must know everything and judge nothing")
	}
}

func TestFileName(t *testing.T) {
	if got := FileName("MariaDB", 10, 6); got != "mariadb-10.6.txt" {
		t.Fatalf("FileName = %q", got)
	}
	if got := FileName("", 10, 6); got != "" {
		t.Fatalf("FileName without flavor = %q", got)
	}
	if got := FileName("MySQL", 0, 0); got != "" {
		t.Fatalf("FileName without version = %q", got)
	}
}

// The owner option of a plugin's options is the plugin's enable option; of the InnoDB ones,
// innodb; none for an option no option of the list prefixes.
func TestListOwnerOption(t *testing.T) {
	l := Parse("mariadb", "11.8", []byte("innodb\ninnodb_buffer_pool_size\nserver_audit\nserver_audit_file_path\nserver_id\nport\n"))
	for name, want := range map[string]string{
		"server_audit_file_path":       "server_audit",
		"loose-server-audit-file-path": "server_audit",
		"innodb_buffer_pool_size":      "innodb",
		"server_id":                    "",
		"port":                         "",
		"server_audit":                 "",
	} {
		if got := l.OwnerOption(name); got != want {
			t.Errorf("OwnerOption(%s) = %q, want %q", name, got, want)
		}
	}
	if (*List)(nil).OwnerOption("x_y") != "" {
		t.Error("nil list: no owner")
	}
}
