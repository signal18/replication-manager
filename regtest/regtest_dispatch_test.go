package regtest

import (
	"os"
	"regexp"
	"testing"
)

// Every test of the list has a dispatch in server/regtest.go: a listed test without one answered
// FAIL at once without running (13 cookie tests, a misspelled failover test, the master heartbeat
// failover test).
func TestEveryListedTestIsDispatched(t *testing.T) {
	src, err := os.ReadFile("../server/regtest.go")
	if err != nil {
		t.Skip("server/regtest.go not readable from here")
	}
	dispatched := map[string]bool{}
	for _, m := range regexp.MustCompile(`test\.Name == "(test[A-Za-z0-9]+)"`).FindAllStringSubmatch(string(src), -1) {
		dispatched[m[1]] = true
	}
	for _, name := range new(RegTest).GetTests() {
		if !dispatched[name] {
			t.Errorf("%s is listed but has no dispatch in server/regtest.go", name)
		}
	}
}
