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
