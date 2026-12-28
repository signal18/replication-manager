// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package rabbitmq

import (
	"fmt"
	"testing"

	"github.com/signal18/replication-manager/plugins/monitors"
)

// RabbitMQ: the totals and the largest queues kept, a resource alarm an ERROR
func TestRabbitMQStatusFrom(t *testing.T) {
	var ov rmqOverview
	ov.RabbitMQVersion = "4.1.4"
	ov.QueueTotals.Messages = 42
	var qs []rmqQueue
	for i := 0; i < 40; i++ {
		qs = append(qs, rmqQueue{Name: fmt.Sprintf("q%02d", i), Vhost: "/", Messages: int64(i)})
	}
	st := statusFrom(ov, []rmqNode{{Name: "rabbit@a", Running: true, MemUsed: 50, MemLimit: 100}}, qs)
	if st.Values["messages"] != "42" || st.Values["memory_pct"] != "50" || st.Version != "4.1.4" {
		t.Fatalf("values %v", st.Values)
	}
	if _, ok := st.Values["queue_q39_messages"]; !ok {
		t.Fatal("the largest queue is not kept")
	}
	if _, ok := st.Values["queue_q00_messages"]; ok {
		t.Fatal("more than the bound kept")
	}
	if len(st.Findings) != 0 {
		t.Fatalf("findings %v", st.Findings)
	}
	st = statusFrom(ov, []rmqNode{{Name: "rabbit@a", Running: true, DiskFreeAlarm: true}}, nil)
	if len(st.Findings) != 1 || st.Findings[0].Severity != "ERROR" || st.Findings[0].Key != monitors.ErrHealth {
		t.Fatalf("alarm %v", st.Findings)
	}
}
