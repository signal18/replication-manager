package cluster

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// A tick that panics ends that tick only: runTick returns, the next tick runs, and ERR00145 is
// raised for the ticks after it.
func TestRunTickSurvivesAPanic(t *testing.T) {
	c := &Cluster{Name: "c1", Conf: &config.Config{}}
	c.StateMachine = new(state.StateMachine)
	c.StateMachine.Init()
	c.runTick(func() { var m map[string]int; m["x"] = 1 }) // a nil map write: a runtime panic
	ran := false
	c.runTick(func() { ran = true })
	if !ran {
		t.Fatal("the tick after a panic did not run")
	}
	p := c.tickPanic.Load()
	if p == nil || !strings.Contains(p.what, "nil map") {
		t.Fatalf("panic not recorded: %+v", p)
	}
	c.runTick(func() { var m map[string]int; m["x"] = 1 })
	if p := c.tickPanic.Load(); p.count != 2 {
		t.Fatalf("the same panic twice: count %d, want 2", p.count)
	}
	c.raiseTickPanicState()
	if !c.StateMachine.CurState.Search("ERR00145") {
		t.Fatal("ERR00145 not raised after a panicking tick")
	}
}
