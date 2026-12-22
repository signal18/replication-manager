// testReseedWarnLifetimeAfterFailover (#2398): how long does the WARN0392 of a refused replica last?
//
// It is the failover scenario of testReseedCoverageAfterFailover (the committed assertions all run), with
// two more observations on the replica the reseed request targeted (db2):
//
//   - After the refusal for the replica's own transactions (phase 1) its WARN0392 is read once per monitoring
//     interval for 64 heartbeats of the monitor. The cluster-level WARN0111 verdict is launched every 30th
//     heartbeat and finds backup B servable by retention; it must not close the WARN0392 of a replica whose
//     own transactions the backup lacks. In every sample the warning must be held by that replica only, name
//     it and the reason, and WARN0111 must be closed (the premise: the verdict finds a servable backup).
//   - After the passing request (phase 2) has restored, the WARN0392 of that replica must be closed.
//
// The two added observations only read the state machine. The scenario they ride on does not: it runs the
// failover of testReseedCoverageAfterFailover, which changes the topology, purges binary logs and restores a
// backup, so it runs only on a disposable cluster (reseedCoverageSkip refuses any other). It is not in the ALL
// list. Run by name:
// /api/clusters/<cluster>/tests/actions/run/testReseedWarnLifetimeAfterFailover
package regtest

import (
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster"
)

func (regtest *RegTest) TestReseedWarnLifetimeAfterFailover(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	if why := reseedCoverageSkip(cl); why != "" {
		test.SkipReason = why
		return false
	}
	r := &reseedCoverageRun{cl: cl, started: time.Now(), lifetime: true}
	defer func() { r.report() }()
	return r.run()
}

// reseedRefusalOf reads the WARN0392 of one server in the states of the last completed monitor tick (the view
// IsInState reads): whether that server holds it, and its description. The state is keyed by the server's URL.
func (r *reseedCoverageRun) reseedRefusalOf(s *cluster.ServerMonitor) (bool, string) {
	for _, st := range r.cl.StateMachine.GetLastTickStates() {
		if st.ErrKey == "WARN0392" && st.ServerUrl == s.URL {
			return true, st.ErrDesc
		}
	}
	return false, ""
}

// reseedRefusalHolders lists the servers other than target that hold a WARN0392 in the last completed tick.
func (r *reseedCoverageRun) reseedRefusalHolders(target *cluster.ServerMonitor) []string {
	var others []string
	for _, st := range r.cl.StateMachine.GetLastTickStates() {
		if st.ErrKey == "WARN0392" && st.ServerUrl != target.URL {
			others = append(others, st.ServerUrl)
		}
	}
	return others
}

// observeWarnLifetime reads the WARN0392 of target, and WARN0111, once per monitoring interval until the monitor's
// heartbeat counter has advanced by 64 (or a deadline). A sample is not a heartbeat: a heartbeat may pass between two
// samples. The counter values at both ends tell how many multiples of 30 it crossed, the value at which the monitor
// launches the cluster backup verdict (cluster/cluster.go, heartbeats%30 == 0). Each crossing is an opportunity for
// an evaluation, not proof of one: the completion of each launch is not observed, and neither is which backup an
// evaluation chose.
func (r *reseedCoverageRun) observeWarnLifetime(prefix string, target *cluster.ServerMonitor, reasonHas string) {
	cl := r.cl
	sm := cl.StateMachine
	tick := time.Duration(cl.Conf.MonitoringTicker) * time.Second
	hb0 := sm.GetHeartbeats()
	deadline := time.Now().Add(tick*70 + 30*time.Second)
	samples, absent, wrongText, otherHolder, w111 := 0, 0, 0, 0, 0
	for sm.GetHeartbeats() < hb0+64 && time.Now().Before(deadline) {
		time.Sleep(tick)
		samples++
		present, desc := r.reseedRefusalOf(target)
		switch {
		case !present:
			absent++
		case !strings.Contains(desc, target.URL) || !strings.Contains(desc, reasonHas):
			wrongText++
		}
		if len(r.reseedRefusalHolders(target)) > 0 {
			otherHolder++
		}
		if sm.IsInStateList("WARN0111") {
			w111++
		}
	}
	hb1 := sm.GetHeartbeats()
	crossed := hb1/30 - hb0/30
	r.note("warn_lifetime_"+prefix, map[string]any{"heartbeats_before": hb0, "heartbeats_after": hb1, "multiples_of_30_crossed": crossed, "samples": samples,
		"samples_without_target_WARN0392": absent, "samples_with_other_text": wrongText, "samples_with_another_server_holding_WARN0392": otherHolder, "samples_with_WARN0111": w111})
	r.check(prefix+" [lifetime] the heartbeat counter crossed at least two multiples of 30, when the monitor launches the cluster verdict (completion of each launch not observed)",
		samples > 0 && crossed >= 2, "heartbeats %d -> %d, %d multiples of 30, %d samples (about one per interval, not one per heartbeat)", hb0, hb1, crossed, samples)
	r.check(prefix+" [lifetime] the WARN0392 of "+target.URL+" is open in every sample", samples > 0 && absent == 0, "%d of %d samples without it", absent, samples)
	r.check(prefix+" [lifetime] that warning names the replica and the refusal reason in every sample", samples > 0 && wrongText == 0, "%d of %d samples with another text (reason %q)", wrongText, samples, reasonHas)
	r.check(prefix+" [lifetime] no other server holds a WARN0392 in any sample", otherHolder == 0, "%d of %d samples", otherHolder, samples)
	r.check(prefix+" [lifetime] WARN0111 is closed in every sample (the premise: the cluster verdict finds a servable backup)", w111 == 0, "%d of %d samples with it open", w111, samples)
}

// warnClosedAfterRestore: once the restore of the passing request has completed, the WARN0392 of target is closed.
// It is read once per monitoring interval, for up to 5 intervals. What it shows is that the warning is closed after
// the restore; when it was cleared is not determined (the passing request clears it where the check passes,
// cluster/srv_job_backup.go clearReseedRefusal, source-read).
func (r *reseedCoverageRun) warnClosedAfterRestore(target *cluster.ServerMonitor) {
	tick := time.Duration(r.cl.Conf.MonitoringTicker) * time.Second
	firstClosed := 0
	for i := 1; i <= 5 && firstClosed == 0; i++ {
		time.Sleep(tick)
		if present, _ := r.reseedRefusalOf(target); !present {
			firstClosed = i
		}
	}
	r.note("warn_closed_after_restore", map[string]any{"first_sample_with_the_warning_closed": firstClosed, "samples_allowed": 5})
	r.check("1 [lifetime] after the restore completed, the WARN0392 of "+target.URL+" is closed", firstClosed > 0, "first sample with it closed: %d of at most 5 (one per monitoring interval)", firstClosed)
}
