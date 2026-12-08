// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Stephane Varoqui <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package config

import (
	"strings"
	"testing"
)

// A served cnf file never shows a secret: s3_secret_key, s3_access_key (loose_ or not), a password;
// the other variables and the comments are kept (F10).
func TestRedactCnfContent(t *testing.T) {
	in := "[mysqld]\n# agreed:accepted\nloose_s3_secret_key=abcSECRET\ns3_access_key = AKIAXYZ\nloose_rocksdb_max_open_files=-1\nkey_buffer_size=8M\nwsrep_sst_auth=root:pw\n"
	out := RedactCnfContent(in)
	for _, leak := range []string{"abcSECRET", "AKIAXYZ", "root:pw"} {
		if strings.Contains(out, leak) {
			t.Fatalf("%s leaks in:\n%s", leak, out)
		}
	}
	for _, kept := range []string{"# agreed:accepted", "loose_rocksdb_max_open_files=-1", "key_buffer_size=8M", "loose_s3_secret_key=" + RedactedValue} {
		if !strings.Contains(out, kept) {
			t.Fatalf("%s missing in:\n%s", kept, out)
		}
	}
	if !IsSecretVariableName("%%ENV:SVC_CONF_ENV_MYSQL_ROOT_PASSWORD%%") || IsSecretVariableName("innodb_buffer_pool_size") {
		t.Fatal("IsSecretVariableName")
	}
}
