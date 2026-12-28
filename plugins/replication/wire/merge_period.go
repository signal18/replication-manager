// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package wire

// The self-tuning of the merge period (CDC_CORE.md "Self-tuning merge period"): a consolidated
// destination (ColumnStore, DuckDB, S3) merges its staging every merge interval, unless its
// merges take long: then it waits MergeSelfTuneFactor times their average duration, so that at
// most half of the time is spent merging, up to its maximum (merge_interval_max_ms). The
// computation is here, shared by the plugin (which schedules the merges) and replication-manager
// (which reads the same numbers in the status).

const (
	// MergeSelfTuneFactor: the merge period is at least this many times the average merge duration
	MergeSelfTuneFactor = 2
	// MergeIntervalMaxDefault: the maximum merge period, in seconds, when none is set
	MergeIntervalMaxDefault = 3600
	// MergeIntervalMaxCap: no merge period above one day (the staging grows on the target's disk
	// until its merge, F3)
	MergeIntervalMaxCap = 86400
	// mergeAvgWeight: the weight of the last merge in the moving average of the durations (an
	// exponential moving average, 1/mergeAvgWeight each: the last ~2*mergeAvgWeight merges count)
	mergeAvgWeight = 4
)

// MergeAvgMs is the moving average of the merge durations after a merge that took tookMs: the
// first merge (avgMs 0) gives its own duration, each next one moves the average by a quarter
// of the difference (an exponential moving average).
func MergeAvgMs(avgMs, tookMs int64) int64 {
	if tookMs < 0 {
		tookMs = 0
	}
	if avgMs <= 0 {
		return tookMs
	}
	return avgMs + (tookMs-avgMs)/mergeAvgWeight
}

// MergeIntervalMaxMs is the maximum merge period of a plugin, in ms: maxMs, MergeIntervalMaxDefault
// when 0 (unset), at most MergeIntervalMaxCap, never below the merge interval minMs (a maximum
// equal to the minimum turns the self-tuning off).
func MergeIntervalMaxMs(minMs, maxMs int) int64 {
	m := int64(maxMs)
	if m <= 0 {
		m = MergeIntervalMaxDefault * 1000
	}
	if m > MergeIntervalMaxCap*1000 {
		m = MergeIntervalMaxCap * 1000
	}
	if m < int64(minMs) {
		m = int64(minMs)
	}
	return m
}

// MergePeriodMs is the merge period of a plugin whose merge interval is minMs and maximum maxMs
// (as configured: MergeIntervalMaxMs resolves it), given the average merge duration avgMs:
// max(minMs, MergeSelfTuneFactor x avgMs), clamped at the maximum. behind: the merges cannot keep
// up at the maximum (MergeSelfTuneFactor x avgMs is over it): the period is clamped and the
// staging grows. A merge interval of 0 (each checkpoint applied, or merged every round) and a
// maximum equal to the minimum (the off-switch) give minMs, never behind.
func MergePeriodMs(minMs, maxMs int, avgMs int64) (periodMs int64, behind bool) {
	lo := int64(minMs)
	if lo <= 0 {
		return 0, false
	}
	hi := MergeIntervalMaxMs(minMs, maxMs)
	if hi <= lo {
		return lo, false
	}
	want := MergeSelfTuneFactor * avgMs
	switch {
	case want <= lo:
		return lo, false
	case want > hi:
		return hi, true
	}
	return want, false
}
