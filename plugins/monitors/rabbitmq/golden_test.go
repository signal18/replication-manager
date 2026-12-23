// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package rabbitmq

import (
	"fmt"
	"testing"

	"github.com/signal18/replication-manager/plugins/monitors"
	mt "github.com/signal18/replication-manager/plugins/monitors/monitortest"
)

func statusFrom(ov rmqOverview, nodes []rmqNode, queues []rmqQueue) *monitors.Status {
	return mt.WithChecks(Monitor{}, rabbitmqStatusFrom(ov, nodes, queues), nil)
}

// TestStatusGolden: what the check returns, per scenario (the golden recorded on develop before the move, #2702).
func TestStatusGolden(t *testing.T) {
	out := map[string]*monitors.Status{}
	// more queues than kept, a disk alarm, and a whole check
	var ov rmqOverview
	ov.RabbitMQVersion, ov.ClusterName = "4.1.4", "rabbit@a"
	ov.QueueTotals.Messages, ov.QueueTotals.MessagesReady, ov.QueueTotals.MessagesUnacked = 42, 40, 2
	ov.ObjectTotals.Connections, ov.ObjectTotals.Queues = 3, 40
	ov.MessageStats.PublishDetails.Rate, ov.MessageStats.DeliverGetDetails.Rate = 1.5, 2.25
	var qs []rmqQueue
	for i := 0; i < 40; i++ {
		qs = append(qs, rmqQueue{Name: fmt.Sprintf("q%02d", i), Vhost: "/", Messages: int64(i), Consumers: 1, State: "running"})
	}
	out["queues"] = statusFrom(ov, []rmqNode{{Name: "rabbit@a", Running: true, MemUsed: 50, MemLimit: 100, DiskFree: 1 << 30, FDUsed: 10, FDTotal: 1024}}, qs)
	out["disk_alarm"] = statusFrom(ov, []rmqNode{{Name: "rabbit@a", Running: true, DiskFreeAlarm: true}}, nil)
	out["node_down"] = statusFrom(ov, []rmqNode{{Name: "rabbit@a", Running: true, MemAlarm: true, MemUsed: 95, MemLimit: 100}, {Name: "rabbit@b", Running: false}}, nil)
	rmqHost, rmqPort := mt.HTTP(t, map[string]string{
		"/api/overview": `{"rabbitmq_version":"4.1.4","cluster_name":"rabbit@a","object_totals":{"connections":1,"channels":1,"exchanges":7,"queues":2,"consumers":1},"queue_totals":{"messages":5,"messages_ready":4,"messages_unacknowledged":1}}`,
		"/api/nodes":    `[{"name":"rabbit@a","running":true,"mem_used":50,"mem_limit":100,"disk_free":1000,"fd_used":5,"fd_total":100}]`,
		"/api/queues":   `{"items":[{"name":"orders","vhost":"/","messages":5,"messages_ready":4,"messages_unacknowledged":1,"consumers":1,"state":"running"}]}`,
	})
	out["check"] = mt.Check(t, Monitor{}, monitors.Target{Host: rmqHost, Port: rmqPort})
	mt.CompareStatuses(t, out)
}
