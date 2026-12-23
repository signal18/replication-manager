// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package kafka

import (
	"testing"

	"github.com/signal18/replication-manager/plugins/monitors"
	mt "github.com/signal18/replication-manager/plugins/monitors/monitortest"
)

func statusFrom(brokers int, controller int32, clusterID *string, version string, topics map[string]*kafkaTopicInfo, names []string) *monitors.Status {
	return mt.WithChecks(Monitor{}, kafkaStatusFrom(brokers, controller, clusterID, version, topics, names), nil)
}

// TestStatusGolden: what the check returns, per scenario (the golden recorded on develop before the move, #2702).
func TestStatusGolden(t *testing.T) {
	out := map[string]*monitors.Status{}
	// an under-replicated partition, then an offline one
	id := "abc"
	topics := func(offline int) map[string]*kafkaTopicInfo {
		return map[string]*kafkaTopicInfo{
			"__consumer_offsets": {name: "__consumer_offsets", partitions: 50, internal: true},
			"orders":             {name: "orders", partitions: 3, endOffsets: 120, offline: offline},
			"lines":              {name: "lines", partitions: 1, endOffsets: 7, underReplicated: 1},
		}
	}
	out["under_replicated"] = statusFrom(1, 1, &id, "3.9", topics(0), []string{"lines", "orders"})
	out["offline"] = statusFrom(3, 2, &id, "", topics(1), nil)
	out["empty"] = statusFrom(1, 1, nil, "4.0", map[string]*kafkaTopicInfo{}, nil)
	mt.CompareStatuses(t, out)
}
