// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package hostsession is the SSH session to the host of a service (onpremise-ssh): the one
// client configuration every SSH connection to a database or proxy host uses, whatever the
// orchestrator (the on-premise backend's provisioning, the jobs, the volume snapshots, the
// monitor's SSH check, the guests of a backend that creates hosts). It knows nothing of the
// cluster: the cluster gives it a Config (cluster/host_session.go), so the on-premise
// backend (plugins/orchestrators/onpremise) uses it without importing the cluster.
// Design: doc/implementation/cluster/ORCHESTRATOR_INTERFACE.md section 17.
package hostsession

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	sshcli "github.com/helloyi/go-sshclient"
	"github.com/signal18/replication-manager/utils/misc"
	"golang.org/x/crypto/ssh"
)

// Config is the SSH login to the hosts, as the cluster's settings give it.
type Config struct {
	Enabled        bool          // onpremise-ssh
	User           string        // the user of onpremise-ssh-credential
	Password       string        // its password; empty: the private key
	KeyPath        string        // onpremise-ssh-private-key, else ~/.ssh/id_rsa of the repman user
	Port           int           // onpremise-ssh-port
	ConnectTimeout time.Duration // db-servers-connect-timeout: the TCP connect, the handshake
	ExecTimeout    time.Duration // db-servers-exec-timeout: one command the monitor runs
}

// OutputMax caps the standard output the monitor reads from one command (F4): the node
// commands print a few bytes; a host that prints more fails the read instead of filling memory.
const OutputMax = 64 << 10

// Addr is the SSH address of a host: onpremise-ssh-port, an IPv6 address in brackets.
func (c Config) Addr(host string) string {
	return net.JoinHostPort(misc.Unbracket(host), strconv.Itoa(c.Port))
}

// ClientConfig is the SSH client configuration every on-premise SSH connection uses: the user
// of onpremise-ssh-credential with its password, or with the private key (KeyPath) when the
// password is empty; the host key is not checked; the TCP connect is bounded by
// ConnectTimeout. It returns the key path too, named in the dial errors as before. An error
// when onpremise-ssh is off or the key cannot be read.
func (c Config) ClientConfig() (*ssh.ClientConfig, string, error) {
	if !c.Enabled {
		return nil, "", errors.New("onpremise-ssh disable ")
	}
	cfg := &ssh.ClientConfig{
		User:            c.User,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         c.ConnectTimeout,
	}
	if c.Password != "" {
		cfg.Auth = []ssh.AuthMethod{ssh.Password(c.Password)}
		return cfg, c.KeyPath, nil
	}
	data, err := os.ReadFile(c.KeyPath)
	if err != nil {
		return nil, c.KeyPath, fmt.Errorf("OnPremise Provisioning via SSH %s %s", err.Error(), c.KeyPath)
	}
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return nil, c.KeyPath, fmt.Errorf("OnPremise Provisioning via SSH %s %s", err.Error(), c.KeyPath)
	}
	cfg.Auth = []ssh.AuthMethod{ssh.PublicKeys(signer)}
	return cfg, c.KeyPath, nil
}

// Dial opens the SSH connection to host for a provisioning, a job or a script: the client
// configuration of ClientConfig, the TCP connect bounded by ConnectTimeout. The monitor never
// uses it: Run bounds the handshake and the commands too.
func Dial(c Config, host string) (*sshcli.Client, error) {
	cfg, key, err := c.ClientConfig()
	if err != nil {
		return nil, err
	}
	client, err := sshcli.Dial("tcp", c.Addr(host), cfg)
	if err != nil {
		return nil, fmt.Errorf("OnPremise Provisioning via SSH %s %s", err.Error(), key)
	}
	return client, nil
}

// Run runs commands on host over one SSH connection, for the monitor: the TCP connect, the
// handshake and the authentication within ConnectTimeout, then each command within
// ExecTimeout (deadlines on the connection, so a host that accepts the connection and never
// answers fails the call too, and so does a command silent for longer). It returns the
// standard output of each command, at most OutputMax bytes. Without commands it checks that
// the connection and the authentication succeed. Nothing is left running past these bounds
// (#2532).
func Run(c Config, host string, cmds ...string) ([]string, error) {
	cfg, _, err := c.ClientConfig()
	if err != nil {
		return nil, err
	}
	addr := c.Addr(host)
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
		if err := conn.SetDeadline(time.Now().Add(c.ExecTimeout)); err != nil {
			return outs, err
		}
		out, err := output(client, cmd)
		if err != nil {
			return outs, fmt.Errorf("%s: %w", cmd, err)
		}
		outs = append(outs, out)
	}
	return outs, nil
}

// output runs cmd in a new session of client and returns its standard output, at most
// OutputMax bytes (an error above). The caller's deadline on the connection bounds it.
func output(client *ssh.Client, cmd string) (string, error) {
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
	out, err := io.ReadAll(io.LimitReader(stdout, OutputMax+1))
	if err != nil {
		return "", err
	}
	if len(out) > OutputMax {
		return "", fmt.Errorf("output above %d bytes", OutputMax)
	}
	if err := session.Wait(); err != nil {
		return "", err
	}
	return string(out), nil
}

// RunScript runs a local script file in a shell of client, its input prefixed with env (the
// service's GetSshEnv, which the output never echoes). It returns the script's stdout and
// stderr. Used by the on-premise upgrade (onpremise-ssh-upgrade-db-script) and by the host
// step of the rolling upgrade (prov-db-host-upgrade-script, cluster_roll_host.go).
func RunScript(client *sshcli.Client, env string, script string) (string, string, error) {
	filerc, err := os.Open(script)
	if err != nil {
		return "", "", fmt.Errorf("can't open script: %s", script)
	}
	defer filerc.Close()

	buf := new(bytes.Buffer)
	if _, err := buf.ReadFrom(filerc); err != nil {
		return "", "", fmt.Errorf("can't read script %s: %w", script, err)
	}
	r := io.MultiReader(strings.NewReader(env), buf)

	var (
		stdout bytes.Buffer
		stderr bytes.Buffer
	)
	if err := client.Shell().SetStdio(r, &stdout, &stderr).Start(); err != nil {
		return stdout.String(), stderr.String(), err
	}
	return stdout.String(), stderr.String(), nil
}
