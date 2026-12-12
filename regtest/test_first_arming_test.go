package regtest

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// The first-arming tests (#2508) run by name only: they reset binary logs and restart a cluster's
// monitoring, so they are out of the list ALL runs and out of testTargets (TestTargetsDeclared ties
// testTargets to that list); the server dispatches each by name and the list's comment names them.
func TestFirstArmingRegistration(t *testing.T) {
	server, err := os.ReadFile("../server/regtest.go")
	if err != nil {
		t.Fatal(err)
	}
	list, err := os.ReadFile("regtest.go")
	if err != nil {
		t.Fatal(err)
	}
	for name, fn := range map[string]string{
		"testFirstArmingLoneServer":             "TestFirstArmingLoneServer",
		"testFirstArmingLoneServerBootstrap":    "TestFirstArmingLoneServerBootstrap",
		"testFirstArmingAddSecondServer":        "TestFirstArmingAddSecondServer",
		"testFirstArmingTwoStandalone":          "TestFirstArmingTwoStandalone",
		"testFirstArmingLoneChild":              "TestFirstArmingLoneChild",
		"testFirstArmingStaleActivePassiveFlag": "TestFirstArmingStaleActivePassiveFlag",
		"testFirstArmingDumpCountAlone":         "TestFirstArmingDumpCountAlone",
		"testFirstArmingReplicaProof":           "TestFirstArmingReplicaProof",
		"testFirstArmingSlotsAlone":             "TestFirstArmingSlotsAlone",
		"testSavedMasterReplicasDown":           "TestSavedMasterReplicasDown",
		"testSavedMasterChanged":                "TestSavedMasterChanged",
		"testSavedMasterUpgrade":                "TestSavedMasterUpgrade",
	} {
		if slices.Contains(tests, name) {
			t.Errorf("%s must be named-only, it is in the list ALL runs", name)
		}
		if _, ok := testTargets[name]; ok {
			t.Errorf("%s must not be in testTargets: a named-only test checks its own shape", name)
		}
		if !strings.Contains(string(server), `test.Name == "`+name+`"`) || !strings.Contains(string(server), "regtest."+fn+"(cl, test.ConfigFile, &test)") {
			t.Errorf("server/regtest.go does not dispatch %s", name)
		}
		if !strings.Contains(string(list), name) {
			t.Errorf("regtest.go does not describe %s as run by name", name)
		}
	}
}
