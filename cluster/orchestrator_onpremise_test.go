// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/cluster/hostsession"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators/onpremise"
	"github.com/signal18/replication-manager/utils/state"
	"golang.org/x/crypto/ssh"
)

// onPremiseTestCluster is a cluster of the on-premise orchestrator whose database hosts listen on
// 127.0.0.1:port, SSH enabled with a private key of the test (keyFile) when key is true.
func onPremiseTestCluster(t *testing.T, port int, key bool, hosts ...string) *Cluster {
	t.Helper()
	c := &Cluster{Conf: &config.Config{
		ProvOrchestrator: config.ConstOrchestratorOnPremise,
		OnPremiseSSH:     key,
		OnPremiseSSHPort: port,
		Timeout:          1,
		ExecTimeout:      1,
	}}
	// no ~/.ssh/id_rsa: the key of the test, or none
	c.OsUser = &user.User{HomeDir: t.TempDir()}
	c.StateMachine = new(state.StateMachine)
	c.StateMachine.Init()
	c.ConfigStateMachine = new(state.StateMachine)
	c.ConfigStateMachine.Init()
	if key {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		block, err := ssh.MarshalPrivateKey(priv, "")
		if err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(t.TempDir(), "id_ed25519")
		if err := os.WriteFile(f, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
		c.Conf.OnPremiseSSHPrivateKey = f
	}
	for i, h := range hosts {
		c.Servers = append(c.Servers, &ServerMonitor{Name: h, Host: h, Port: "3306", URL: h + ":3306", Id: "db" + strconv.Itoa(i)})
	}
	return c
}

// silentListener accepts TCP connections and never answers: an SSH server stalled at
// MaxStartups, a filtering proxy. It returns its port.
func silentListener(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var held []net.Conn
	t.Cleanup(func() {
		l.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range held {
			c.Close()
		}
	})
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, c)
			mu.Unlock()
		}
	}()
	return l.Addr().(*net.TCPAddr).Port
}

// within runs f and fails the test when it has not returned after d.
func within(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s still running after %s", what, d)
	}
}

// #2532: with SSH off (the default) or a host out of reach, the node list returns with the error;
// it never blocks (a result sent on the old shared channel, with no reader, blocked the
// goroutine forever at the first host).
func TestOnPremiseGetNodesReturnsWithoutErrorChan(t *testing.T) {
	c := onPremiseTestCluster(t, 22, false, "db1", "db2")
	var agents []Agent
	var err error
	within(t, 5*time.Second, "OnPremiseGetNodes with onpremise-ssh off", func() { agents, err = newOnPremiseOrchestrator(c, config.ConstOrchestratorOnPremise).Nodes() })
	if err == nil || !strings.Contains(err.Error(), "db1:3306") || !strings.Contains(err.Error(), "db2:3306") || !strings.Contains(err.Error(), "onpremise-ssh") {
		t.Fatalf("both hosts must be named with the reason, got %v", err)
	}
	if len(agents) != 0 {
		t.Fatalf("no host read, no agent: got %v", agents)
	}
}

// #2532: an SSH server that accepts the connection and never answers fails the call within
// db-servers-connect-timeout: the handshake is bounded, not only the TCP connect.
func TestOnPremiseSSHRunBoundsTheHandshake(t *testing.T) {
	c := onPremiseTestCluster(t, silentListener(t), true, "127.0.0.1")
	start := time.Now()
	var err error
	within(t, 5*time.Second, "OnPremiseSSHRun to a silent host", func() { _, err = c.OnPremiseSSHRun("127.0.0.1") })
	if err == nil {
		t.Fatal("a silent host must fail the connection")
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("the handshake must end within the connect timeout (1 s), took %s", d)
	}
	var agents []Agent
	within(t, 5*time.Second, "OnPremiseGetNodes to a silent host", func() { agents, err = newOnPremiseOrchestrator(c, config.ConstOrchestratorOnPremise).Nodes() })
	if err == nil || len(agents) != 0 {
		t.Fatalf("a silent host is not listed and is named in the error, got %v %v", agents, err)
	}
}

