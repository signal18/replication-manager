// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

// Package onpremise is the on-premise (SSH) orchestrator backend: the client's own hosts,
// reached over onpremise-ssh. It drives the database services (bootstrap, start, stop, the
// upgrade script), lists the hosts with their capacity and gives the SSH login of a terminal.
// It sees the cluster only through Host and the servers through orchestrators.Database; the
// cluster's adapter (cluster/orchestrator_onpremise.go) wires it to the Orchestrator
// interface. The proxy services of the on-premise backend are still in the cluster package
// (prov_onpremise_prx.go): they branch on the proxy kinds and move with the proxies'
// on-premise capability. Design: doc/implementation/cluster/ORCHESTRATOR_INTERFACE.md 17.
package onpremise

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"

	sshcli "github.com/helloyi/go-sshclient"
	"github.com/signal18/replication-manager/cluster/hostsession"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/utils/misc"
)

// Host is the cluster as the on-premise backend sees it.
type Host interface {
	orchestrators.Host
	// SSH is the SSH login to the hosts (onpremise-ssh-*, the connect and exec timeouts).
	SSH() hostsession.Config
	// Databases are the cluster's database servers, in the cluster's order (a node's id is its
	// index); a nil entry is a slot without a server.
	Databases() []orchestrators.Database
	// HaveDBTag tells whether the cluster's database tags include tag (linux, rpm, package).
	HaveDBTag(tag string) bool
	// StartDatabaseScript is the local script a start sends to the host (onpremise-ssh-start-db-script,
	// else the built-in one).
	StartDatabaseScript() string
	// UpgradeDatabaseScript is the local script an upgrade sends to the host
	// (onpremise-ssh-upgrade-db-script, else the built-in one).
	UpgradeDatabaseScript() string
	// BootstrapCommand is the shell command that fetches the bootstrap at path from
	// replication-manager (the main URL, then the DR ones) and runs it.
	BootstrapCommand(path string) string
	// RedactGuestOutput masks, in what a script printed on db's host, the secrets its
	// environment gave it (F10).
	RedactGuestOutput(db orchestrators.Database, out string) string
}

// Backend is the on-premise orchestrator of one cluster.
type Backend struct {
	host Host
	name string
}

// New is the on-premise backend of host, named name.
func New(host Host, name string) *Backend { return &Backend{host: host, name: name} }

func (b *Backend) Name() string { return b.name }
func (b *Backend) Type() string { return config.ConstOrchestratorOnPremise }

func (b *Backend) Traits() orchestrators.OrchestratorTraits {
	return orchestrators.OrchestratorTraits{HostBySSH: true, UpgradesByScript: true, AlwaysProvisioned: true}
}

// connect opens the SSH connection to db's host for a provisioning or a script.
func (b *Backend) connect(db orchestrators.Database) (*sshcli.Client, error) {
	if db == nil {
		return nil, errors.New("OnPremise provisioning failed no server instance")
	}
	return hostsession.Dial(b.host.SSH(), db.GetHost())
}

// ProvisionDatabase runs the bootstrap of a database server over SSH; it returns its error.
// The VM of a backend that drives the hosts is the adapter's step before it.
func (b *Backend) ProvisionDatabase(db orchestrators.Database) error {
	client, err := b.connect(db)
	if err != nil {
		b.host.Log(config.LvlErr, "OnPremise provision database failed to connect : %s", err)
		return err
	}
	defer client.Close()
	redact := func(out string) string { return b.host.RedactGuestOutput(db, out) }
	return RunBootstrap(b.host, client, db.GetURL(), db.GetSshEnv(), BootstrapPath("mariadb", b.host.HaveDBTag), b.host.BootstrapCommand, redact)
}

// BootstrapPath is the on-premise bootstrap of a service type (mariadb, proxysql, haproxy)
// under static/configurator/onpremise: repository/debian/<type>, repository/redhat/<type>
// with the rpm database tag, package/linux/<type> with the package tag. One path: the rpm and
// package variants used to be appended to the debian command instead of replacing it.
func BootstrapPath(typ string, haveDBTag func(tag string) bool) string {
	path := "repository/debian/" + typ
	if haveDBTag("rpm") {
		path = "repository/redhat/" + typ
	}
	if haveDBTag("package") {
		path = "package/linux/" + typ
	}
	return path
}

