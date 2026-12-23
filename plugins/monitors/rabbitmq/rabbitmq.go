// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package rabbitmq is the product monitor of RabbitMQ (app-monitor-mode = rabbitmq), over its
// management HTTP API on the app's port (15672, the rabbitmq template's): /api/overview (version,
// totals of queues, messages, connections, the publish and deliver rates), /api/nodes (each node
// running, its memory and disk alarms, file descriptors) and /api/queues (messages ready and
// unacknowledged per queue, the 32 largest kept, F4). Basic authentication with the app's
// RABBITMQ_DEFAULT_USER and RABBITMQ_DEFAULT_PASS (never logged); every call under the check's
// deadline (F2). A node not running or with a memory or disk alarm (publishers blocked) is an
// ERROR of the app (APPERR021), a queue's unacknowledged messages over its ready ones nothing: a
// consumer's business.
package rabbitmq

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/plugins/monitors"
)

func init() { monitors.Register(Monitor{}) }

// Monitor is the rabbitmq product monitor.
type Monitor struct{}

func (Monitor) Product() string          { return "rabbitmq" }
func (Monitor) ConfiguratorType() string { return configurator.TypeRabbitMQ }

// Graphs: what the Graphs page draws of a rabbitmq app.
func (Monitor) Graphs() []monitors.Graph {
	return []monitors.Graph{
		{Key: "publish_per_sec", Label: "Published", Chart: "Message rates", Unit: "messages/s"},
		{Key: "deliver_per_sec", Label: "Delivered", Chart: "Message rates", Unit: "messages/s"},
		{Key: "messages_ready", Label: "Ready", Chart: "Messages queued", Unit: "messages"},
		{Key: "messages_unacknowledged", Label: "Unacknowledged", Chart: "Messages queued", Unit: "messages"},
		{Key: "connections", Label: "Connections", Chart: "Connections and consumers", Unit: "count"},
		{Key: "consumers", Label: "Consumers", Chart: "Connections and consumers", Unit: "count"},
		{Key: "mem_used", Label: "Used", Chart: "Memory", Unit: monitors.GraphUnitBytes},
		{Key: "mem_limit", Label: "Limit", Chart: "Memory", Unit: monitors.GraphUnitBytes},
		{Key: "disk_free", Label: "Disk free", Chart: "Disk free", Unit: monitors.GraphUnitBytes},
	}
}

// The bounds of one check (F4): the queues kept, the bytes read of one answer, the queues asked.
const (
	maxRabbitMQQueues      = 32
	maxRabbitMQBody        = 4 << 20
	maxRabbitMQQueuesAsked = 500
)

type rmqOverview struct {
	RabbitMQVersion string `json:"rabbitmq_version"`
	ClusterName     string `json:"cluster_name"`
	ObjectTotals    struct {
		Connections int64 `json:"connections"`
		Channels    int64 `json:"channels"`
		Exchanges   int64 `json:"exchanges"`
		Queues      int64 `json:"queues"`
		Consumers   int64 `json:"consumers"`
	} `json:"object_totals"`
	QueueTotals struct {
		Messages        int64 `json:"messages"`
		MessagesReady   int64 `json:"messages_ready"`
		MessagesUnacked int64 `json:"messages_unacknowledged"`
	} `json:"queue_totals"`
	MessageStats struct {
		Publish        int64 `json:"publish"`
		PublishDetails struct {
			Rate float64 `json:"rate"`
		} `json:"publish_details"`
		DeliverGet        int64 `json:"deliver_get"`
		DeliverGetDetails struct {
			Rate float64 `json:"rate"`
		} `json:"deliver_get_details"`
	} `json:"message_stats"`
}

type rmqNode struct {
	Name          string `json:"name"`
	Running       bool   `json:"running"`
	MemAlarm      bool   `json:"mem_alarm"`
	DiskFreeAlarm bool   `json:"disk_free_alarm"`
	MemUsed       int64  `json:"mem_used"`
	MemLimit      int64  `json:"mem_limit"`
	DiskFree      int64  `json:"disk_free"`
	FDUsed        int64  `json:"fd_used"`
	FDTotal       int64  `json:"fd_total"`
}

type rmqQueue struct {
	Name            string `json:"name"`
	Vhost           string `json:"vhost"`
	Messages        int64  `json:"messages"`
	MessagesReady   int64  `json:"messages_ready"`
	MessagesUnacked int64  `json:"messages_unacknowledged"`
	Consumers       int64  `json:"consumers"`
	State           string `json:"state"`
}

