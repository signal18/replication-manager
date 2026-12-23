// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package misc

import "strings"

// CredentialUserLabel is how a log line or a state names the user of a credential: by the
// credential's key, never by the user string (F10). The settings API refuses a value without
// its colon; one already stored that way (a config file, a vault, a version written before
// that check) is all user, so its "user" is the secret itself. The label protects those.
func CredentialUserLabel(key string) string {
	return "<" + key + " user>"
}

// DockerImageRepository is the repository of an image reference, lowercase, without its
// tag, its digest or a Docker Hub host: "docker.io/library/mysql:8.4@sha256:..." is
// "library/mysql", "registry.example/team/mysql:8.4" stays "registry.example/team/mysql".
func DockerImageRepository(ref string) string {
	ref = strings.ToLower(strings.TrimSpace(ref))
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	if i := strings.LastIndex(ref, ":"); i >= 0 && !strings.Contains(ref[i:], "/") {
		ref = ref[:i]
	}
	for _, host := range []string{"docker.io/", "index.docker.io/", "registry-1.docker.io/"} {
		ref = strings.TrimPrefix(ref, host)
	}
	return ref
}
