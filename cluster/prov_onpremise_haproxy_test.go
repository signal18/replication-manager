// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
	"golang.org/x/crypto/ssh"
)

// onPremiseBootstrapDir is where replication-manager serves the on-premise bootstraps from
// (static/configurator/onpremise/<path>/<type>/bootstrap).
const onPremiseBootstrapDir = "../share/dashboard/static/configurator/onpremise"

// onPremiseBootstrapVariants are the paths a cluster's tags select (onPremiseBootstrapPath).
var onPremiseBootstrapVariants = []string{"repository/debian", "repository/redhat", "package/linux"}

// testHaproxy is an HAProxy (plugins/proxies/haproxy) of a cluster in haproxy-mode mode.
func testHaproxy(mode string) DatabaseProxy {
	cl := &Cluster{Name: "c1", Conf: &config.Config{HaproxyMode: mode}}
	return newTestKindProxy(cl, config.ConstProxyHaproxy, func(b *Proxy) {
		*b = Proxy{Type: config.ConstProxyHaproxy, Name: "prx1", Host: "prx1.c1.lab.test", Port: "1999",
			WritePort: 3306, ReadPort: 3307, ReadWritePort: 3306, ClusterGroup: cl}
	})
}

// The HAProxy bootstrap installs the configuration where the packaged service reads it (the
// external-check one and its checks with externalcheck), only once haproxy -c accepted it, each
// file written beside its destination then renamed over it; puts the previous file and checks back
// when the service does not start on the new ones; keeps what it downloads in a private directory
// of its own, refuses an archive entry outside it and a login answer that is not a token; never
// puts the password or the token on a command line (wget gets them through files), and is never
// traced.
func TestHaproxyBootstrapScript(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(onPremiseBootstrapDir, "repository/debian/haproxy/bootstrap"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	for _, want := range []string{
		`CONFIG_FILE="$CONFIG_DIR/haproxy.cfg"`, `CONFIG_DIR="/etc/haproxy"`,
		"/api/clusters/$REPLICATION_MANAGER_CLUSTER_NAME/servers/$REPLICATION_MANAGER_HOST_NAME/$REPLICATION_MANAGER_HOST_PORT/config",
		"$REPLICATION_MANAGER_URL $REPLICATION_MANAGER_URL_DR",
		`SOURCE="$WORK/etc/haproxy/haproxy.cfg"`,
		`[ "$REPLICATION_MANAGER_HAPROXY_MODE" = "externalcheck" ]`, `SOURCE="$WORK/etc/haproxy/haproxy_check.cfg"`,
		`put "$WORK/init/$check" "/usr/bin/$check" 0755`, `put "$TMPD/previous-checks/$check" "/usr/bin/$check" 0755`,
		`haproxy -c -f "$TMPD/haproxy.cfg"`,
		"systemctl restart haproxy", "systemctl is-active --quiet haproxy",
		"command -v haproxy",
		"umask 077", "TMPD=$(mktemp -d ", `trap 'rm -rf "$TMPD"' EXIT`,
		`--post-file="$TMPD/login"`, `WGETRC="$TMPD/wgetrc"`,
		`put "$PREVIOUS" "$CONFIG_FILE" 0644`, `mv -f "$2.repman-new" "$2"`,
		`=~ ^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$ ]]`, `entries=$(tar tzf "$ARCHIVE")`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("the HAProxy bootstrap lacks %s", want)
		}
	}
	check := strings.Index(s, `haproxy -c -f "$TMPD/haproxy.cfg"`)
	for _, after := range []string{`put "$TMPD/haproxy.cfg" "$CONFIG_FILE" 0644`, `put "$WORK/init/$check" "/usr/bin/$check" 0755`} {
		if i := strings.Index(s, after); check < 0 || i < check {
			t.Errorf("%s must come after haproxy -c accepted the file", after)
		}
	}
	if extract, list := strings.Index(s, `tar xzmf "$ARCHIVE"`), strings.Index(s, `entries=$(tar tzf "$ARCHIVE")`); list < 0 || extract < list {
		t.Error("the archive's entries must be checked before it is extracted")
	}
	for _, never := range []string{"set -x", "--post-data", `--header "Authorization`, "/tmp/replication-manager-haproxy-config", "WORK=\"/bootstrap\""} {
		if strings.Contains(s, never) {
			t.Errorf("the HAProxy bootstrap holds %s: a secret on a command line, a trace, or a fixed path", never)
		}
	}
	// the login's JSON: a quote or a backslash of the password escaped
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	start, end := strings.Index(s, "function json_escape {"), strings.Index(s, `printf '{"username"`)
	if start < 0 || end < start {
		t.Fatal("no json_escape in the HAProxy bootstrap")
	}
	out, err := exec.Command(bash, "-c", s[start:end]+`json_escape 'p"a\b'`).CombinedOutput()
	if want := `p\"a\\b`; err != nil || string(out) != want {
		t.Fatalf("json_escape: %q (%v), want %q", out, err, want)
	}
}

