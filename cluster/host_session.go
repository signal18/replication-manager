// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"time"

	"github.com/helloyi/go-sshclient"
	"github.com/signal18/replication-manager/cluster/hostsession"
	"github.com/signal18/replication-manager/utils/misc"
)

// The SSH session to the host of a service (cluster/hostsession), as the cluster's settings give
// it. The jobs, the volume snapshots, the monitor's SSH check, the terminal and the guests of a
// backend that creates hosts use it whatever the orchestrator; the on-premise backend
// (plugins/orchestrators/onpremise) gets the same Config through its adapter.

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

// hostSessionConfig is the SSH login to the hosts: onpremise-ssh, the user and password of
// onpremise-ssh-credential (an empty password: the private key, onpremise-ssh-private-key, else
// ~/.ssh/id_rsa of the repman user), onpremise-ssh-port, the connect bound
// (db-servers-connect-timeout) and the bound of one command (db-servers-exec-timeout, 10 s when
// unset).
func (cluster *Cluster) hostSessionConfig() hostsession.Config {
	user, password := misc.SplitPair(cluster.Conf.GetDecryptedValue("onpremise-ssh-credential"))
	exec := 10 * time.Second
	if cluster.Conf.ExecTimeout > 0 {
		exec = time.Duration(cluster.Conf.ExecTimeout) * time.Second
	}
	return hostsession.Config{
		Enabled:        cluster.Conf.OnPremiseSSH,
		User:           user,
		Password:       password,
		KeyPath:        cluster.OnPremiseGetSSHKey(),
		Port:           cluster.Conf.OnPremiseSSHPort,
		ConnectTimeout: cluster.dbConnectTimeout(),
		ExecTimeout:    exec,
	}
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
// script (hostsession.Dial). The monitor never uses it: OnPremiseSSHRun bounds the handshake
// and the commands too.
func (cluster *Cluster) onPremiseDial(host string) (*sshclient.Client, error) {
	return hostsession.Dial(cluster.hostSessionConfig(), host)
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

// OnPremiseSSHRun runs commands on host over one on-premise SSH connection, for the monitor
// (hostsession.Run: the connect, the handshake and each command bounded, the output capped).
// Without commands it checks that the connection and the authentication succeed (#2532).
func (cluster *Cluster) OnPremiseSSHRun(host string, cmds ...string) ([]string, error) {
	return hostsession.Run(cluster.hostSessionConfig(), host, cmds...)
}

// runGuestScript runs a local script file in a shell on the server's host over the
// on-premise SSH session, its input prefixed with the server's environment (GetSshEnv, which
// the output never echoes). It returns the script's stdout and stderr. Used by the host step
// of the rolling upgrade (prov-db-host-upgrade-script, cluster_roll_host.go).
func (cluster *Cluster) runGuestScript(server *ServerMonitor, script string) (string, string, error) {
	client, err := cluster.OnPremiseConnect(server)
	if err != nil {
		return "", "", err
	}
	defer client.Close()
	return hostsession.RunScript(client, server.GetSshEnv(), script)
}
