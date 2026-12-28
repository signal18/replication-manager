// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package kubernetes

import (
	"context"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kclient "k8s.io/client-go/kubernetes"
)

// ResourceSensorCheckEveryNHeartbeats throttles the Deployment/Pod reads behind WARN0212/WARN0215
// to a slow cadence; the caller preserves the states on the ticks in between so they do not flap
// (pstates contract).
const ResourceSensorCheckEveryNHeartbeats = 30

// SensorServer is a provisioned database server the resource sensor check reads: its name, its
// URL, and its last DBU reading (asked only when the Pod's prerequisites hold).
type SensorServer struct {
	Name string
	URL  string
	// Reading says whether a DBU reading was ever received and how old the last one is
	// (repman's own clock, stamped on ingest).
	Reading func() (received bool, age time.Duration)
}

// SensorStates are the two states of the check: WARN0212 (the namespace policy forbids the
// shared process namespace, cluster-scoped) and WARN0215 (a server's runtime prerequisites).
type SensorStates interface {
	// PolicyMissing raises WARN0212.
	PolicyMissing()
	// RuntimeBroken raises WARN0215 for url with its reason.
	RuntimeBroken(url, reason string)
	// Preserve keeps the state code as it was (a check that could not conclude).
	Preserve(code string)
}

// SensorRuntimeVerdict distinguishes a positively-confirmed sensor problem from "could not check
// this pass" -- the two must never be conflated, or a transient API hiccup would silently clear a
// real WARN0215.
type SensorRuntimeVerdict int

const (
	SensorHealthy SensorRuntimeVerdict = iota
	SensorUnconfirmed
	SensorBroken
)

// CheckResourceSensor observes, from the Kubernetes API, whether the DBU resource sensor can
// actually run -- both the provisioning-time precondition and the ongoing runtime reality, not
// just the Deployment template boolean:
//
//   - WARN0212: the database Deployment must carry shareProcessNamespace (so the sidecar reads the
//     DB cgroup via /proc/<pid>/root). Missing means the namespace policy (PodSecurity) forbade it
//     at provision, so provisioning fell back without it. Cluster-scoped: the namespace policy
//     applies to every server alike, so one missing Deployment is enough to raise it.
//   - WARN0215: per-server runtime prerequisites -- the DB Pod is Running, the dbjobs sidecar (the
//     container that actually runs collect_dbu) is Ready, and a reading has arrived within the
//     freshness window. A Deployment can carry the shareProcessNamespace policy correctly and still
//     not be delivering real data (Pod not scheduled yet, dbjobs crash-looping, sensor silently
//     failing every push).
//
// Both are derived from live state (not a stored flag), so they clear by themselves once the
// underlying condition is fixed and this re-observes it.
func (b *Backend) CheckResourceSensor(client kclient.Interface, servers []SensorServer, freshness time.Duration, st SensorStates) {
	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
	defer cancel()

	// The Deployment-policy scan (WARN0212, cluster-scoped) and the per-server runtime scan
	// (WARN0215) are tracked independently across the WHOLE loop: a confirmed runtime problem on
	// one server must never cut the scan short and leave a LATER server's missing
	// shareProcessNamespace undiscovered, so both warnings stay cluster-wide-accurate for this pass
	// regardless of which server triggers which condition.
	spnMissing := false
	deploymentPolicyUnconfirmed := false
	runtimeBroken := false
	runtimeUnconfirmed := false
	var runtimeBrokenURL, runtimeBrokenReason, firstUnconfirmedURL string

	for _, s := range servers {
		dep, err := client.AppsV1().Deployments(b.Settings.Namespace).Get(ctx, s.Name, metav1.GetOptions{})
		if err != nil {
			// A transient Get failure verifies NEITHER prerequisite for this server: it must not be
			// allowed to silently clear a real, previously-known WARN0212 (the policy could not be
			// re-checked) nor look confirmed-good on WARN0215 just because this pass could not
			// check either.
			deploymentPolicyUnconfirmed = true
			runtimeUnconfirmed = true
			if firstUnconfirmedURL == "" {
				firstUnconfirmedURL = s.URL
			}
			continue
		}
		if spn := dep.Spec.Template.Spec.ShareProcessNamespace; spn == nil || !*spn {
			spnMissing = true
			continue // still worth checking other servers' runtime prerequisites below
		}
		if runtimeBroken {
			// Already have a confirmed runtime problem to report this pass -- keep walking the loop
			// for the Deployment-policy scan above, just skip the (redundant) runtime check itself.
			continue
		}
		verdict, reason := b.ResourceSensorRuntimeIssue(ctx, client, s, freshness)
		switch verdict {
		case SensorBroken:
			runtimeBroken = true
			runtimeBrokenURL, runtimeBrokenReason = s.URL, reason
		case SensorUnconfirmed:
			runtimeUnconfirmed = true
			if firstUnconfirmedURL == "" {
				firstUnconfirmedURL = s.URL
			}
		}
	}

	if spnMissing {
		// A positively-confirmed missing capability always wins over an unrelated inconclusive
		// check on some OTHER server this same pass -- an unconfirmed condition elsewhere must never
		// suppress a confirmed one (finding: a real db1 failure was being swallowed by a transient
		// db2 API/RBAC error in the same scan).
		st.PolicyMissing()
	} else if deploymentPolicyUnconfirmed {
		st.Preserve("WARN0212")
	}

	switch {
	case runtimeBroken:
		st.RuntimeBroken(runtimeBrokenURL, runtimeBrokenReason)
	case runtimeUnconfirmed:
		// Explicitly SET (not merely preserved): a service whose sensor has never been positively
		// verified -- newly provisioned, or every check so far has been inconclusive
		// (missing/ambiguous Pod, API error) -- must get a tracked non-ready state from its very
		// FIRST observation, not only once a pre-existing WARN0215 already happens to exist
		// (PreserveState is a no-op when there is nothing to preserve).
		st.RuntimeBroken(firstUnconfirmedURL, "sensor state not yet verified")
	}
}

