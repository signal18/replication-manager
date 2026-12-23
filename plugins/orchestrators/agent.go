// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package orchestrators

// SMT (hyperthreading) and the DBU core (#1958): the facts of a node the cluster's capacity
// and its CPU quotas use (cluster/smt.go, where the resource-manager-smt-gain is explained).
// Moved unchanged with Agent from the cluster package.

// Agent is one node an orchestrator runs services on.
type Agent struct {
	Id           string `json:"id"`
	HostName     string `json:"hostName"`
	CpuCores     int64  `json:"cpuCores"`
	CpuThreads   int64  `json:"cpuThreads"` // logical CPUs; above CpuCores the node runs SMT (smt.go)
	CpuFreq      int64  `json:"cpuFreq"`
	MemBytes     int64  `json:"memBytes"`
	MemFreeBytes int64  `json:"memFreeBytes"`
	OsKernel     string `json:"osKernel"`
	OsName       string `json:"osName"`
	Status       string `json:"status"`
	Version      string `json:"version"`
}

// HasSMT reports whether the agent's node runs more threads than cores.
func (a Agent) HasSMT() bool {
	return a.CpuCores > 0 && a.CpuThreads > a.CpuCores
}

// ThreadsPerCore is the node's logical CPUs per physical core, 1 without SMT.
func (a Agent) ThreadsPerCore() float64 {
	if !a.HasSMT() {
		return 1
	}
	return float64(a.CpuThreads) / float64(a.CpuCores)
}

// smtGain clamps the configured gain to what the node can give: at least 1 (no
// loss), at most its threads per core (each thread a full core).
func (a Agent) smtGain(gain float64) float64 {
	if gain < 1 {
		return 1
	}
	if tpc := a.ThreadsPerCore(); gain > tpc {
		return tpc
	}
	return gain
}

// CoreEquivalents is the node's CPU capacity in real cores: cores x gain on an
// SMT node, its cores otherwise.
func (a Agent) CoreEquivalents(gain float64) float64 {
	if !a.HasSMT() || gain <= 1 {
		return float64(a.CpuCores)
	}
	return float64(a.CpuCores) * a.smtGain(gain)
}

// CPUQuotaFactor is the logical CPUs of quota one DBU core needs on the node to
// deliver a real core: threads per core / gain on an SMT node, 1 otherwise.
func (a Agent) CPUQuotaFactor(gain float64) float64 {
	if !a.HasSMT() || gain <= 1 {
		return 1
	}
	return a.ThreadsPerCore() / a.smtGain(gain)
}