// The tags select one bootstrap path: debian by default, redhat with rpm, package with package.
func TestOnPremiseBootstrapPath(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{}}
	path := func(p configurator.Product) string {
		got, err := cl.onPremiseBootstrapPath(p)
		if err != nil {
			t.Fatalf("%s: %s", p, err)
		}
		return got
	}
	if got := path(configurator.ProductHaproxy); got != "repository/debian/haproxy" {
		t.Fatalf("default: %q", got)
	}
	cl.Configurator.AddTag(configurator.TypeDB, "rpm")
	if got := path(configurator.ProductHaproxy); got != "repository/redhat/haproxy" {
		t.Fatalf("rpm: %q", got)
	}
	cl.Configurator.AddTag(configurator.TypeDB, "package")
	if got := path(configurator.ProductMariaDB); got != "package/linux/mariadb" {
		t.Fatalf("package: %q", got)
	}
}

// A proxy's environment is single-quoted, as a database server's: a password with a double quote,
// a dollar sign, a backslash or a quote reaches the script as it is; it names the URL the database
// hosts reach (monitoring-address, api-port); an HAProxy's carries its mode, which selects the
// configuration its bootstrap installs.
func TestProxySshEnv(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	prx := testHaproxy("externalcheck")
	b := testBaseOf(prx)
	ClusterOf(b.ClusterGroup).Conf.MonitorAddress, ClusterOf(b.ClusterGroup).Conf.APIPort = "10.0.0.1", "10005"
	b.User, b.Pass = "admin", `p"a$b\c'd`
	script := prx.GetSshEnv() + `printf '%s|%s|%s|%s:%s|%s' "$REPLICATION_MANAGER_HOST_PASSWORD" "$REPLICATION_MANAGER_HAPROXY_MODE" "$REPLICATION_MANAGER_URL" "$REPLICATION_MANAGER_HOST_NAME" "$REPLICATION_MANAGER_HOST_PORT" "$REPLICATION_MANAGER_CLUSTER_NAME"`
	out, err := exec.Command(bash, "-c", script).CombinedOutput()
	if want := `p"a$b\c'd|externalcheck|https://10.0.0.1:10005|prx1.c1.lab.test:1999|c1`; err != nil || string(out) != want {
		t.Fatalf("got %q (%v), want %q", out, err, want)
	}
	psql := &hostInstalledTestProxy{Proxy: Proxy{Type: config.ConstProxySqlproxy, Host: "prx2", Port: "6032", ClusterGroup: b.ClusterGroup}}
	if strings.Contains(psql.GetSshEnv(), "HAPROXY_MODE") {
		t.Fatal("a ProxySQL proxy has no HAProxy mode") // (the base GetSshEnv, as ProxySQL's: plugins/proxies/proxysql)
	}
}