// RunBootstrap runs, on the host client is connected to, the on-premise bootstrap of path
// (BootstrapPath), the one way for a database server and a proxy: the bootstrap is downloaded
// from replication-manager by the command command(path) builds (the main URL, then the DR
// ones), and run with the environment env (the service's GetSshEnv). The environment and the
// command go to one shell, on its input (as RunScript and the start script do): exported in a
// first session, it was gone in the session that ran the bootstrap, which then stopped at its
// check of REPLICATION_MANAGER_URL; on the input, the secrets never show in the host's process
// list. The output is logged through redact (F10: a bootstrap may trace its commands, the
// credentials among them), the last lines of the error output on a failure, returned with it.
func RunBootstrap(log orchestrators.Host, client *sshcli.Client, url string, env string, path string, command func(path string) string, redact func(string) string) error {
	cmd := command(path)
	in := io.MultiReader(strings.NewReader(env), strings.NewReader(cmd+"\n"))
	var stdout, stderr bytes.Buffer
	if err := client.Shell().SetStdio(in, &stdout, &stderr).Start(); err != nil {
		last := redact(misc.LastLines(stderr.String(), 15))
		log.Log(config.LvlErr, "OnPremise provisioning of %s failed: %s, last output: %s", url, err, last)
		return fmt.Errorf("%w, last output: %s", err, last)
	}
	log.Log(config.LvlInfo, "OnPremise Provisioning of %s done: %s", url, redact(misc.LastLines(stdout.String(), 5)))
	return nil
}

// StopDatabase stops the database with a SQL shutdown: the host keeps no service manager of
// replication-manager's.
func (b *Backend) StopDatabase(db orchestrators.Database) error {
	//s.JobServerStop() need an agent or ssh to trigger this
	db.Shutdown()
	return nil
}

// UpgradeDatabase runs the ssh upgrade script, which handles stop -> package upgrade -> start
// -> mariadb-upgrade internally but doesn't itself set innodb_fast_shutdown=0 first -- unlike
// StopDatabaseServiceClean (the container-orchestrator upgrade path's stop step, via
// rollingUpgradeStopUpdateStart), so that SQL preamble (PrepareScriptUpgrade) is run here
// instead, on the still-live connection before the script's own stop happens.
func (b *Backend) UpgradeDatabase(db orchestrators.Database) error {
	b.host.Log(config.LvlInfo, "OnPremise upgrade database via ssh script")

	db.PrepareScriptUpgrade()

	cmd := b.host.UpgradeDatabaseScript()
	out, errOut, err := b.runGuestScript(db, cmd)
	// the script may trace its commands, the credentials of its environment among them (F10)
	out, errOut = b.host.RedactGuestOutput(db, out), b.host.RedactGuestOutput(db, errOut)
	if err != nil {
		b.host.Log(config.LvlErr, "OnPremise upgrade database via ssh script %s failed: %s %s", cmd, err, errOut)
		return err
	}

	b.host.Log(config.LvlInfo, "OnPremise upgrade script: %s, out: %s, err: %s", cmd, out, errOut)

	return nil
}

// runGuestScript runs a local script file in a shell on db's host over the SSH session, its
// input prefixed with the server's environment (GetSshEnv, which the output never echoes). It
// returns the script's stdout and stderr.
func (b *Backend) runGuestScript(db orchestrators.Database, script string) (string, string, error) {
	client, err := b.connect(db)
	if err != nil {
		return "", "", err
	}
	defer client.Close()
	return hostsession.RunScript(client, db.GetSshEnv(), script)
}

// StartDatabase sends the start script to db's host; a failure of the script is logged, not
// returned (the monitor sees whether the database comes up).
func (b *Backend) StartDatabase(db orchestrators.Database) error {

	db.SetWaitStartCookie()
	b.host.Log(config.LvlInfo, "OnPremise start database via ssh script")
	client, err := b.connect(db)
	if err != nil {
		b.host.Log(config.LvlErr, "OnPremise start database via ssh failed : %s", err)
		return err
	}
	defer client.Close()

	cmd := b.host.StartDatabaseScript()

	filerc, err := os.Open(cmd)
	if err != nil {
		b.host.Log(config.LvlErr, "OnPremise start database via ssh script %s failed: %s", cmd, err)
		return errors.New("can't open script")
	}

	defer filerc.Close()
	buf := new(bytes.Buffer)
	buf.ReadFrom(filerc)

	buf2 := strings.NewReader(db.GetSshEnv())
	r := io.MultiReader(buf2, buf)

	var (
		stdout bytes.Buffer
		stderr bytes.Buffer
	)
	// the built-in start script traces its commands (set -x), its login among them: masked (F10)
	startErr := client.Shell().SetStdio(r, &stdout, &stderr).Start()
	out, errOut := b.host.RedactGuestOutput(db, stdout.String()), b.host.RedactGuestOutput(db, stderr.String())
	if startErr != nil {
		b.host.Log(config.LvlWarn, "OnPremise start database via ssh script %s", errOut)
	}

	b.host.Log(config.LvlInfo, "OnPremise start script: %s ,out: %s ,err: %s", cmd, out, errOut)

	return nil
}

