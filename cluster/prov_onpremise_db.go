package cluster

import (
	"bytes"
	"errors"
	"fmt"
	"github.com/signal18/replication-manager/cluster/configurator"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/helloyi/go-sshclient"
	sshcli "github.com/helloyi/go-sshclient"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
	"golang.org/x/crypto/ssh"
)

func (cluster *Cluster) OnPremiseGetSSHKey() string {

	// repmanuser := os.Getenv("HOME")
	// if repmanuser == "" {
	// 	repmanuser = "/root"
	// 	if user != "root" {
	// 		repmanuser = "/home/" + user
	// 	}
	// }
	if cluster.Conf.OnPremiseSSHPrivateKey != "" {
		return cluster.Conf.OnPremiseSSHPrivateKey
	}
	home := ""
	if cluster.OsUser != nil {
		home = cluster.OsUser.HomeDir
	}
	return home + "/.ssh/id_rsa"
}

func (cluster *Cluster) OnPremiseConnect(server *ServerMonitor) (*sshclient.Client, error) {
	if server == nil {
		return nil, errors.New("OnPremise provisioning failed no server instance")
	}
	// if cluster.IsInFailover() {
	// 	return nil, errors.New("OnPremise provisioning cancel during failover")
	// }
	return cluster.onPremiseDial(server.Host)
}

// onPremiseDial opens the on-premise SSH connection to host for a provisioning, a job or a
// script: the client configuration of onPremiseSSHClientConfig, the TCP connect bounded by
// db-servers-connect-timeout. The monitor never uses it: OnPremiseSSHRun bounds the handshake
// and the commands too.
func (cluster *Cluster) onPremiseDial(host string) (*sshclient.Client, error) {
	cfg, key, err := cluster.onPremiseSSHClientConfig()
	if err != nil {
		return nil, err
	}
	client, err := sshcli.Dial("tcp", cluster.onPremiseSSHAddr(host), cfg)
	if err != nil {
		return nil, fmt.Errorf("OnPremise Provisioning via SSH %s %s", err.Error(), key)
	}
	return client, nil
}

// onPremiseSSHAddr is the SSH address of a host: onpremise-ssh-port, an IPv6 address in brackets.
func (cluster *Cluster) onPremiseSSHAddr(host string) string {
	return net.JoinHostPort(misc.Unbracket(host), strconv.Itoa(cluster.Conf.OnPremiseSSHPort))
}

// onPremiseSSHClientConfig is the SSH client configuration of the on-premise orchestrator, the one
// every on-premise SSH connection uses: the user of onpremise-ssh-credential with its password, or
// with the private key (onpremise-ssh-private-key, else ~/.ssh/id_rsa of the repman user) when the
// password is empty; the host key is not checked; the TCP connect is bounded by
// db-servers-connect-timeout. It returns the key path too, named in the dial errors as before. An
// error when onpremise-ssh is off or the key cannot be read.
func (cluster *Cluster) onPremiseSSHClientConfig() (*ssh.ClientConfig, string, error) {
	if !cluster.Conf.OnPremiseSSH {
		return nil, "", errors.New("onpremise-ssh disable ")
	}
	user, password := misc.SplitPair(cluster.Conf.GetDecryptedValue("onpremise-ssh-credential"))
	key := cluster.OnPremiseGetSSHKey()
	cfg := &ssh.ClientConfig{
		User:            user,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         cluster.onPremiseSSHConnectTimeout(),
	}
	if password != "" {
		cfg.Auth = []ssh.AuthMethod{ssh.Password(password)}
		return cfg, key, nil
	}
	data, err := os.ReadFile(key)
	if err != nil {
		return nil, key, fmt.Errorf("OnPremise Provisioning via SSH %s %s", err.Error(), key)
	}
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return nil, key, fmt.Errorf("OnPremise Provisioning via SSH %s %s", err.Error(), key)
	}
	cfg.Auth = []ssh.AuthMethod{ssh.PublicKeys(signer)}
	return cfg, key, nil
}

