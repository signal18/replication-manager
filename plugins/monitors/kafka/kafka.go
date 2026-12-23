// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package kafka is the product monitor of Apache Kafka (app-monitor-mode = kafka), over the
// Kafka protocol with franz-go (pure Go; the same client as the Kafka CDC destination, T2): a
// Metadata request (the brokers, the controller, every topic and its partitions, their leader and
// in-sync replicas) and a ListOffsets of the latest offsets, summed per topic (the messages written
// into it since its start, compaction and retention aside). Every call under the check's deadline
// (F2); the topics whose offsets are read are bounded (F4). PLAINTEXT, as the app template's
// listener on the cluster network. A partition without a leader is an ERROR of the app
// (APPERR021: its messages cannot be read or written), one whose in-sync replicas are fewer than
// its replicas a WARNING.
package kafka

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/plugins/monitors"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"github.com/twmb/franz-go/pkg/kversion"
)

func init() { monitors.Register(Monitor{}) }

// Monitor is the kafka product monitor.
type Monitor struct{}

func (Monitor) Product() string          { return "kafka" }
func (Monitor) ConfiguratorType() string { return configurator.TypeKafka }

// Graphs: what the Graphs page draws of a kafka app.
func (Monitor) Graphs() []monitors.Graph {
	return []monitors.Graph{
		{Key: "end_offsets", Label: "Messages", Chart: "Messages produced", Unit: "messages", Counter: true},
		{Key: "brokers", Label: "Brokers", Chart: "Brokers", Unit: "brokers"},
		{Key: "topics", Label: "Topics", Chart: "Topics and partitions", Unit: "count"},
		{Key: "partitions", Label: "Partitions", Chart: "Topics and partitions", Unit: "count"},
		{Key: "offline_partitions", Label: "Offline", Chart: "Partitions at risk", Unit: "partitions"},
		{Key: "under_replicated_partitions", Label: "Under-replicated", Chart: "Partitions at risk", Unit: "partitions"},
	}
}

// maxKafkaTopics bounds the topics whose end offsets one check reads and keeps (F4).
const maxKafkaTopics = 32

// kafkaTopicInfo is what one check keeps of a topic.
type kafkaTopicInfo struct {
	name                     string
	partitions               int
	offline, underReplicated int
	internal                 bool
	endOffsets               int64
}

