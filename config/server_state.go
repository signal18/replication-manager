// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

// The states of a monitored database server and of a proxy, as the cluster sets them
// (cluster/srv.go reads its own names from here) and as the proxies of plugins/proxies compare
// them: one definition.
const (
	ConstStateFailed      string = "Failed"
	ConstStateMaster      string = "Master"
	ConstStateSlave       string = "Slave"
	ConstStateSlaveErr    string = "SlaveErr"
	ConstStateSlaveLate   string = "SlaveLate"
	ConstStateMaintenance string = "Maintenance"
	ConstStateUnconn      string = "StandAlone"
	ConstStateErrorAuth   string = "ErrorAuth"
	ConstStateSuspect     string = "Suspect"
	ConstStateRelay       string = "Relay"
	ConstStateRelayErr    string = "RelayErr"
	ConstStateRelayLate   string = "RelayLate"
	ConstStateWsrep       string = "Wsrep"
	ConstStateWsrepDonor  string = "WsrepDonor"
	ConstStateWsrepLate   string = "WsrepUnsync"
)
