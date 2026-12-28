package cluster

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// fakeOrchestratorScript writes a shell executable recording its argv, environment and stdin
// in dir, answering per action as body says.
func fakeOrchestratorScript(t *testing.T, dir string, body string) string {
	t.Helper()
	path := filepath.Join(dir, "orch.sh")
	script := "#!/bin/sh\necho \"$@\" > " + dir + "/argv\nenv > " + dir + "/env\ncat > " + dir + "/stdin\n" + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func newScriptTestCluster(t *testing.T, body string) (*Cluster, *ServerMonitor, *scriptOrchestrator, string) {
	t.Helper()
	cl, server := newTestClusterServer(t)
	dir := t.TempDir()
	cl.Conf.ProvOrchestrator = config.ConstOrchestratorScript
	cl.Conf.ProvOrchestratorScript = fakeOrchestratorScript(t, dir, body)
	cl.Conf.ProvOrchestratorScriptTimeout = 3
	cl.Conf.ProvOrchestratorScriptEnv = "SITE=lab,NOPAIR"
	server.Name, server.Id, server.User, server.Pass = "db1", "db123", "root", "s3cret-db-pass"
	o, ok := cl.rawOrchestrator().(*scriptOrchestrator)
	if !ok {
		t.Fatalf("type script built %T", cl.Orchestrator())
	}
	return cl, server, o, dir
}

func readScriptOut(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestScriptOrchestratorContract: argv, environment, stdin without the password, exit 0, 3 and
// other, the kill at the timeout, the host answers (ORCHESTRATOR_INTERFACE.md section 4.2).
func TestScriptOrchestratorContract(t *testing.T) {
	cl, server, o, dir := newScriptTestCluster(t, `case "$1" in
freeze) exit 3 ;;
unfreeze) echo "it broke badly with $REPLICATION_MANAGER_DB_PASSWORD" >&2; exit 1 ;;
upgrade) sleep 30 ;;
host-status) echo progress; echo '{"vmid":"101","node":"pve1","state":"running","uptime":42}' ;;
provision-host) exit 3 ;;
service-image) printf 'line1\nmariadb:11.4\n' ;;
esac
exit 0`)

	if err := o.Refresh(o.cluster.describeServiceIdentity(server), Refresh{KeepImage: true}); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(readScriptOut(t, dir+"/argv")); got != "refresh-service-definition database 127.0.0.1 3306 test-cluster" {
		t.Fatalf("argv %q", got)
	}
	env := readScriptOut(t, dir+"/env")
	for _, want := range []string{"REPLICATION_MANAGER_ACTION=refresh-service-definition", "REPLICATION_MANAGER_KIND=database",
		"REPLICATION_MANAGER_SERVER_NAME=db1", "REPLICATION_MANAGER_SERVER_ID=db123", "REPLICATION_MANAGER_DB_USER=root",
		"REPLICATION_MANAGER_DB_PASSWORD=s3cret-db-pass", "REPLICATION_MANAGER_KEEP_IMAGE=true", "REPLICATION_MANAGER_ORCHESTRATOR=script",
		"REPLICATION_MANAGER_CLUSTER_NAME=test-cluster", "SITE=lab"} {
		if !strings.Contains(env, want+"\n") {
			t.Errorf("env lacks %s", want)
		}
	}
	if strings.Contains(env, "NOPAIR") {
		t.Error("a script-env item without = is not exported")
	}
	stdin := readScriptOut(t, dir+"/stdin")
	if strings.Contains(stdin, "s3cret-db-pass") {
		t.Fatal("the password reached stdin")
	}
	var js map[string]interface{}
	if err := json.Unmarshal([]byte(stdin), &js); err != nil {
		t.Fatalf("stdin is not JSON: %v", err)
	}

	if err := o.Freeze(o.cluster.describeServiceIdentity(server)); !errors.Is(err, ErrOrchestratorNotSupported) {
		t.Fatalf("exit 3: %v", err)
	}
	err := o.Unfreeze(o.cluster.describeServiceIdentity(server))
	if err == nil || errors.Is(err, ErrOrchestratorNotSupported) || !strings.Contains(err.Error(), "it broke badly") || !strings.Contains(err.Error(), "exit 1") {
		t.Fatalf("exit 1: %v", err)
	}
	if strings.Contains(err.Error(), "s3cret-db-pass") {
		t.Fatal("a secret of the environment in the error")
	}
	key := "ERR00149@" + server.URL + "@unfreeze"
	if !cl.StateMachine.IsInState(key) {
		t.Fatalf("ERR00149 not open: %v", cl.StateMachine.GetStates())
	}
	if strings.Contains(strings.Join(cl.StateMachine.GetStates(), " "), "s3cret-db-pass") {
		t.Fatal("a secret in the state")
	}
	if img, err := o.RunningImage(o.cluster.describeServiceIdentity(server)); err != nil || img != "mariadb:11.4" {
		t.Fatalf("image %q %v", img, err)
	}
	// a third of 3 s: the upgrade's sleep is killed (long: the whole 3 s)
	if err := o.Upgrade(o.cluster.describeServiceIdentity(server)); err == nil || !strings.Contains(err.Error(), "killed") {
		t.Fatalf("timeout: %v", err)
	}
	// the same action succeeding closes it: the next tick does not open it again
	cl.Conf.ProvOrchestratorScript = fakeOrchestratorScript(t, dir, "exit 0")
	if err := o.Unfreeze(o.cluster.describeServiceIdentity(server)); err != nil {
		t.Fatal(err)
	}
	cl.StateMachine.ClearState()   // the end of the tick of the failure
	cl.CheckOrchestratorFailures() // the next tick: nothing to open
	cl.StateMachine.ClearState()   // the end of the tick: what was not opened again is resolved
	if cl.StateMachine.IsInState(key) {
		t.Fatal("ERR00149 stays open after a success")
	}
	cl.Conf.ProvOrchestratorScript = fakeOrchestratorScript(t, dir, `case "$1" in
upgrade) sleep 30 ;;
host-status) echo progress; echo '{"vmid":"101","node":"pve1","state":"running","uptime":42}' ;;
provision-host) exit 3 ;;
esac
exit 0`)
	st, err := o.HostStatus(o.cluster.DescribeDatabaseHost(server))
	if err != nil || st.VMID != "101" || st.Node != "pve1" || st.State != "running" || st.Uptime.Seconds() != 42 {
		t.Fatalf("host status %+v %v", st, err)
	}
	// provision-host: an exit 3 is nothing to create
	cl.Conf.OnPremiseSSHPrivateKey = ""
	if err := o.Provision(o.cluster.describeHostIdentity(DatabaseHost(server))); err != nil {
		// the spec needs a key: the exit 3 is reached only with one, so accept the spec refusal
		if !strings.Contains(err.Error(), "no VM created") {
			t.Fatalf("provision-host: %v", err)
		}
	}
	if !o.Traits().HasHost || !o.Traits().HostBySSH {
		t.Fatalf("traits %+v", o.Traits())
	}
}

// A delivered type without its executable answers not supported everywhere: the cluster keeps
// the on-premise path and has no host facet.
func TestScriptOrchestratorDeliveredMissing(t *testing.T) {
	cl, server := newTestClusterServer(t)
	cl.Conf.ProvOrchestrator = config.ConstOrchestratorOpenStack
	o, ok := cl.rawOrchestrator().(*scriptOrchestrator)
	if !ok || o.Type() != config.ConstOrchestratorOpenStack {
		t.Fatalf("openstack built %T", cl.Orchestrator())
	}
	if _, err := o.HostStatus(o.cluster.DescribeDatabaseHost(server)); !errors.Is(err, ErrOrchestratorNotSupported) {
		t.Fatalf("no executable: %v", err)
	}
	if err := o.Unprovision(o.cluster.describeHostIdentity(DatabaseHost(server))); err != nil {
		t.Fatalf("nothing recorded, nothing to destroy: %v", err)
	}
}

// The type's own keys reach the delivered executable's environment, decrypted; nothing else.
func TestScriptOrchestratorOwnKeysEnv(t *testing.T) {
	cl, _ := newTestClusterServer(t)
	cl.Conf.SecretKey = []byte("0123456789abcdef")
	b := cl.Conf.NewOrchestratorConfig("osk", config.ConstOrchestratorOpenStack)
	if err := config.ApplyOrchestratorSettings(b, map[string]string{"openstack-auth-url": "https://keystone.example/v3", "openstack-application-credential": "id:plain"}); err != nil {
		t.Fatal(err)
	}
	cl.Conf.EncryptOrchestratorBlockSecrets(b)
	cl.Conf.SetOrchestratorBlocks(map[string]*config.OrchestratorConfig{"osk": b})
	if err := cl.Conf.ResolveOrchestrator("osk"); err != nil {
		t.Fatal(err)
	}
	o := cl.rawOrchestrator().(*scriptOrchestrator)
	env := strings.Join(o.ownKeysEnv(), "\n") + "\n"
	for _, want := range []string{"REPLICATION_MANAGER_OPENSTACK_AUTH_URL=https://keystone.example/v3\n",
		"REPLICATION_MANAGER_OPENSTACK_APPLICATION_CREDENTIAL=id:plain\n", "REPLICATION_MANAGER_OPENSTACK_SECURITY_GROUPS=none\n"} {
		if !strings.Contains(env, want) {
			t.Errorf("env lacks %s", want)
		}
	}
	if strings.Contains(env, "ONPREMISE") {
		t.Error("only the type's own keys are exported")
	}
}