func (Monitor) Refresh(ctx context.Context, t monitors.Target) (*monitors.Status, error) {
	cl, err := kgo.NewClient(kgo.SeedBrokers(net.JoinHostPort(t.Host, t.Port)), kgo.DialTimeout(t.Timeout))
	if err != nil {
		return nil, err
	}
	defer cl.Close()
	meta := kmsg.NewPtrMetadataRequest()
	meta.Topics = nil // every topic
	mresp, err := meta.RequestWith(ctx, cl)
	if err != nil {
		return nil, fmt.Errorf("metadata: %w", err)
	}
	topics := map[string]*kafkaTopicInfo{}
	for _, tp := range mresp.Topics {
		if tp.Topic == nil || kerr.ErrorForCode(tp.ErrorCode) != nil {
			continue
		}
		ti := &kafkaTopicInfo{name: *tp.Topic, partitions: len(tp.Partitions), internal: tp.IsInternal || strings.HasPrefix(*tp.Topic, "__")}
		for _, p := range tp.Partitions {
			if p.Leader < 0 {
				ti.offline++
			} else if len(p.ISR) < len(p.Replicas) {
				ti.underReplicated++
			}
		}
		topics[ti.name] = ti
	}
	// the end offsets of the user topics, the first maxKafkaTopics by name
	var names []string
	for n, ti := range topics {
		if !ti.internal {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	if len(names) > maxKafkaTopics {
		names = names[:maxKafkaTopics]
	}
	if len(names) > 0 {
		lo := kmsg.NewPtrListOffsetsRequest()
		for _, n := range names {
			rt := kmsg.NewListOffsetsRequestTopic()
			rt.Topic = n
			for p := 0; p < topics[n].partitions; p++ {
				rp := kmsg.NewListOffsetsRequestTopicPartition()
				rp.Partition, rp.Timestamp = int32(p), -1 // latest
				rt.Partitions = append(rt.Partitions, rp)
			}
			lo.Topics = append(lo.Topics, rt)
		}
		// sharded by franz-go to each partition's leader
		for _, sh := range cl.RequestSharded(ctx, lo) {
			if sh.Err != nil {
				continue
			}
			r, ok := sh.Resp.(*kmsg.ListOffsetsResponse)
			if !ok {
				continue
			}
			for _, rt := range r.Topics {
				for _, rp := range rt.Partitions {
					if kerr.ErrorForCode(rp.ErrorCode) == nil && topics[rt.Topic] != nil && rp.Offset > 0 {
						topics[rt.Topic].endOffsets += rp.Offset
					}
				}
			}
		}
	}
	// Metadata carries no release: the broker's ApiVersions names the closest one
	version := ""
	if av, err := kmsg.NewPtrApiVersionsRequest().RequestWith(ctx, cl); err == nil && av.ErrorCode == 0 {
		version = kafkaVersionGuess(av)
	}
	return kafkaStatusFrom(len(mresp.Brokers), mresp.ControllerID, mresp.ClusterID, version, topics, names), nil
}

// kafkaVersionGuess names the broker's release from its ApiVersions (franz-go's table), "" unknown.
func kafkaVersionGuess(av *kmsg.ApiVersionsResponse) string {
	g := kversion.FromApiVersionsResponse(av).VersionGuess()
	if strings.HasPrefix(g, "unknown") || strings.HasPrefix(g, "not even") {
		return ""
	}
	return strings.TrimPrefix(strings.TrimPrefix(g, "at least "), "v")
}

// kafkaStatusFrom builds the status: brokers, controller, topics and partitions, the end offsets of
// the topics read (names); its findings are the Checks'. Pure, for tests.
func kafkaStatusFrom(brokers int, controller int32, clusterID *string, version string, topics map[string]*kafkaTopicInfo, names []string) *monitors.Status {
	st := &monitors.Status{Flavor: "kafka", Version: version, Role: monitors.RoleStandalone, Values: map[string]string{}, Counters: map[string]int64{}, Observed: topics}
	put := func(k, v string) {
		if v != "" {
			st.Values[k] = v
		}
	}
	put("version", version)
	put("flavor", st.Flavor)
	if clusterID != nil {
		put("cluster_id", *clusterID)
	}
	put("brokers", strconv.Itoa(brokers))
	put("controller", strconv.Itoa(int(controller)))
	if brokers > 1 {
		st.Role = monitors.RolePrimary
	}
	var user, partitions int
	var ends int64
	for _, ti := range topics {
		if ti.internal {
			continue
		}
		user++
		partitions += ti.partitions
	}
	offline, under, _, _ := partitionsAtRisk(topics)
	for _, n := range names {
		ti := topics[n]
		ends += ti.endOffsets
		put("topic_"+n+"_partitions", strconv.Itoa(ti.partitions))
		put("topic_"+n+"_end_offset", strconv.FormatInt(ti.endOffsets, 10))
	}
	put("topics", strconv.Itoa(user))
	put("partitions", strconv.Itoa(partitions))
	put("offline_partitions", strconv.Itoa(offline))
	put("under_replicated_partitions", strconv.Itoa(under))
	put("end_offsets", strconv.FormatInt(ends, 10))
	st.Counters["end_offsets"] = ends
	return st
}

// partitionsAtRisk: the partitions without a leader and under-replicated of the user topics, and
// their topics by name.
func partitionsAtRisk(topics map[string]*kafkaTopicInfo) (offline, under int, offlineTopics, underTopics []string) {
	for _, ti := range topics {
		if ti.internal {
			continue
		}
		offline += ti.offline
		under += ti.underReplicated
		if ti.offline > 0 {
			offlineTopics = append(offlineTopics, ti.name)
		}
		if ti.underReplicated > 0 {
			underTopics = append(underTopics, ti.name)
		}
	}
	sort.Strings(offlineTopics)
	sort.Strings(underTopics)
	return offline, under, offlineTopics, underTopics
}

// Checks: a partition without a leader (ERROR: its messages cannot be read or written), else an
// under-replicated one (WARN).
func (Monitor) Checks(st *monitors.Status, prev *monitors.Status) []monitors.Finding {
	topics, _ := st.Observed.(map[string]*kafkaTopicInfo)
	offline, under, offlineTopics, underTopics := partitionsAtRisk(topics)
	switch {
	case offline > 0:
		return []monitors.Finding{{Key: monitors.ErrHealth, Severity: "ERROR",
			Text: fmt.Sprintf("%d partition(s) without a leader (topics %s): their messages cannot be read or written", offline, strings.Join(monitors.FirstN(offlineTopics, 5), ", "))}}
	case under > 0:
		return []monitors.Finding{{Key: monitors.ErrHealth, Severity: "WARN",
			Text: fmt.Sprintf("%d partition(s) under-replicated (topics %s)", under, strings.Join(monitors.FirstN(underTopics, 5), ", "))}}
	}
	return nil
}