// onPremiseSSHConnectTimeout bounds an on-premise SSH connection: db-servers-connect-timeout, the
// connect timeout to the database hosts (5 s when unset).
func (cluster *Cluster) onPremiseSSHConnectTimeout() time.Duration {
	return cluster.dbConnectTimeout()
}

// dbConnectTimeout is db-servers-connect-timeout, the connect timeout to the database hosts (5 s when
// unset). It also bounds every call of the monitoring tick that a partition can block (the candidate
// election's ping, the errant transaction check, the minority fail-safe): no call of the tick waits
// for the pool's read timeout (db-servers-read-timeout, an hour by default).
func (cluster *Cluster) dbConnectTimeout() time.Duration {
	if cluster.Conf.Timeout > 0 {
		return time.Duration(cluster.Conf.Timeout) * time.Second
	}
	return 5 * time.Second
}

// onPremiseSSHExecTimeout bounds one command the monitor runs over on-premise SSH:
// db-servers-exec-timeout (10 s when unset).
func (cluster *Cluster) onPremiseSSHExecTimeout() time.Duration {
	if cluster.Conf.ExecTimeout > 0 {
		return time.Duration(cluster.Conf.ExecTimeout) * time.Second
	}
	return 10 * time.Second
}

// onPremiseSSHOutputMax caps the standard output the monitor reads from one command (F4): the node
// commands print a few bytes; a host that prints more fails the read instead of filling memory.
const onPremiseSSHOutputMax = 64 << 10

// OnPremiseSSHRun runs commands on host over one on-premise SSH connection, for the monitor: the
// TCP connect, the handshake and the authentication within db-servers-connect-timeout, then each
// command within db-servers-exec-timeout (deadlines on the connection, so a host that accepts the
// connection and never answers fails the call too, and so does a command silent for longer). It
// returns the standard output of each command, at most onPremiseSSHOutputMax bytes. Without
// commands it checks that the connection and the authentication succeed. Nothing is left running
// past these bounds (#2532).
func (cluster *Cluster) OnPremiseSSHRun(host string, cmds ...string) ([]string, error) {
	cfg, _, err := cluster.onPremiseSSHClientConfig()
	if err != nil {
		return nil, err
	}
	addr := cluster.onPremiseSSHAddr(host)
	conn, err := net.DialTimeout("tcp", addr, cfg.Timeout)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(cfg.Timeout)); err != nil {
		return nil, err
	}
	sshConn, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		return nil, err
	}
	client := ssh.NewClient(sshConn, chans, reqs)
	defer client.Close()
	outs := make([]string, 0, len(cmds))
	for _, cmd := range cmds {
		if err := conn.SetDeadline(time.Now().Add(cluster.onPremiseSSHExecTimeout())); err != nil {
			return outs, err
		}
		out, err := onPremiseSSHOutput(client, cmd)
		if err != nil {
			return outs, fmt.Errorf("%s: %w", cmd, err)
		}
		outs = append(outs, out)
	}
	return outs, nil
}

// onPremiseSSHOutput runs cmd in a new session of client and returns its standard output, at most
// onPremiseSSHOutputMax bytes (an error above). The caller's deadline on the connection bounds it.
func onPremiseSSHOutput(client *ssh.Client, cmd string) (string, error) {
	session, err := client.NewSession()
	if err != nil {
		return "", err
	}
	defer session.Close()
	stdout, err := session.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := session.Start(cmd); err != nil {
		return "", err
	}
	out, err := io.ReadAll(io.LimitReader(stdout, onPremiseSSHOutputMax+1))
	if err != nil {
		return "", err
	}
	if len(out) > onPremiseSSHOutputMax {
		return "", fmt.Errorf("output above %d bytes", onPremiseSSHOutputMax)
	}
	if err := session.Wait(); err != nil {
		return "", err
	}
	return string(out), nil
}

// OnPremiseProvisionDatabaseService provisions an on-premise database server and returns the
// result (design 2.2). The work is onPremiseProvisionDatabase: the shard proxy provisioning
// calls it directly.
func (cluster *Cluster) OnPremiseProvisionDatabaseService(server *ServerMonitor) error {
	return cluster.onPremiseProvisionDatabase(server)
}

