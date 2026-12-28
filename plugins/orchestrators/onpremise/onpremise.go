// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

// Package onpremise is the on-premise (SSH) orchestrator backend: the client's own hosts,
// reached over onpremise-ssh. It drives the database services (start, stop, the upgrade
// script; the configuration bootstrap is the configurator's step, cluster/configurator), lists the hosts with their capacity and gives the SSH login of a terminal.
// It sees the cluster only through Host, the servers through orchestrators.Database and the
// services through the handles of its Seam; Orchestrator implements the Service itself
// (orchestrator.go), the database and proxy services, and the cluster keeps the seam
// (cluster/orchestrator_seam_onpremise.go). A VM backend's Service is this one with the VM half
// added (VM, vm.go). Design: doc/implementation/cluster/SERVICE_DESCRIPTION.md section 8.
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
	// StartDatabaseScript is the local script a start sends to db's host (onpremise-ssh-start-db-script,
	// else the one of db's configuration archive for the host's architecture; "" when none).
	StartDatabaseScript(db orchestrators.Database) string
	// UpgradeDatabaseScript is the local script an upgrade sends to db's host
	// (onpremise-ssh-upgrade-db-script, else the one of db's configuration archive for the host's
	// architecture; "" when none).
	UpgradeDatabaseScript(db orchestrators.Database) string
	// RedactGuestOutput masks, in what a script printed on db's host, the secrets its
	// environment gave it (F10).
	RedactGuestOutput(db orchestrators.Database, out string) string
}

// Backend is the on-premise orchestrator of one cluster.
type Backend struct {
	host Host
	name string
}

// NewBackend is the on-premise backend of host, named name.
func NewBackend(host Host, name string) *Backend { return &Backend{host: host, name: name} }

func (b *Backend) Name() string { return b.name }
func (b *Backend) Type() string { return config.ConstOrchestratorOnPremise }

func (b *Backend) Traits() orchestrators.OrchestratorTraits {
	return orchestrators.OrchestratorTraits{HostBySSH: true, UpgradesByScript: true, AlwaysProvisioned: true,
		Delivery: orchestrators.DeliveryNone}
}

// connect opens the SSH connection to db's host for a provisioning or a script.
func (b *Backend) connect(db orchestrators.Database) (*sshcli.Client, error) {
	if db == nil {
		return nil, errors.New("OnPremise provisioning failed no server instance")
	}
	return hostsession.Dial(b.host.SSH(), db.GetHost())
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

	cmd := b.host.UpgradeDatabaseScript(db)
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

	cmd := b.host.StartDatabaseScript(db)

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
