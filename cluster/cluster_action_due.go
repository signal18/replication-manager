// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

// STAND-IN, to delete when the monitor subscription (cluster/monitor_subscription.go, branch
// refactor/monitor-subscription) lands: it defines the real MarkDue and member ids with these
// exact signatures. Whichever of the two branches lands second deletes this file.
//
// Until then MarkDue asks for nothing and answers false (not subscribed): the action workflow
// then waits on the member's state for its normal check interval, bounded as before.

// ServerMember is the subscription id of a server.
func ServerMember(s *ServerMonitor) string { return "server:" + s.URL }

// ProxyMember is the subscription id of a proxy.
func ProxyMember(p DatabaseProxy) string { return "proxy:" + p.GetName() }

// AppMember is the subscription id of an app.
func AppMember(a *App) string { return "app:" + a.Name }

// MarkDue asks the scheduler to check member at the next tick, once, whatever its interval.
func (cluster *Cluster) MarkDue(member string) bool { return false }
