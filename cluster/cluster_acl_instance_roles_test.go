package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/config"
)

// An instance ACL entry with roles and no cluster list (user:grants::roles) gives its grants and
// its roles on every cluster; a list of cluster names in that place is never read as roles, and
// the existing forms keep their meaning.
func TestInstanceACLRolesOnEveryCluster(t *testing.T) {
	cl := &Cluster{Name: "new-one", Conf: &config.Config{}}
	acls := cl.GetClusterUserAllowACLs("platform@x.io:cluster show::extsysops," +
		"named@x.io:db::c1 c2," +
		"plain@x.io:db," +
		"scoped@x.io:db:new-one:extdbops," +
		"elsewhere@x.io:db:c1:extdbops")

	if a, ok := acls["platform@x.io"]; !ok || a.Roles != "extsysops" || a.ACLs != "cluster show" {
		t.Errorf("user:grants::roles must apply on every cluster with its roles, got %+v (found %v)", a, ok)
	}
	if _, ok := acls["named@x.io"]; ok {
		t.Error("user:grants::<cluster names> must not apply to another cluster, nor read the names as roles")
	}
	if a, ok := acls["plain@x.io"]; !ok || a.Roles != "" {
		t.Errorf("user:grants applies everywhere without a role, got %+v (found %v)", a, ok)
	}
	if a, ok := acls["scoped@x.io"]; !ok || a.Roles != "extdbops" {
		t.Errorf("user:grants:cluster:roles keeps its meaning, got %+v (found %v)", a, ok)
	}
	if _, ok := acls["elsewhere@x.io"]; ok {
		t.Error("an entry for another cluster does not apply")
	}
}