func (Monitor) Refresh(ctx context.Context, t monitors.Target) (*monitors.Status, error) {
	base := "http://" + net.JoinHostPort(t.Host, t.Port)
	user := t.User
	if user == "" {
		user = "guest"
	}
	get := func(path string, v interface{}) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		if err != nil {
			return err
		}
		req.SetBasicAuth(user, t.Password)
		resp, err := monitors.HTTP.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(io.LimitReader(resp.Body, maxRabbitMQBody))
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("authentication refused (check the app's RABBITMQ_DEFAULT_USER and RABBITMQ_DEFAULT_PASS)")
		}
		if resp.StatusCode/100 != 2 {
			return fmt.Errorf("GET %s: %d", strings.SplitN(path, "?", 2)[0], resp.StatusCode)
		}
		return json.Unmarshal(b, v)
	}
	var ov rmqOverview
	if err := get("/api/overview", &ov); err != nil {
		return nil, err
	}
	var nodes []rmqNode
	if err := get("/api/nodes?columns=name,running,mem_alarm,disk_free_alarm,mem_used,mem_limit,disk_free,fd_used,fd_total", &nodes); err != nil {
		return nil, err
	}
	// the largest queues first, a page of them (the API sorts and pages on the server)
	var page struct {
		Items []rmqQueue `json:"items"`
	}
	q := fmt.Sprintf("/api/queues?page=1&page_size=%d&sort=messages&sort_reverse=true&columns=name,vhost,messages,messages_ready,messages_unacknowledged,consumers,state", maxRabbitMQQueuesAsked)
	if err := get(q, &page); err != nil {
		return nil, err
	}
	return rabbitmqStatusFrom(ov, nodes, page.Items), nil
}

// rabbitmqStatusFrom builds the status: the version, the totals, the rates, each node's memory and
// alarms, the maxRabbitMQQueues largest queues by messages; its findings are the Checks'. Pure,
// for tests.
func rabbitmqStatusFrom(ov rmqOverview, nodes []rmqNode, queues []rmqQueue) *monitors.Status {
	st := &monitors.Status{Flavor: "rabbitmq", Version: ov.RabbitMQVersion, Role: monitors.RoleStandalone, Values: map[string]string{}, Counters: map[string]int64{}, Observed: nodes}
	put := func(k, v string) {
		if v != "" {
			st.Values[k] = v
		}
	}
	i64 := func(n int64) string { return strconv.FormatInt(n, 10) }
	put("version", st.Version)
	put("flavor", st.Flavor)
	put("cluster_name", ov.ClusterName)
	put("connections", i64(ov.ObjectTotals.Connections))
	put("channels", i64(ov.ObjectTotals.Channels))
	put("exchanges", i64(ov.ObjectTotals.Exchanges))
	put("queues", i64(ov.ObjectTotals.Queues))
	put("consumers", i64(ov.ObjectTotals.Consumers))
	put("messages", i64(ov.QueueTotals.Messages))
	put("messages_ready", i64(ov.QueueTotals.MessagesReady))
	put("messages_unacknowledged", i64(ov.QueueTotals.MessagesUnacked))
	put("publish_per_sec", strconv.FormatFloat(ov.MessageStats.PublishDetails.Rate, 'f', 1, 64))
	put("deliver_per_sec", strconv.FormatFloat(ov.MessageStats.DeliverGetDetails.Rate, 'f', 1, 64))
	st.Counters["messages"] = ov.QueueTotals.Messages
	if len(nodes) > 1 {
		st.Role = monitors.RolePrimary
	}
	put("nodes", strconv.Itoa(len(nodes)))
	if len(nodes) == 1 {
		n := nodes[0]
		put("mem_used", i64(n.MemUsed))
		put("mem_limit", i64(n.MemLimit))
		put("disk_free", i64(n.DiskFree))
		put("fd_used", i64(n.FDUsed))
		put("fd_total", i64(n.FDTotal))
		if n.MemLimit > 0 {
			put("memory_pct", i64(n.MemUsed*100/n.MemLimit))
		}
	}
	sort.SliceStable(queues, func(a, b int) bool { return queues[a].Messages > queues[b].Messages })
	for i, q := range queues {
		if i >= maxRabbitMQQueues {
			break
		}
		name := q.Name
		if q.Vhost != "" && q.Vhost != "/" {
			name = q.Vhost + "/" + q.Name
		}
		put("queue_"+name+"_messages", i64(q.Messages))
		put("queue_"+name+"_unacknowledged", i64(q.MessagesUnacked))
		put("queue_"+name+"_consumers", i64(q.Consumers))
	}
	return st
}

// Checks: a node not running, else a resource alarm (memory or disk: publishers are blocked),
// both ERROR.
func (Monitor) Checks(st *monitors.Status, prev *monitors.Status) []monitors.Finding {
	nodes, _ := st.Observed.([]rmqNode)
	var down, alarms []string
	for _, n := range nodes {
		if !n.Running {
			down = append(down, n.Name)
			continue
		}
		if n.MemAlarm {
			alarms = append(alarms, n.Name+" memory")
		}
		if n.DiskFreeAlarm {
			alarms = append(alarms, n.Name+" disk")
		}
	}
	switch {
	case len(down) > 0:
		return []monitors.Finding{{Key: monitors.ErrHealth, Severity: "ERROR",
			Text: fmt.Sprintf("node(s) not running: %s", strings.Join(monitors.FirstN(down, 5), ", "))}}
	case len(alarms) > 0:
		return []monitors.Finding{{Key: monitors.ErrHealth, Severity: "ERROR",
			Text: fmt.Sprintf("resource alarm (%s): publishers are blocked", strings.Join(monitors.FirstN(alarms, 5), ", "))}}
	}
	return nil
}
