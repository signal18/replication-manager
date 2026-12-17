package server

import (
	"slices"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	log "github.com/sirupsen/logrus"
)

// platformTestCluster is a cluster of the instance with its API users set directly (a sibling is
// only read).
func platformTestCluster(name string, users ...cluster.APIUser) *cluster.Cluster {
	cl := &cluster.Cluster{
		Name:           name,
		Conf:           &config.Config{Cloud18: true, Cloud18GitUser: "owner@partner.example", Secrets: config.NewSecrets(map[string]config.Secret{})},
		APIUsers:       map[string]cluster.APIUser{},
		Grants:         config.GetGrantType(),
		Roles:          config.GetRoleType(),
		SecurityLogrus: log.New(),
	}
	for _, u := range users {
		cl.APIUsers[u.User] = u
	}
	return cl
}

func platformTestUser(cl *cluster.Cluster, name, roles, grants string) cluster.APIUser {
	u := cluster.APIUser{User: name, Roles: map[string]bool{}}
	for _, r := range strings.Fields(roles) {
		u.Roles[r] = true
	}
	cl.SetUserGrants(&u, grants)
	return u
}

func platformTestRepman(cloud18 bool, clusters ...*cluster.Cluster) *ReplicationManager {
	repman := &ReplicationManager{
		Clusters: map[string]*cluster.Cluster{},
		Conf:     &config.Config{Cloud18: cloud18, Cloud18GitUser: "owner@partner.example"},
		Logrus:   log.New(),
	}
	for _, cl := range clusters {
		repman.Clusters[cl.Name] = cl
		repman.ClusterList = append(repman.ClusterList, cl.Name)
	}
	return repman
}

// siblings builds two clusters where the platform account is extsysops (with a grant set of its
// own), next to the owner (sysops dbops) and a per-cluster external dbops.
func platformSiblings() (*cluster.Cluster, *cluster.Cluster) {
	a := platformTestCluster("a")
	b := platformTestCluster("b")
	for _, cl := range []*cluster.Cluster{a, b} {
		cl.APIUsers["platform@ops.example"] = platformTestUser(cl, "platform@ops.example", config.RoleExtSysOps, "cluster show prov-cluster-provision")
		cl.APIUsers["owner@partner.example"] = platformTestUser(cl, "owner@partner.example", "sysops dbops", "cluster db proxy prov")
		cl.APIUsers["admin"] = platformTestUser(cl, "admin", "sysops dbops", "cluster db proxy prov")
	}
	a.APIUsers["dba@other.example"] = platformTestUser(a, "dba@other.example", config.RoleExtSysOps, "db")
	return a, b
}

// The platform's sysops is the account that is extsysops on every other cluster: never the owner
// (the Cloud18 git user), admin, or an external sysops of some clusters only.
func TestPlatformExtSysOpsIsOnEveryOtherCluster(t *testing.T) {
	a, b := platformSiblings()
	created := platformTestCluster("created")
	repman := platformTestRepman(true, a, b, created)

	from, accounts := repman.platformExtSysOps(created)
	if from != a {
		t.Fatalf("the accounts are copied from the first other cluster, got %v", from)
	}
	if !slices.Equal(accounts, []string{"platform@ops.example"}) {
		t.Fatalf("platform accounts %v, want only the extsysops of every other cluster", accounts)
	}

	// an instance that is not Cloud18: nothing
	if _, accounts := platformTestRepman(false, a, b, created).platformExtSysOps(created); len(accounts) != 0 {
		t.Fatalf("not a Cloud18 instance: no platform account, got %v", accounts)
	}
	// the first cluster of the instance: nothing to follow
	alone := platformTestCluster("alone")
	if _, accounts := platformTestRepman(true, alone).platformExtSysOps(alone); len(accounts) != 0 {
		t.Fatalf("the only cluster: no platform account, got %v", accounts)
	}
	// a single other cluster: its external sysops may be a service sold for it, never inferred
	if _, accounts := platformTestRepman(true, a, created).platformExtSysOps(created); len(accounts) != 0 {
		t.Fatalf("one other cluster only: no platform account, got %v", accounts)
	}
	// an account that is also sysops on the others is an owner, not the platform's extsysops
	for _, o := range []*cluster.Cluster{a, b} {
		o.APIUsers["both@ops.example"] = platformTestUser(o, "both@ops.example", "sysops extsysops", "cluster")
	}
	if _, accounts := repman.platformExtSysOps(created); slices.Contains(accounts, "both@ops.example") {
		t.Fatal("an account that is also sysops must not be copied as the platform's")
	}
	// one other cluster without it: a per-cluster relationship, not the platform's
	c := platformTestCluster("c")
	if _, accounts := platformTestRepman(true, a, b, c, created).platformExtSysOps(created); len(accounts) != 0 {
		t.Fatalf("one cluster without the account: no platform account, got %v", accounts)
	}
}

// A cluster created on a Cloud18 instance (createCluster, StartCluster) gets the platform account
// with the role and grants it has on the other clusters, SSO-only as it is there, and passes the
// cluster ACL with its Cloud18 session; nothing else is copied; a second call adds nothing.
func TestAddPlatformExtSysOpsToANewCluster(t *testing.T) {
	a, b := platformSiblings()
	created := platformTestCluster("created")
	repman := platformTestRepman(true, a, b, created)

	added := repman.AddPlatformExtSysOps(created)
	if !slices.Equal(added, []string{"platform@ops.example"}) {
		t.Fatalf("added %v, want the platform account", added)
	}
	u, ok := created.GetAPIUsers()["platform@ops.example"]
	if !ok {
		t.Fatal("the platform account is not a user of the new cluster")
	}
	if !u.Roles[config.RoleExtSysOps] || u.Roles[config.RoleSysOps] {
		t.Fatalf("roles %v, want extsysops only", u.Roles)
	}
	want := a.GetAPIUsers()["platform@ops.example"].Grants
	for g, v := range want {
		if v && !u.Grants[g] {
			t.Errorf("grant %s of the other clusters is missing", g)
		}
	}
	for g, v := range u.Grants {
		if v && !want[g] {
			t.Errorf("grant %s is not one the other clusters give", g)
		}
	}
	if u.Password != "" {
		t.Error("the platform account signs in with Cloud18: no local password")
	}
	if !created.IsValidACL("platform@ops.example", "", "/api/clusters/created", "oidc") {
		t.Error("the platform account's Cloud18 session must pass the new cluster's ACL")
	}
	for _, other := range []string{"dba@other.example", "owner@partner.example"} {
		if _, ok := created.GetAPIUsers()[other]; ok {
			t.Errorf("%s must not be copied", other)
		}
	}
	if again := repman.AddPlatformExtSysOps(created); len(again) != 0 {
		t.Fatalf("a second call added %v", again)
	}
}

// No change on an instance that is not Cloud18.
func TestAddPlatformExtSysOpsNotCloud18(t *testing.T) {
	a, b := platformSiblings()
	created := platformTestCluster("created")
	created.Conf.Cloud18 = false
	repman := platformTestRepman(false, a, b, created)
	if added := repman.AddPlatformExtSysOps(created); len(added) != 0 {
		t.Fatalf("added %v on an instance that is not Cloud18", added)
	}
	if len(created.GetAPIUsers()) != 0 {
		t.Fatalf("users %v, want none", created.GetAPIUsers())
	}
}
