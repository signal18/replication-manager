package cluster

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

type InterventionEntry struct {
	User             string    `json:"user"`
	Reason           string    `json:"reason"`
	Scope            string    `json:"scope"` // "cluster" or "global"
	StartedAt        time.Time `json:"startedAt"`
	EndedAt          time.Time `json:"endedAt,omitempty"`
	ScheduledAt      time.Time `json:"scheduledAt,omitempty"` // future start time (zero = immediate)
	AutoEndAt        time.Time `json:"autoEndAt,omitempty"`   // auto-unmute time (zero = manual)
	SuppressedAlerts int       `json:"suppressedAlerts"`
	// ServicesHold: the hold a stop of the cluster's services put on its failover while this
	// intervention runs (cluster_services_stop.go); cluster-start lifts it.
	ServicesHold *ServicesHold `json:"servicesHold,omitempty"`
	// EndPostponed: its scheduled end came while it carried a stop's hold, said once (the end waits
	// for the hold's lift)
	EndPostponed bool `json:"endPostponed,omitempty"`
}

var interventionMu sync.Mutex

func (cluster *Cluster) StartIntervention(user string, reason string, scope string) error {
	return cluster.StartInterventionAt(user, reason, scope, time.Now(), time.Time{})
}

func (cluster *Cluster) StartInterventionAt(user string, reason string, scope string, startAt time.Time, autoEndAt time.Time) error {
	interventionMu.Lock()
	defer interventionMu.Unlock()

	if cluster.IsIntervention {
		return fmt.Errorf("intervention already active since %s by %s",
			cluster.InterventionCurrent.StartedAt.Format(time.RFC3339), cluster.InterventionCurrent.User)
	}

	// If scheduled in the future, store as pending
	if startAt.After(time.Now().Add(30 * time.Second)) {
		entry := &InterventionEntry{
			User:        user,
			Reason:      reason,
			Scope:       scope,
			ScheduledAt: startAt,
			AutoEndAt:   autoEndAt,
		}
		cluster.InterventionPending = entry
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ALERT",
			"Intervention scheduled by %s at %s: %s — notifications will be muted", user, startAt.Format(time.RFC3339), reason)
		cluster.SetState("WARN0172", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["WARN0172"], startAt.Format(time.RFC3339), user, reason), ErrFrom: "INTERVENTION"})
		cluster.SaveInterventionHistory()
		return nil
	}

	entry := &InterventionEntry{
		User:      user,
		Reason:    reason,
		Scope:     scope,
		StartedAt: time.Now(),
		AutoEndAt: autoEndAt,
	}

	// Notify all channels BEFORE muting so the notification goes through
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ALERT",
		"Intervention started by %s: %s (scope: %s) — notifications are now muted", user, reason, scope)

	cluster.IsIntervention = true
	cluster.InterventionCurrent = entry
	cluster.InterventionSuppressedAlerts = 0

	cluster.SetState("WARN0173", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["WARN0173"], entry.StartedAt.Format(time.RFC3339), user, reason), ErrFrom: "INTERVENTION"})

	cluster.SaveInterventionHistory()
	return nil
}

func (cluster *Cluster) EndIntervention(user string) error {
	interventionMu.Lock()
	defer interventionMu.Unlock()

	if !cluster.IsIntervention {
		return fmt.Errorf("no active intervention")
	}

	cluster.InterventionCurrent.EndedAt = time.Now()
	cluster.InterventionCurrent.SuppressedAlerts = cluster.InterventionSuppressedAlerts
	if h := cluster.InterventionCurrent.ServicesHold; h != nil {
		// ended by hand (or its scheduled end) while a stop of the services holds the failover
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
			"Intervention ended by %s while the services stopped by %s were held: the hold is dropped, failover-mode stays %s (set it back by hand)", user, h.By, cluster.Conf.FailMode)
	}

	duration := cluster.InterventionCurrent.EndedAt.Sub(cluster.InterventionCurrent.StartedAt)
	suppressedCount := cluster.InterventionSuppressedAlerts
	reason := cluster.InterventionCurrent.Reason

	cluster.InterventionHistory = append(cluster.InterventionHistory, *cluster.InterventionCurrent)
	cluster.IsIntervention = false
	cluster.InterventionCurrent = nil
	cluster.InterventionSuppressedAlerts = 0

	// Notify all channels AFTER unmuting so the notification goes through
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ALERTOK",
		"Intervention ended by %s: %s. Duration: %s. Suppressed alerts: %d — notifications resumed",
		user, reason, duration.Round(time.Second), suppressedCount)

	cluster.SaveInterventionHistory()
	return nil
}

