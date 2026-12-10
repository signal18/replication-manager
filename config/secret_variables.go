// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Stephane Varoqui <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package config

import (
	"strings"
)

// RedactedValue replaces the value of a secret variable in what repman shows or logs (F10).
const RedactedValue = "<redacted>"

// secretVariableTokens: a configuration variable whose name holds one of them carries a
// credential (s3_secret_key, s3_access_key, a password, a TLS key or certificate path).
var secretVariableTokens = []string{
	"password",
	"passwd",
	"secret",
	"token",
	"ssl_key",
	"ssl_cert",
	"ssl_ca",
	"private_key",
	"access_key",
	"secret_key",
	"api_key",
}

// IsSecretVariableName tells whether a database variable (or a configurator token such as
// %%ENV:SVC_CONF_ENV_MYSQL_ROOT_PASSWORD%%) holds a secret: its value is never shown, in a log, a
// config file served by the API or the GUI (F10). "-" reads as "_", a loose_ prefix is ignored.
func IsSecretVariableName(name string) bool {
	normalized := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(name), "-", "_"))
	normalized = strings.TrimPrefix(normalized, "loose_")
	for _, token := range secretVariableTokens {
		if strings.Contains(normalized, token) {
			return true
		}
	}
	// MySQL/MariaDB authentication settings often end with "_auth" (wsrep_sst_auth)
	return strings.HasSuffix(normalized, "_auth")
}

// RedactCnfContent returns a configuration file's content with the value of every secret
// variable (IsSecretVariableName) replaced by RedactedValue: what the API serves of a cnf file
// (the preserved, delta and agreed files of a server). Comments, sections and other lines are
// kept as they are.
func RedactCnfContent(content string) string {
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") || strings.HasPrefix(trimmed, "[") {
			continue
		}
		name, _, ok := strings.Cut(line, "=")
		if ok && IsSecretVariableName(name) {
			lines[i] = name + "=" + RedactedValue
		}
	}
	return strings.Join(lines, "\n")
}