// onPremiseProvisionDatabase runs the bootstrap of a database server over SSH; it returns its
// error. On a backend that drives the hosts the server's VM is
// created first (provisionHostFirst, prov_proxmox_host.go).
func (cluster *Cluster) onPremiseProvisionDatabase(server *ServerMonitor) error {
	if err := cluster.provisionHostFirst(DatabaseHost(server)); err != nil {
		return err
	}
	client, err := cluster.OnPremiseConnect(server)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "OnPremise provision database failed to connect : %s", err)
		return err
	}
	defer client.Close()
	redact := func(out string) string { return cluster.redactGuestOutput(server, out) }
	return cluster.onPremiseRunBootstrap(client, server.URL, server.GetSshEnv(), cluster.onPremiseBootstrapPath("mariadb"), redact)
}

// onPremiseRunBootstrap runs, on the host client is connected to, the on-premise bootstrap of
// path (onPremiseBootstrapPath), the one way for a database server and a proxy: the bootstrap is
// downloaded from replication-manager, the main URL then the DR ones (onPremiseBootstrapCommand),
// and run with the environment env (the service's GetSshEnv). The environment and the command go
// to one shell, on its input (as runGuestScript and the start script do): exported in a first
// session (OnPremiseSetEnv), it was gone in the session that ran the bootstrap, which then stopped
// at its check of REPLICATION_MANAGER_URL; on the input, the secrets never show in the host's
// process list. The output is logged through redact (F10: a bootstrap may trace its commands, the
// credentials among them), the last lines of the error output on a failure, returned with it.
func (cluster *Cluster) onPremiseRunBootstrap(client *sshclient.Client, url string, env string, path string, redact func(string) string) error {
	cmd := onPremiseBootstrapCommand(path) // main URL, then the DR ones (bootstrap_dr.go)
	in := io.MultiReader(strings.NewReader(env), strings.NewReader(cmd+"\n"))
	var stdout, stderr bytes.Buffer
	if err := client.Shell().SetStdio(in, &stdout, &stderr).Start(); err != nil {
		last := redact(lastLines(stderr.String(), 15))
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "OnPremise provisioning of %s failed: %s, last output: %s", url, err, last)
		return fmt.Errorf("%w, last output: %s", err, last)
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "OnPremise Provisioning of %s done: %s", url, redact(lastLines(stdout.String(), 5)))
	return nil
}

// guestBearer is an API token a guest script traced (the bootstrap's set -x prints its calls).
var guestBearer = regexp.MustCompile(`Bearer [^\s'"]+`)

// redactGuestOutput masks, in what a guest script printed, the secrets GetSshEnv gave it: the
// database password, the API password, the jobs key, and the API tokens it got with them (F10).
func (cluster *Cluster) redactGuestOutput(server *ServerMonitor, out string) string {
	return cluster.redactGuestSecrets(out, server.Pass)
}

// redactGuestSecrets masks, in what a guest script printed, the service's own secrets (a database
// server's password, a proxy's admin password), the API password and the jobs key GetSshEnv gives
// the scripts, and the API tokens they got with them (F10).
func (cluster *Cluster) redactGuestSecrets(out string, own ...string) string {
	out = guestBearer.ReplaceAllString(out, "Bearer ****")
	secrets := append(append([]string{}, own...), cluster.GetJobsKey())
	if user, ok := cluster.GetAPIUsers()["admin"]; ok {
		secrets = append(secrets, user.Password)
	}
	for _, s := range secrets {
		if len(s) >= 4 {
			out = strings.ReplaceAll(out, s, "****")
		}
	}
	return out
}

// OnPremiseUnprovisionDatabaseService returns its result: an on-premise host keeps
// its database; on a backend that drives the hosts, the VM it created for the server is destroyed
// (unprovisionHostAfter, prov_proxmox_host.go).
func (cluster *Cluster) OnPremiseUnprovisionDatabaseService(server *ServerMonitor) error {
	return cluster.unprovisionHostAfter(DatabaseHost(server))
}