// The TCP ports a backend opens for a created VM: a database server's port; a proxy's admin port
// and its write, read and read-write ports, each once.
func TestHostServicePorts(t *testing.T) {
	if got := hostServicePorts(DatabaseHost(&ServerMonitor{Port: "3306"})); !slices.Equal(got, []string{"3306"}) {
		t.Fatalf("database: %v", got)
	}
	if got := hostServicePorts(ProxyHost(testHaproxy("runtimeapi"))); !slices.Equal(got, []string{"1999", "3306", "3307"}) {
		t.Fatalf("haproxy: %v", got)
	}
	psql := &hostInstalledTestProxy{Proxy: Proxy{Port: "6032", WritePort: 6033, ReadPort: 6033, ReadWritePort: 6033}}
	if got := hostServicePorts(ProxyHost(psql)); !slices.Equal(got, []string{"6032", "6033"}) {
		t.Fatalf("proxysql: %v", got)
	}
}

// testSSHShellServer answers shell requests: run gets the shell's whole input and answers its
// output, error output and exit status. Each exec request is refused and its command kept in
// execs: the bootstrap's environment never travels on a command line.
func testSSHShellServer(t *testing.T, run func(stdin string) (string, string, uint32), mu *sync.Mutex, execs *[]string) int {
	t.Helper()
	return startTestSSHServer(t, func(ch ssh.Channel, creqs <-chan *ssh.Request) {
		for req := range creqs {
			switch req.Type {
			case "shell":
				req.Reply(true, nil)
				in, _ := io.ReadAll(ch) // the client closes the input once the shell's script is sent
				out, errOut, status := run(string(in))
				ch.Write([]byte(out))
				ch.Stderr().Write([]byte(errOut))
				ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
				ch.Close()
			case "exec":
				var p struct{ Command string }
				ssh.Unmarshal(req.Payload, &p)
				mu.Lock()
				*execs = append(*execs, p.Command)
				mu.Unlock()
				req.Reply(false, nil)
			default:
				req.Reply(false, nil)
			}
		}
	})
}

// A proxy's bootstrap runs as a database server's: its environment and the bootstrap command go to
// one shell on its input (the API password never on a command line, never in the host's process
// list), the HAProxy one with its mode; a failed bootstrap returns its last lines with the
// secrets masked (F10).
func TestOnPremiseProxyBootstrapOnInput(t *testing.T) {
	var mu sync.Mutex
	var execs []string
	var input string
	fail := false
	port := testSSHShellServer(t, func(in string) (string, string, uint32) {
		mu.Lock()
		defer mu.Unlock()
		input = in
		if fail {
			return "", "bootstrap: no login on https://10.0.0.1:10005 with s3cret-prx-pass\n", 1
		}
		return "bootstrap: haproxy runs the configuration of replication-manager\n", "", 0
	}, &mu, &execs)
	cl := onPremiseTestCluster(t, port, true)
	cl.Name = "c1"
	cl.Conf.HaproxyMode = "runtimeapi"
	prx := newTestKindProxy(cl, config.ConstProxyHaproxy, func(b *Proxy) {
		*b = Proxy{Type: config.ConstProxyHaproxy, Name: "prx1", Host: "127.0.0.1", Port: "1999", Pass: "s3cret-prx-pass", ClusterGroup: cl}
	})
	provision := func() error {
		client, err := cl.onPremiseConnectProxyToProvision(prx)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		return cl.OnPremiseProvisionBootsrapProxy(prx, client)
	}
	if err := provision(); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	mu.Lock()
	got, sent := input, len(execs)
	mu.Unlock()
	if !strings.HasPrefix(got, prx.GetSshEnv()) || !strings.Contains(got, onPremiseBootstrapCommand("repository/debian/haproxy")) ||
		!strings.Contains(got, "export REPLICATION_MANAGER_HAPROXY_MODE='runtimeapi'") {
		t.Fatalf("the shell's input: %q", got)
	}
	if sent != 0 {
		t.Fatalf("a command line was sent: %v", execs)
	}
	mu.Lock()
	fail = true
	mu.Unlock()
	err := provision()
	if err == nil || !strings.Contains(err.Error(), "bootstrap: no login") || strings.Contains(err.Error(), "s3cret-prx-pass") || !strings.Contains(err.Error(), "****") {
		t.Fatalf("a failed bootstrap: %v", err)
	}
}

