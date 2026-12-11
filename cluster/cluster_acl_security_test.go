package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/config"
)

// The security remediation routes have their own rules: a user without the grant is refused.
func TestACL_SecurityRemediationRoutes(t *testing.T) {
	cl := setupACLTestCluster()
	cl.APIUsers["viewer"] = APIUser{User: "viewer", Grants: map[string]bool{config.GrantShow: true}}
	cl.APIUsers["dba"] = APIUser{User: "dba", Grants: map[string]bool{config.GrantDBConfigFlag: true, config.GrantDBShowVariables: true}}
	cl.APIUsers["ops"] = APIUser{User: "ops", Grants: map[string]bool{config.GrantClusterSettings: true}}
	base := "/api/clusters/" + cl.Name + "/security/"
	for _, c := range []struct {
		user, path string
		want       bool
	}{
		{"viewer", "remediation-plan", false},
		{"viewer", "apply-fix", false},
		{"viewer", "fix-state/SEC0100", false},
		{"dba", "remediation-plan", true},
		{"dba", "apply-fix", true},
		{"dba", "fix-state/SEC0100", false},
		{"ops", "remediation-plan", true},
		{"ops", "apply-fix", false},
		{"ops", "fix-state/SEC0100", true},
	} {
		if got := cl.IsURLPassACL(c.user, base+c.path, false); got != c.want {
			t.Errorf("%s on %s: got %v, want %v", c.user, c.path, got, c.want)
		}
	}
}

// A write sub-path of the backups needs db-backup: the read-only list rule never grants it.
func TestACL_BackupWriteNeedsDBBackup(t *testing.T) {
	cl := setupACLTestCluster()
	cl.APIUsers["ro"] = APIUser{User: "ro", Grants: map[string]bool{config.GrantClusterShowBackups: true}}
	cl.APIUsers["rw"] = APIUser{User: "rw", Grants: map[string]bool{config.GrantDBBackup: true}}
	base := "/api/clusters/" + cl.Name + "/backups"
	for _, c := range []struct {
		user, path string
		want       bool
	}{
		{"ro", "", true},
		{"ro", "/stats", true},
		{"ro", "/candidates", true},
		{"ro", "/binlog-copies", true},
		{"ro", "/verification-server", true},
		{"ro", "/verification-server/mark", false},
		{"rw", "/verification-server/mark", true},
		{"ro", "/123/delete", false},
		{"ro", "/123/unregister", false},
		{"rw", "/123/delete", true},
	} {
		if got := cl.IsURLPassACL(c.user, base+c.path, false); got != c.want {
			t.Errorf("%s on backups%s: got %v, want %v", c.user, c.path, got, c.want)
		}
	}
}