func (cluster *Cluster) OnPremiseStopDatabaseService(server *ServerMonitor) error {
	//s.JobServerStop() need an agent or ssh to trigger this
	server.Shutdown()
	return nil
}

// OnPremiseUpgradeDatabaseService runs the ssh upgrade script, which handles
// stop -> package upgrade -> start -> mariadb-upgrade internally but doesn't
// itself set innodb_fast_shutdown=0 first -- unlike StopDatabaseServiceClean
// (the container-orchestrator upgrade path's stop step, via
// rollingUpgradeStopUpdateStart), so that SQL preamble is run here instead,
// on the still-live connection before the script's own stop happens.
func (cluster *Cluster) OnPremiseUpgradeDatabaseService(server *ServerMonitor) error {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "OnPremise upgrade database via ssh script")

	if server.Conn != nil {
		if _, err := server.Conn.Exec("SET GLOBAL innodb_fast_shutdown = 0"); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
				"Failed to set innodb_fast_shutdown=0 on %s: %s", server.URL, err)
		}
		if server.IsMaster() && server.DBVersion.IsMariaDB() && server.DBVersion.Major >= 10 && server.DBVersion.Minor >= 4 {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
				"Master %s: issuing SHUTDOWN WAIT FOR ALL SLAVES before upgrade", server.URL)
			if _, err := server.Conn.Exec("SHUTDOWN WAIT FOR ALL SLAVES"); err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
					"SHUTDOWN WAIT FOR ALL SLAVES failed on %s: %s", server.URL, err)
			}
		}
	}

	cmd := cluster.Configurator.GetSshUpgradeDBScript()
	out, errOut, err := cluster.runGuestScript(server, cmd)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "OnPremise upgrade database via ssh script %s failed: %s %s", cmd, err, errOut)
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "OnPremise upgrade script: %s, out: %s, err: %s", cmd, out, errOut)

	return nil
}

// runGuestScript runs a local script file in a shell on the server's host over the
// on-premise SSH session, its input prefixed with the server's environment (GetSshEnv, which
// the output never echoes). It returns the script's stdout and stderr. Used by the
// on-premise upgrade (onpremise-ssh-upgrade-db-script) and by the host step of the rolling
// upgrade (prov-db-host-upgrade-script, cluster_roll_host.go).
func (cluster *Cluster) runGuestScript(server *ServerMonitor, script string) (string, string, error) {
	client, err := cluster.OnPremiseConnect(server)
	if err != nil {
		return "", "", err
	}
	defer client.Close()

	filerc, err := os.Open(script)
	if err != nil {
		return "", "", fmt.Errorf("can't open script: %s", script)
	}
	defer filerc.Close()

	buf := new(bytes.Buffer)
	if _, err := buf.ReadFrom(filerc); err != nil {
		return "", "", fmt.Errorf("can't read script %s: %w", script, err)
	}
	r := io.MultiReader(strings.NewReader(server.GetSshEnv()), buf)

	var (
		stdout bytes.Buffer
		stderr bytes.Buffer
	)
	if err := client.Shell().SetStdio(r, &stdout, &stderr).Start(); err != nil {
		return stdout.String(), stderr.String(), err
	}
	return stdout.String(), stderr.String(), nil
}

// onPremiseNodeCommands read a database host's capacity: cores, kernel, memory (kB) and CPU frequency
// (MHz), one command each, as before.
var onPremiseNodeCommands = []string{
	"cat /proc/cpuinfo | grep 'cpu cores' | wc -l | awk '{print $1}'",
	"uname -r",
	"cat /proc/meminfo | grep -i  MemTotal | awk '{print $2}'",
	"cat /proc/cpuinfo | grep 'cpu MHz' | head -n 1 | awk '{print $4}'",
}

var onPremiseNumber = regexp.MustCompile("[0-9]+")

// onPremiseFirstNumber is the first number in a command output, 0 when it has none (no "cpu MHz"
// line on an arm64 host): a missing line never panics the monitor.
func onPremiseFirstNumber(out string) int64 {
	i, _ := strconv.ParseInt(onPremiseNumber.FindString(out), 10, 64)
	return i
}