// NodeCommands read a database host's capacity: cores, kernel, memory (kB) and CPU frequency
// (MHz), one command each, as before: the commands a user runs by hand to see what the node list reads (F11).
var NodeCommands = []string{
	"cat /proc/cpuinfo | grep 'cpu cores' | wc -l | awk '{print $1}'",
	"uname -r",
	"cat /proc/meminfo | grep -i  MemTotal | awk '{print $2}'",
	"cat /proc/cpuinfo | grep 'cpu MHz' | head -n 1 | awk '{print $4}'",
}

var number = regexp.MustCompile("[0-9]+")

// firstNumber is the first number in a command output, 0 when it has none (no "cpu MHz" line
// on an arm64 host): a missing line never panics the monitor.
func firstNumber(out string) int64 {
	i, _ := strconv.ParseInt(number.FindString(out), 10, 64)
	return i
}

// Nodes lists the database hosts with their capacity, read over SSH (hostsession.Run: every
// connection and command bounded). It runs off the monitoring tick (initOrchetratorNodes). A
// host that cannot be read is left out of the list and named in the returned error, the others
// are listed (#2532: a result sent on the old shared channel, with no reader, blocked the
// monitor's goroutine at the first host it could not read).
func (b *Backend) Nodes() ([]orchestrators.Agent, error) {
	servers := b.host.Databases()
	var cmds []string
	if b.host.HaveDBTag("linux") {
		cmds = NodeCommands
	}
	ssh := b.host.SSH()
	// the hosts are read together, like the check of the tick: the read lasts one host's bounds,
	// not their sum, so a few silent hosts do not hold inInitNodes (and tickWG) for minutes
	type nodeRead struct {
		outs []string
		err  error
	}
	reads := make([]*nodeRead, len(servers))
	var wg sync.WaitGroup
	for id, server := range servers {
		if server == nil {
			continue
		}
		reads[id] = &nodeRead{}
		wg.Add(1)
		go func(r *nodeRead, host string) {
			defer wg.Done()
			r.outs, r.err = hostsession.Run(ssh, host, cmds...)
		}(reads[id], server.GetHost())
	}
	wg.Wait()
	var agents []orchestrators.Agent
	var failed []string
	for id, server := range servers {
		r := reads[id]
		if r == nil {
			continue
		}
		if r.err != nil {
			failed = append(failed, server.GetURL()+": "+r.err.Error())
			continue
		}
		agent := orchestrators.Agent{Id: strconv.Itoa(id), HostName: server.GetName()}
		// without the linux tag no command runs (outs is empty): the host is listed by its name
		if len(r.outs) == len(NodeCommands) {
			agent.OsName = "linux"
			agent.CpuCores = firstNumber(r.outs[0])
			agent.OsKernel = strings.TrimSpace(r.outs[1])
			agent.MemBytes = firstNumber(r.outs[2]) / 1024
			agent.CpuFreq = firstNumber(r.outs[3])
		}
		agents = append(agents, agent)
	}
	if len(failed) > 0 {
		return agents, fmt.Errorf("on-premise SSH could not read %d host(s): %s", len(failed), strings.Join(failed, "; "))
	}
	return agents, nil
}

// TerminalCommand is the SSH login on the service's host, as server_tty.go builds it.
func (b *Backend) TerminalCommand(req orchestrators.TerminalRequest) orchestrators.TerminalCommand {
	ssh := b.host.SSH()
	return orchestrators.TerminalCommand{
		Host:     req.Host,
		Port:     strconv.Itoa(ssh.Port),
		Username: ssh.User,
		Password: ssh.Password,
		Key:      ssh.KeyPath,
	}
}
