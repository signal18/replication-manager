package cluster

import (
	"strings"
	"sync"
	"testing"

	"github.com/signal18/replication-manager/config"
)

func TestAppRandomPasswordWanted(t *testing.T) {
	for content, want := range map[string]bool{
		`value = "{{app.randompassword}}"`:                                          true,
		`value = "{{ app.randompassword }}"`:                                        true,
		`value = "{{apps.#(name==pg1).randompassword}}"`:                            false, // a sibling's: nothing to generate here
		`value = "{{apps.#(config.provAppConfigurator==postgres).randompassword}}"`: false,
		`value = "{{app.db.password}}"`:                                             false,
		`value = "plain"`:                                                           false,
	} {
		if got := appRandomPasswordWanted([]byte(content)); got != want {
			t.Fatalf("%s: wanted=%v, expected %v", content, got, want)
		}
	}
}

// The password is generated once, stored encrypted, and kept on a second call.
func TestApplyAppRandomPassword(t *testing.T) {
	c := &Cluster{Name: "c", Conf: &config.Config{}}
	cnf := &config.AppConfig{AppHost: "pg1"}
	if err := c.ApplyAppRandomPassword(cnf); err != nil || cnf.AppRandomPassword == "" {
		t.Fatalf("generated: %q %v", cnf.AppRandomPassword, err)
	}
	first := cnf.AppRandomPassword
	plain := c.Conf.GetDecryptedPassword("app-random-password", first)
	if len(plain) < 16 || plain == defaultDatabasePassword {
		t.Fatalf("a real password is expected, got %d characters", len(plain))
	}
	if err := c.ApplyAppRandomPassword(cnf); err != nil || cnf.AppRandomPassword != first {
		t.Fatal("an existing password is never replaced")
	}
	other := &config.AppConfig{AppHost: "pg2"}
	c.ApplyAppRandomPassword(other)
	if c.Conf.GetDecryptedPassword("app-random-password", other.AppRandomPassword) == plain {
		t.Fatal("two apps get two passwords")
	}
}

func TestAppEngineSuperuser(t *testing.T) {
	a := &App{Name: "pg1", AppConfig: &config.AppConfig{AppMonitorMode: "postgres", Deployment: config.NewDeploymentConfig()}}
	if appEngineSuperuser(a) != "postgres" {
		t.Fatalf("default superuser: %s", appEngineSuperuser(a))
	}
	a.AppConfig.Deployment.Variables = append(a.AppConfig.Deployment.Variables, config.VariableMapping{Name: "POSTGRES_USER", Value: "admin"})
	if appEngineSuperuser(a) != "admin" {
		t.Fatalf("the template's own superuser: %s", appEngineSuperuser(a))
	}
	plain := &App{Name: "web", AppConfig: &config.AppConfig{}}
	if appEngineSuperuser(plain) != "" {
		t.Fatal("an ordinary app has no engine superuser")
	}
}

// Adoption conditions that need no live cluster: only a monitored engine app with a
// generated password, and only over the default (or no) cluster password.
func TestAdoptEngineAppCredentialRefusals(t *testing.T) {
	c := &Cluster{Name: "c", Conf: &config.Config{}}
	c.Conf.Secrets = config.NewSecrets(map[string]config.Secret{"db-servers-credential": {Value: "root:mariadb"}})
	a := &App{Name: "pg1", Host: "pg1.c.svc.x", Port: "5432", AppConfig: &config.AppConfig{AppMonitorMode: "postgres", Deployment: config.NewDeploymentConfig()}}
	if c.adoptEngineAppCredential(a) {
		t.Fatal("no generated password, nothing to adopt")
	}
	c.ApplyAppRandomPassword(a.AppConfig)
	if c.adoptEngineAppCredential(a) {
		t.Fatal("the app is not a monitored server of the cluster: it is an app next to the database")
	}
	// a cluster that also monitors a server replication-manager did not deploy as an engine
	// app: the credential that was set is kept
	c.Servers = []*ServerMonitor{{Host: "pg1.c.svc.x", Port: "5432", ClusterGroup: c}, {Host: "db1.c.svc.x", Port: "3306", ClusterGroup: c}}
	c.Apps = appList{a}
	c.Conf.Secrets.Set("db-servers-credential", config.Secret{Value: "root:SetByTheOwner123"})
	if c.allServersAreEngineApps() || c.adoptEngineAppCredential(a) {
		t.Fatal("a credential somebody set is never replaced while another kind of server is monitored")
	}
	if !strings.HasSuffix(c.Conf.Secrets.Get("db-servers-credential").Value, "SetByTheOwner123") {
		t.Fatal("the credential must be untouched")
	}
	// every monitored server is an engine app: the inherited credential has no other consumer
	c.Servers = c.Servers[:1]
	if !c.allServersAreEngineApps() {
		t.Fatal("the only monitored server is the engine app")
	}
}