// A start and an upgrade send the server's archive script for the host's architecture
// (bootstrap/<uname -m>/<action>, read on the host), "" when the archive has none or the
// architecture cannot be read; the setting wins.
func TestHostScriptPrefersTheArchive(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{}}
	server := &ServerMonitor{Datadir: t.TempDir(), Host: "db1"}
	arch, archErr := "x86_64\n", error(nil)
	old := hostGuestRun
	hostGuestRun = func(_ *Cluster, host string, cmd string) (string, error) {
		if host != "db1" || cmd != "uname -m" {
			t.Fatalf("%s: %q", host, cmd)
		}
		return arch, archErr
	}
	t.Cleanup(func() { hostGuestRun = old })
	if got := cl.hostScript(server, "start", ""); got != "" {
		t.Fatalf("no archive: %q", got)
	}
	rendered := filepath.Join(server.Datadir, "init/bootstrap/x86_64/start")
	os.MkdirAll(filepath.Dir(rendered), 0o755)
	os.WriteFile(rendered, []byte("#!/bin/bash\n"), 0o755)
	if got := cl.hostScript(server, "start", ""); got != rendered {
		t.Fatalf("archive: %q", got)
	}
	if got := cl.hostScript(server, "upgrade", ""); got != "" {
		t.Fatalf("an archive without upgrade: %q", got)
	}
	arch = "aarch64\n"
	if got := cl.hostScript(server, "start", ""); got != "" {
		t.Fatalf("another architecture took x86_64's script: %q", got)
	}
	arch, archErr = "", errors.New("no ssh")
	if got := cl.hostScript(server, "start", ""); got != "" {
		t.Fatalf("an unread architecture: %q", got)
	}
	if got := cl.hostScript(server, "start", "/mine"); got != "/mine" {
		t.Fatalf("the setting: %q", got)
	}
}

// The MariaDB and Percona bootstraps run an action asked from the archive
// (REPLICATION_MANAGER_ACTION, bootstrap/<uname -m>/<action>) before anything else touches the
// host, and write the allocator drop-in only when its library is on the host.
func TestMariadbBootstrapActionAndAllocator(t *testing.T) {
	for _, dir := range []string{"repository/debian/mariadb", "repository/redhat/mariadb", "package/linux/mariadb", "repository/debian/percona", "repository/redhat/percona", "repository/debian/mysql", "repository/redhat/mysql"} {
		data, err := os.ReadFile(filepath.Join(onPremiseBootstrapDir, dir, "bootstrap"))
		if err != nil {
			t.Fatal(err)
		}
		s := string(data)
		dispatch := strings.Index(s, `action="/bootstrap/bootstrap/$(uname -m)/$REPLICATION_MANAGER_ACTION"`)
		extract := strings.Index(s, "tar xzvf - -C /bootstrap")
		if dispatch < extract || extract < 0 {
			t.Errorf("%s: no action dispatch right after the extraction", dir)
		}
		if wipe := strings.Index(s, "rm -rf  /var/lib/mysql"); wipe >= 0 && wipe < dispatch {
			t.Errorf("%s: the datadir is removed before an action runs", dir)
		}
		if dir == "package/linux/mariadb" {
			continue
		}
		unit := "mariadb"
		if strings.HasSuffix(dir, "/percona") || strings.HasSuffix(dir, "/mysql") {
			unit = "$UNIT"
		}
		if !strings.Contains(s, `elif ldconfig -p 2>/dev/null | grep -q "$lib" || [ -e "$lib" ]; then`) || !strings.Contains(s, "/etc/systemd/system/"+unit+".service.d/jemalloc.conf") {
			t.Errorf("%s: no allocator drop-in conditioned on its library", dir)
		}
		if out, err := exec.Command("bash", "-n", "-c", s).CombinedOutput(); err != nil {
			t.Errorf("%s: %v %s", dir, err, out)
		}
	}
}