// ResourceSensorRuntimeIssue checks the runtime prerequisites the DBU sensor needs beyond the
// Deployment's shareProcessNamespace policy: a Running DB Pod, a Ready dbjobs sidecar, and a
// reading fresh enough to prove the sensor is actually delivering data, not just theoretically
// able to. An API error, an ambiguous Pod set, or a not-yet-scheduled Pod is SensorUnconfirmed --
// distinct from SensorHealthy -- so the caller preserves rather than clears the existing state.
func (b *Backend) ResourceSensorRuntimeIssue(ctx context.Context, client kclient.Interface, s SensorServer, freshness time.Duration) (SensorRuntimeVerdict, string) {
	pod, err := b.FindDatabasePod(ctx, client, s.Name)
	if err != nil {
		return SensorUnconfirmed, ""
	}
	if pod == nil {
		return SensorUnconfirmed, ""
	}
	jobsName := DBJobsContainerName(s.Name)
	jobsFound := false
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != jobsName {
			continue
		}
		jobsFound = true
		if !cs.Ready {
			return SensorBroken, fmt.Sprintf("dbjobs sidecar %s is not Ready on Pod %s", jobsName, pod.Name)
		}
	}
	if !jobsFound {
		return SensorBroken, fmt.Sprintf("dbjobs sidecar container %s not found on Pod %s", jobsName, pod.Name)
	}
	received, age := s.Reading()
	if !received {
		return SensorBroken, "no DBU reading has ever been received"
	}
	// The reading's age prefers repman's own clock (stamped on ingest), so a skewed sensor clock
	// cannot make a stale reading look fresh to this check either.
	if age > freshness {
		return SensorBroken, fmt.Sprintf("last DBU reading is %s old (window %s)", age.Round(time.Second), freshness)
	}
	return SensorHealthy, ""
}