// The SSH connection check of the tick checks the hosts together: several silent hosts cost one
// connect timeout, not one each, and WARN0178 names them.
func TestCheckOnPremiseSSHConnectBounded(t *testing.T) {
	hosts := []string{"127.0.0.1", "127.0.0.1", "127.0.0.1", "127.0.0.1", "127.0.0.1", "127.0.0.1"}
	c := onPremiseTestCluster(t, silentListener(t), true, hosts...)
	start := time.Now()
	within(t, 10*time.Second, "CheckOnPremiseSSHConnect", c.CheckOnPremiseSSHConnect)
	// one after the other, six silent hosts cost six connect timeouts (6 s); together, one
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("six silent hosts must cost one connect timeout (1 s), took %s", d)
	}
	if !c.ConfigStateMachine.IsInState("WARN0178") {
		t.Fatal("WARN0178 must name the hosts SSH cannot reach")
	}
}

// testSSHServer is an SSH server on 127.0.0.1 that answers each exec request with out[command]
// (exit status 0); a command listed in stall gets no answer.
func testSSHServer(t *testing.T, out map[string]string, stall map[string]bool) int {
	t.Helper()
	return startTestSSHServer(t, func(ch ssh.Channel, creqs <-chan *ssh.Request) {
		for req := range creqs {
			if req.Type != "exec" {
				req.Reply(false, nil)
				continue
			}
			var p struct{ Command string }
			ssh.Unmarshal(req.Payload, &p)
			req.Reply(true, nil)
			if stall[p.Command] {
				continue // never answers: the client's deadline ends it
			}
			ch.Write([]byte(out[p.Command]))
			ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
			ch.Close()
		}
	})
}

// startTestSSHServer is an SSH server on 127.0.0.1 that accepts any key and hands each session
// channel, with its requests, to session. It returns its port.
func startTestSSHServer(t *testing.T, session func(ch ssh.Channel, creqs <-chan *ssh.Request)) int {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) { return nil, nil }}
	cfg.AddHostKey(hostSigner)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			nc, err := l.Accept()
			if err != nil {
				return
			}
			go func(nc net.Conn) {
				defer nc.Close()
				_, chans, reqs, err := ssh.NewServerConn(nc, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nch := range chans {
					ch, creqs, err := nch.Accept()
					if err != nil {
						continue
					}
					go session(ch, creqs)
				}
			}(nc)
		}
	}()
	return l.Addr().(*net.TCPAddr).Port
}

// The node information is read over SSH and parsed; a line the host does not have (no "cpu MHz"
// on arm64) reads 0 and never panics the monitor.
func TestOnPremiseGetNodesReadsCapacity(t *testing.T) {
	out := map[string]string{
		onpremise.NodeCommands[0]: "8\n",
		onpremise.NodeCommands[1]: "6.1.0-28-amd64\n",
		onpremise.NodeCommands[2]: "16384000\n",
		onpremise.NodeCommands[3]: "", // no cpu MHz line
	}
	c := onPremiseTestCluster(t, testSSHServer(t, out, nil), true, "127.0.0.1")
	c.Configurator.SetTags(configurator.TypeDB, []string{"linux"})
	var agents []Agent
	var err error
	within(t, 10*time.Second, "OnPremiseGetNodes", func() { agents, err = newOnPremiseOrchestrator(c, config.ConstOrchestratorOnPremise).Nodes() })
	if err != nil {
		t.Fatalf("a host that answers is read, got %v", err)
	}
	if len(agents) != 1 {
		t.Fatalf("one host, one agent, got %v", agents)
	}
	a := agents[0]
	if a.OsName != "linux" || a.CpuCores != 8 || a.OsKernel != "6.1.0-28-amd64" || a.MemBytes != 16000 || a.CpuFreq != 0 || a.HostName != "127.0.0.1" {
		t.Fatalf("capacity not read as expected: %+v", a)
	}
}