// CheckInterventionSchedule checks if a pending intervention should start
// or if an active intervention should auto-end. Called from the monitoring loop.
func (cluster *Cluster) CheckInterventionSchedule() {
	// Re-set warning states each tick (state machine is cleared per tick)
	if cluster.InterventionPending != nil && !cluster.IsIntervention {
		pending := cluster.InterventionPending
		cluster.SetState("WARN0172", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["WARN0172"], pending.ScheduledAt.Format(time.RFC3339), pending.User, pending.Reason), ErrFrom: "INTERVENTION"})
	}
	if cluster.IsIntervention && cluster.InterventionCurrent != nil {
		cur := cluster.InterventionCurrent
		reason := cur.Reason
		if h := cur.ServicesHold; h != nil && !h.OpenedIntervention {
			// an operator's intervention holding a stop of the services: the state names the stop too
			reason += fmt.Sprintf("; cluster services stopped by %s: failover held (failover-mode manual) until a start", h.By)
		}
		cluster.SetState("WARN0173", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(config.ClusterError["WARN0173"], cur.StartedAt.Format(time.RFC3339), cur.User, reason), ErrFrom: "INTERVENTION"})
	}

	// Check pending → start
	if cluster.InterventionPending != nil && !cluster.IsIntervention {
		if time.Now().After(cluster.InterventionPending.ScheduledAt) {
			pending := cluster.InterventionPending
			cluster.InterventionPending = nil
			cluster.StartInterventionAt(pending.User, pending.Reason, pending.Scope, time.Now(), pending.AutoEndAt)
		}
	}

	// Check active → auto-end
	if cluster.IsIntervention && cluster.InterventionCurrent != nil {
		// an intervention carrying the hold of a stop of the services ends with that hold: its
		// scheduled end waits for the start that lifts it (cluster_services_stop.go)
		interventionMu.Lock()
		var waitsFor string
		if cur := cluster.InterventionCurrent; cur != nil && !cur.AutoEndAt.IsZero() && time.Now().After(cur.AutoEndAt) && cur.ServicesHold != nil && !cur.EndPostponed {
			cur.EndPostponed = true // said once
			waitsFor = cur.ServicesHold.By
		}
		interventionMu.Unlock()
		if waitsFor != "" {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
				"Intervention's scheduled end waits: it carries the failover hold of the services stopped by %s, lifted by a start of the services", waitsFor)
		}
		if !cluster.InterventionCurrent.AutoEndAt.IsZero() && time.Now().After(cluster.InterventionCurrent.AutoEndAt) &&
			cluster.InterventionCurrent.ServicesHold == nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
				"Intervention auto-unmute triggered (scheduled end: %s)", cluster.InterventionCurrent.AutoEndAt.Format(time.RFC3339))
			cluster.EndIntervention("auto-unmute")
		}
	}
}

func (cluster *Cluster) IncrementSuppressedAlerts() {
	if cluster.IsIntervention {
		cluster.InterventionSuppressedAlerts++
	}
}

func (cluster *Cluster) SaveInterventionHistory() {
	path := filepath.Join(cluster.WorkingDir, "interventions.json")
	os.MkdirAll(filepath.Dir(path), 0755)

	data := struct {
		Current *InterventionEntry  `json:"current,omitempty"`
		Pending *InterventionEntry  `json:"pending,omitempty"`
		History []InterventionEntry `json:"history"`
	}{
		Current: cluster.InterventionCurrent,
		Pending: cluster.InterventionPending,
		History: cluster.InterventionHistory,
	}

	if bytes, err := json.MarshalIndent(data, "", "  "); err == nil {
		os.WriteFile(path, bytes, 0644)
	}
}

func (cluster *Cluster) LoadInterventionHistory() {
	path := filepath.Join(cluster.WorkingDir, "interventions.json")
	bytes, err := os.ReadFile(path)
	if err != nil {
		return
	}

	var data struct {
		Current *InterventionEntry  `json:"current,omitempty"`
		Pending *InterventionEntry  `json:"pending,omitempty"`
		History []InterventionEntry `json:"history"`
	}

	if err := json.Unmarshal(bytes, &data); err != nil {
		return
	}

	cluster.InterventionHistory = data.History
	if data.Current != nil {
		cluster.IsIntervention = true
		cluster.InterventionCurrent = data.Current
	}
	if data.Pending != nil {
		cluster.InterventionPending = data.Pending
	}
}
