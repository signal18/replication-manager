// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package misc

import "strings"

// ShellSingleQuote quotes s for a POSIX shell: inside single quotes nothing is interpreted, and
// a single quote is closed, given in double quotes, and reopened.
func ShellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

// ShellExport is one export of an on-premise script's environment (GetSshEnv of the database
// servers and the proxies), its value single-quoted: a password holding a double quote, a
// backslash or a dollar sign is passed as it is, never interpreted.
func ShellExport(name, value string) string {
	return "export " + name + "=" + ShellSingleQuote(value)
}
