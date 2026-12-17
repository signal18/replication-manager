package server

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	log "github.com/sirupsen/logrus"
)

// a cluster as AddCluster leaves it for createCluster: the instance's accounts (api-credentials
// and its ACL, the global settings) and the external accounts inherited from the default section
func newClusterInheritingDefaults(name string) *cluster.Cluster {
	cl := &cluster.Cluster{
		Name: name,
		Conf: &config.Config{
			Cloud18: true,
			Secrets: config.NewSecrets(map[string]config.Secret{
				"api-credentials":          {Value: "admin:adminpw,platform@ops.example:"},
				"api-credentials-external": {Value: "inherited@ext.example:extpw"},
			}),
			APIUsersACLAllow:         "admin:cluster db proxy prov global grant show,platform@ops.example:cluster show prov-cluster-provision::extsysops",
			APIUsersExternal:         "inherited@ext.example:extpw",
			APIUsersACLAllowExternal: "inherited@ext.example:db:" + name + ":extdbops",
		},
		APIUsers:       map[string]cluster.APIUser{},
		Grants:         config.GetGrantType(),
		Roles:          config.GetRoleType(),
		SecurityLogrus: log.New(),
	}
	cl.LoadAPIUsers()
	return cl
}

// createCluster drops the external accounts a new cluster inherits (a dynamic value: today's
// behaviour) and keeps the instance's accounts with the roles and grants their ACL gives every
// cluster, a new one included (user:grants::roles).
func TestCreateClusterKeepsTheInstanceAccounts(t *testing.T) {
	cl := newClusterInheritingDefaults("brand-new")
	if _, ok := cl.GetAPIUsers()["inherited@ext.example"]; !ok {
		t.Fatal("fixture: the inherited external account must be there before the drop")
	}
	repman := &ReplicationManager{Conf: &config.Config{}, Logrus: log.New()}
	repman.dropInheritedExternalUsers(cl)

	users := cl.GetAPIUsers()
	if _, ok := users["inherited@ext.example"]; ok {
		t.Error("an external account inherited from the default section must be dropped")
	}
	p, ok := users["platform@ops.example"]
	if !ok {
		t.Fatal("an account of api-credentials must stay on the new cluster")
	}
	if !p.Roles[config.RoleExtSysOps] || p.Roles[config.RoleVisitor] {
		t.Errorf("roles %v, want extsysops from the instance ACL", p.Roles)
	}
	if !p.Grants[config.GrantProvClusterProvision] || !p.Grants[config.GrantClusterShowBackups] || p.Grants[config.GrantDBBackup] {
		t.Errorf("grants %v, want the instance ACL's (cluster show prov-cluster-provision)", p.Grants)
	}
	if p.Password != "" {
		t.Error("an account declared without a password signs in with Cloud18 only")
	}
	if a := users["admin"]; !a.Grants[config.GrantGlobalSettings] {
		t.Error("admin keeps its grants")
	}
}

func TestValidInstanceACL(t *testing.T) {
	ok := []string{
		"admin:cluster db proxy prov global grant show",
		"admin:cluster global,ops@x.io:cluster show::extsysops",
		"admin:global-settings global-admin-show,dba:db:c1",
	}
	for _, v := range ok {
		if err := validInstanceACL("api-credentials-acl-allow", v); err != nil {
			t.Errorf("%q refused: %v", v, err)
		}
	}
	bad := []string{
		"ops@x.io:cluster::extsysops",    // admin lost
		"admin:cluster db",               // admin without global
		"admin:cluster global,justaname", // not user:grants
	}
	for _, v := range bad {
		if err := validInstanceACL("api-credentials-acl-allow", v); err == nil {
			t.Errorf("%q accepted", v)
		}
	}
	if err := validInstanceACL("api-credentials-acl-allow", "admin:global,ops@x.io:cluster::extsysop"); err == nil {
		t.Error("a misspelled role in user:grants::roles must be refused, not drop the entry silently")
	}
	if err := validInstanceACL("api-credentials-acl-discard", "admin:global"); err == nil {
		t.Error("a discard of admin's grants must be refused")
	}
	if err := validInstanceACL("api-credentials-acl-discard", "ops@x.io:db"); err != nil {
		t.Errorf("a discard list needs no admin entry: %v", err)
	}
	if !strings.Contains(validInstanceACL("api-credentials-acl-allow", "x").Error(), "user:grants") {
		t.Error("the error names the expected form")
	}
}