// The keys the PostgreSQL templates use resolve against the substitution object: the app's
// own generated password, the first PostgreSQL app's for a standby or a peer, and the
// first monitored server as the primary.
func TestRandomPasswordTemplateKeysResolve(t *testing.T) {
	c := &Cluster{Name: "c", Conf: &config.Config{}}
	sub := `{"app":{"name":"pg2","randompassword":"OWN"},` +
		`"apps":[{"name":"web","config":{"provAppConfigurator":""}},{"name":"pg1","config":{"provAppConfigurator":"postgres"},"randompassword":"FIRST"},{"name":"pg2","config":{"provAppConfigurator":"postgres"},"randompassword":"OWN"}],` +
		`"servers":[{"host":"pg1.c.svc.x","port":"5432"}]}`
	for key, want := range map[string]string{
		"{{app.randompassword}}": "OWN",
		"{{apps.#(config.provAppConfigurator==postgres).randompassword}}": "FIRST",
		"{{servers.0.host}}:{{servers.0.port}}":                           "pg1.c.svc.x:5432",
	} {
		got, err := c.ParseAppTemplate(key, sub)
		if err != nil || got != want {
			t.Fatalf("%s resolved to %q (%v), want %q", key, got, err, want)
		}
	}
}

// The standby and peer templates' key against the substitution object replication-manager really
// builds (not a hand-written one: the hand-written object kept a field the real one had dropped,
// prov-app-configurator, and every standby add was refused on 4.0.1): the first PostgreSQL app's
// generated password, selected by its monitor mode.
func TestStandbyPasswordKeyResolvesOnTheRealSubstitution(t *testing.T) {
	c := &Cluster{Name: "c", Conf: &config.Config{Timeout: 5}}
	c.Servers = serverList{&ServerMonitor{Id: "1", Host: "db1.c.svc.x", Port: "5432", ClusterGroup: c}}
	pg1 := &App{Id: "a1", Name: "db1", Host: "db1", Port: "5432", Mutex: &sync.Mutex{}, ClusterGroup: c,
		AppConfig: &config.AppConfig{AppMonitorMode: "postgres", AppRandomPassword: "FIRST"}}
	pg2 := &App{Id: "a2", Name: "db2", Host: "db2", Port: "5432", Mutex: &sync.Mutex{}, ClusterGroup: c,
		AppConfig: &config.AppConfig{AppMonitorMode: "postgres", AppRandomPassword: "OWN"}}
	c.Apps = []*App{pg1, pg2}
	sub, err := c.GetAppsSubstitutionJSon(pg2)
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.ParseAppTemplate("{{apps.#(config.appMonitorMode==postgres).randompassword}}", sub)
	if err != nil || got != "FIRST" {
		t.Fatalf("standby key resolved to %q (%v), want FIRST; substitution %s", got, err, sub)
	}
}

// A client's own template written before 4.0.1 still selects the primary's password by the old
// key, config.provAppConfigurator: the substitution object carries it, a copy of the monitor mode.
func TestLegacyConfiguratorKeyResolvesOnTheRealSubstitution(t *testing.T) {
	c := &Cluster{Name: "c", Conf: &config.Config{Timeout: 5}}
	c.Servers = serverList{&ServerMonitor{Id: "1", Host: "db1.c.svc.x", Port: "5432", ClusterGroup: c}}
	pg1 := &App{Id: "a1", Name: "db1", Host: "db1", Port: "5432", Mutex: &sync.Mutex{}, ClusterGroup: c,
		AppConfig: &config.AppConfig{AppMonitorMode: "postgres", AppRandomPassword: "FIRST"}}
	pg2 := &App{Id: "a2", Name: "db2", Host: "db2", Port: "5432", Mutex: &sync.Mutex{}, ClusterGroup: c,
		AppConfig: &config.AppConfig{AppMonitorMode: "postgres", AppRandomPassword: "OWN"}}
	c.Apps = []*App{pg1, pg2}
	c.Conf.Apps = []*config.AppConfig{pg1.AppConfig, pg2.AppConfig}
	sub, err := c.GetAppsSubstitutionJSon(pg2)
	if err != nil {
		t.Fatal(err)
	}
	for tpl, want := range map[string]string{
		"{{apps.#(config.provAppConfigurator==postgres).randompassword}}": "FIRST",
		"{{app.config.provAppConfigurator}}":                              "postgres",
		"{{config.apps.0.provAppConfigurator}}":                           "postgres",
		"{{apps.#(config.appMonitorMode==postgres).randompassword}}":      "FIRST",
	} {
		got, err := c.ParseAppTemplate(tpl, sub)
		if err != nil || got != want {
			t.Fatalf("%s resolved to %q (%v), want %q", tpl, got, err, want)
		}
	}
	// the copy is in the substitution only: the configuration keeps app-monitor-mode alone
	if pg1.AppConfig.ProvAppConfigurator != "" {
		t.Fatalf("the live configuration got the legacy key: %q", pg1.AppConfig.ProvAppConfigurator)
	}
}