// A command the host never answers fails the read within db-servers-exec-timeout.
func TestOnPremiseSSHRunBoundsACommand(t *testing.T) {
	port := testSSHServer(t, map[string]string{"true": ""}, map[string]bool{"sleep": true})
	c := onPremiseTestCluster(t, port, true, "127.0.0.1")
	if _, err := c.OnPremiseSSHRun("127.0.0.1", "true"); err != nil {
		t.Fatalf("a command that answers must succeed, got %v", err)
	}
	start := time.Now()
	var err error
	within(t, 5*time.Second, "OnPremiseSSHRun of a stalled command", func() { _, err = c.OnPremiseSSHRun("127.0.0.1", "sleep") })
	if err == nil {
		t.Fatal("a command that never answers must fail")
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("the command must end within the exec timeout (1 s), took %s", d)
	}
}

// The node list reads the hosts together: six silent hosts cost one connect timeout, not six.
func TestOnPremiseGetNodesReadsHostsTogether(t *testing.T) {
	hosts := []string{"127.0.0.1", "127.0.0.1", "127.0.0.1", "127.0.0.1", "127.0.0.1", "127.0.0.1"}
	c := onPremiseTestCluster(t, silentListener(t), true, hosts...)
	start := time.Now()
	var agents []Agent
	var err error
	within(t, 10*time.Second, "OnPremiseGetNodes of six silent hosts", func() { agents, err = newOnPremiseOrchestrator(c, config.ConstOrchestratorOnPremise).Nodes() })
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("six silent hosts must cost one connect timeout (1 s), took %s", d)
	}
	if err == nil || len(agents) != 0 || strings.Count(err.Error(), "127.0.0.1:3306") != len(hosts) {
		t.Fatalf("every silent host is left out and named, got %v %v", agents, err)
	}
}

// A command whose output exceeds hostsession.OutputMax fails the read: the monitor never buffers
// what a host sends without limit (F4).
func TestOnPremiseSSHRunCapsTheOutput(t *testing.T) {
	big := strings.Repeat("9", hostsession.OutputMax+10)
	c := onPremiseTestCluster(t, testSSHServer(t, map[string]string{"big": big, "small": "42\n"}, nil), true, "127.0.0.1")
	outs, err := c.OnPremiseSSHRun("127.0.0.1", "small")
	if err != nil || len(outs) != 1 || outs[0] != "42\n" {
		t.Fatalf("a small output is read whole, got %q %v", outs, err)
	}
	var big1 []string
	within(t, 5*time.Second, "OnPremiseSSHRun of a large output", func() { big1, err = c.OnPremiseSSHRun("127.0.0.1", "big") })
	if err == nil || !strings.Contains(err.Error(), "output above") {
		t.Fatalf("an output above the cap must fail the read, got %d outputs, %v", len(big1), err)
	}
}

// The bootstrap's trace (set -x) carries the credentials GetSshEnv gave it: the log of a
// failed provisioning masks them (F10).
func TestRedactGuestOutput(t *testing.T) {
	cl := &Cluster{Name: "c1", Conf: &config.Config{}}
	srv := &ServerMonitor{Pass: "dbsecret1", ClusterGroup: cl}
	out := "+ AUTH_DATA='{\"password\": \"dbsecret1\"}'\n+ wget ... done"
	if got := cl.redactGuestOutput(srv, out); strings.Contains(got, "dbsecret1") || !strings.Contains(got, "****") {
		t.Fatalf("not masked: %q", got)
	}
	trace := "+ wget --header 'Authorization: Bearer eyJhbGciOi.payload.sig' https://repman:10005/api/version"
	if got := cl.redactGuestOutput(srv, trace); strings.Contains(got, "eyJhbGciOi") || !strings.Contains(got, "Bearer ****'") {
		t.Fatalf("token not masked: %q", got)
	}
}