// OnPremiseGetNodes lists the database hosts of the on-premise orchestrator with their capacity,
// read over SSH (OnPremiseSSHRun: every connection and command bounded). It runs off the monitoring
// tick (initOrchetratorNodes). A host that cannot be read is left out of the list and named in the
// returned error, the others are listed (#2532: a result sent on the old shared channel, with no
// reader, blocked the monitor's goroutine at the first host it could not read).
func (cluster *Cluster) OnPremiseGetNodes() ([]Agent, error) {
	servers := cluster.Servers
	var cmds []string
	if cluster.Configurator.HaveTag(configurator.TypeDB, "linux") {
		cmds = onPremiseNodeCommands
	}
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
			r.outs, r.err = cluster.OnPremiseSSHRun(host, cmds...)
		}(reads[id], server.Host)
	}
	wg.Wait()
	var agents []Agent
	var failed []string
	for id, server := range servers {
		r := reads[id]
		if r == nil {
			continue
		}
		if r.err != nil {
			failed = append(failed, server.URL+": "+r.err.Error())
			continue
		}
		agent := Agent{Id: strconv.Itoa(id), HostName: server.Name}
		// without the linux tag no command runs (outs is empty): the host is listed by its name
		if len(r.outs) == len(onPremiseNodeCommands) {
			agent.OsName = "linux"
			agent.CpuCores = onPremiseFirstNumber(r.outs[0])
			agent.OsKernel = strings.TrimSpace(r.outs[1])
			agent.MemBytes = onPremiseFirstNumber(r.outs[2]) / 1024
			agent.CpuFreq = onPremiseFirstNumber(r.outs[3])
		}
		agents = append(agents, agent)
	}
	if len(failed) > 0 {
		return agents, fmt.Errorf("on-premise SSH could not read %d host(s): %s", len(failed), strings.Join(failed, "; "))
	}
	return agents, nil
}

func (cluster *Cluster) OnPremiseSetEnv(client *sshclient.Client, server *ServerMonitor) error {
	buf := strings.NewReader(server.GetSshEnv())
	/*
		  REPLICATION_MANAGER_USER
			REPLICATION_MANAGER_PASSWORD
			REPLICATION_MANAGER_URL
			REPLICATION_MANAGER_URL_DR
			REPLICATION_MANAGER_CLUSTER_NAME
			REPLICATION_MANAGER_HOST_NAME
			REPLICATION_MANAGER_HOST_USER
			REPLICATION_MANAGER_HOST_PASSWORD
			REPLICATION_MANAGER_HOST_PORT
	*/
	var (
		stdout bytes.Buffer
		stderr bytes.Buffer
	)
	if err := client.Shell().SetStdio(buf, &stdout, &stderr).Start(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "OnPremise start ssh setup env %s", stderr.String())
		return err
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "OnPremise start database install secret env: %s", stdout.String())
	return nil
}

func (cluster *Cluster) OnPremiseStartDatabaseService(server *ServerMonitor) error {

	server.SetWaitStartCookie()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "OnPremise start database via ssh script")
	client, err := cluster.OnPremiseConnect(server)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "OnPremise start database via ssh failed : %s", err)
		return err
	}
	defer client.Close()

	cmd := cluster.Configurator.GetSshStartDBScript()

	filerc, err := os.Open(cmd)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "OnPremise start database via ssh script %s failed: %s", cmd, err)
		return errors.New("can't open script")
	}

	defer filerc.Close()
	buf := new(bytes.Buffer)
	buf.ReadFrom(filerc)

	buf2 := strings.NewReader(server.GetSshEnv())
	r := io.MultiReader(buf2, buf)

	var (
		stdout bytes.Buffer
		stderr bytes.Buffer
	)
	if err := client.Shell().SetStdio(r, &stdout, &stderr).Start(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "OnPremise start database via ssh script %s", stderr.String())
	}
	out := stdout.String()

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "OnPremise start script: %s ,out: %s ,err: %s", cmd, out, stderr.String())

	return nil
}
