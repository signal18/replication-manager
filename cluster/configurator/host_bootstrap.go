// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"bytes"
	"fmt"
	"io"
	"strings"

	sshcli "github.com/helloyi/go-sshclient"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
)

// The configuration step of a service on a host (on-premise, a VM): the bootstrap script fetches
// the configuration the configurator generated for the service, puts it in place and restarts
// the service. It is the configurator's output applied to the host, not an orchestrator action:
// the common code runs it after the orchestrator's provision (SERVICE_DESCRIPTION.md section 8).
// A container gets the same archive through its init container.

// HostBootstrapPath is the bootstrap of a service type (mariadb, proxysql, haproxy) under
// static/configurator/onpremise: repository/debian/<type>, repository/redhat/<type> with the
// rpm database tag, package/linux/<type> with the package tag. One path: the rpm and package
// variants used to be appended to the debian command instead of replacing it.
func (configurator *Configurator) HostBootstrapPath(typ string) string {
	path := "repository/debian/" + typ
	if configurator.HaveTag(TypeDB, "rpm") {
		path = "repository/redhat/" + typ
	}
	if configurator.HaveTag(TypeDB, "package") {
		path = "package/linux/" + typ
	}
	return path
}

// RunHostBootstrap runs, on the host client is connected to, the bootstrap of path
// (HostBootstrapPath), the one way for a database server and a proxy: the bootstrap is downloaded
// from replication-manager by the command command(path) builds (the main URL, then the DR ones),
// and run with the environment env (the service's GetSshEnv). The environment and the command go
// to one shell, on its input: exported in a first session, it was gone in the session that ran the
// bootstrap, which then stopped at its check of REPLICATION_MANAGER_URL; on the input, the secrets
// never show in the host's process list. The output is logged through redact (F10: a bootstrap may
// trace its commands, the credentials among them), the last lines of the error output on a
// failure, returned with it.
func RunHostBootstrap(log func(level string, format string, args ...interface{}), client *sshcli.Client, url string, env string, path string, command func(path string) string, redact func(string) string) error {
	cmd := command(path)
	in := io.MultiReader(strings.NewReader(env), strings.NewReader(cmd+"\n"))
	var stdout, stderr bytes.Buffer
	if err := client.Shell().SetStdio(in, &stdout, &stderr).Start(); err != nil {
		last := redact(misc.LastLines(stderr.String(), 15))
		log(config.LvlErr, "OnPremise provisioning of %s failed: %s, last output: %s", url, err, last)
		return fmt.Errorf("%w, last output: %s", err, last)
	}
	log(config.LvlInfo, "OnPremise Provisioning of %s done: %s", url, redact(misc.LastLines(stdout.String(), 5)))
	return nil
}
