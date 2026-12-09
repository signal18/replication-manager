// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// This file contains replication control functions for GTID and slave/master management.
// It provides utilities for managing replication channels, GTID positions, slave operations,
// and master/slave topology configuration for MySQL, MariaDB, and Percona Server.

package dbhelper

import (
	"database/sql"
	"errors"
	"fmt"
	"hash/crc64"
	"log"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/version"
)

// mysqlNamesChannel is whether a MySQL/Percona replication statement or function of ONE link
// must name its channel. A named channel always does. The default channel ("") does from 5.7.6,
// where channels exist: its name is the empty string, and a statement without FOR CHANNEL acts
// on EVERY channel (STOP, START, RESET) or is refused when the server has several (CHANGE
// REPLICATION SOURCE, SOURCE_POS_WAIT). Before 5.7.6 the server has one link only: no clause.
// MariaDB and PostgreSQL have no FOR CHANNEL: false.
func mysqlNamesChannel(Channel string, myver *version.Version) bool {
	return myver.IsMySQLOrPercona() && (Channel != "" || myver.GreaterEqual("5.7.6"))
}

// mysqlChannelClause is the FOR CHANNEL clause that confines a MySQL/Percona statement to one
// link, the default one ("") included: the clause then carries the empty channel name. The
// statements that must act on every channel (allChannelsStopStatement,
// allChannelsResetStatement) are the only ones without it.
func mysqlChannelClause(Channel string, myver *version.Version) string {
	if !mysqlNamesChannel(Channel, myver) {
		return ""
	}
	return " FOR CHANNEL '" + Channel + "'"
}

func ChangeReplicationPassword(db *sqlx.DB, opt ChangeMasterOpt, myver *version.Version) (string, error) {
	_, err := StopSlave(db, opt.Channel, myver)
	if err != nil {
		return "Stop slave error", err
	}
	masterOrSource := "MASTER"
	if myver.IsMySQLOrPercona() && ((myver.Major >= 8 && myver.Minor > 0) || (myver.Major >= 8 && myver.Minor == 0 && myver.Release >= 23)) {
		masterOrSource = "SOURCE"
	}
	cm := ""
	if myver.IsMariaDB() && opt.Channel != "" {
		cm += "CHANGE " + masterOrSource + " '" + opt.Channel + "' TO "
	} else {
		cm += "CHANGE  " + masterOrSource + " TO "
	}
	if myver.IsMySQLOrPercona() && ((myver.Major >= 8 && myver.Minor > 0) || (myver.Major >= 8 && myver.Minor == 0 && myver.Release >= 23)) {
		cm = "CHANGE REPLICATION SOURCE TO "
	}

	if opt.Mode == "GROUP_REPL" {
		cm += masterOrSource + "_user='" + opt.User + "', " + masterOrSource + "_password='" + opt.Password + "'"
	} else {
		cm += " " + masterOrSource + "_user='" + opt.User + "', " + masterOrSource + "_password='" + opt.Password + "'"
	}

	if myver.IsMySQLOrPercona() && opt.Channel != "" {
		cm += " FOR CHANNEL '" + opt.Channel + "'"
	}
	_, err = db.Exec(cm)
	cm = strings.Replace(cm, opt.Password, "XXX", -1)
	if err != nil {
		return cm, fmt.Errorf("Change "+masterOrSource+" statement %s failed, reason: %s", cm, err)
	}
	_, err = StartSlave(db, opt.Channel, myver)
	if err != nil {
		return "Start slave error", err
	}
	return cm, nil
}

func ChangeMaster(db *sqlx.DB, opt ChangeMasterOpt, myver *version.Version) (string, error) {
	//CREATE PUBLICATION alltables FOR ALL TABLES;
	/*
		Group replication we will check opt.Mode=GROUP_REPL
		The master_host is not used
		mysql> CHANGE MASTER TO MASTER_USER='rpl_user', MASTER_PASSWORD='password' \\
				      FOR CHANNEL 'group_replication_recovery';

		Or from MySQL 8.0.23:
		mysql> CHANGE REPLICATION SOURCE TO SOURCE_USER='rpl_user', SOURCE_PASSWORD='password' \\
				      FOR CHANNEL 'group_replication_recovery';
	*/
	masterOrSource := "MASTER"
	if myver.IsMySQLOrPercona() && ((myver.Major >= 8 && myver.Minor > 0) || (myver.Major >= 8 && myver.Minor == 0 && myver.Release >= 23)) {
		masterOrSource = "SOURCE"
	}
	cm := ""
	if myver.IsPostgreSQL() {
		if opt.Channel == "" {
			opt.Channel = "alltables"
		}
		cm += "CREATE SUBSCRIPTION " + opt.Channel + " CONNECTION 'dbname=" + opt.PostgressDB + " host=" + misc.Unbracket(opt.Host) + " user=" + opt.User + " port=" + opt.Port + " password=" + opt.Password + " ' PUBLICATION  " + opt.Channel + " WITH (enabled=false, copy_data=false, create_slot=true)"
		if opt.PostgresExistingSlot {
			// the slot created on the publisher with the snapshot the data was dumped at:
			// streaming resumes exactly where the dump stopped
			cm = strings.TrimSuffix(cm, "create_slot=true)") + "create_slot=false, slot_name='" + strings.ReplaceAll(opt.Channel, "'", "''") + "')"
		}
	} else {
		if myver.IsMariaDB() && opt.Channel != "" {
			cm += "CHANGE " + masterOrSource + " '" + opt.Channel + "' TO "
		} else {
			cm += "CHANGE  " + masterOrSource + " TO "
		}
		if myver.IsMySQLOrPercona() && ((myver.Major >= 8 && myver.Minor > 0) || (myver.Major >= 8 && myver.Minor == 0 && myver.Release >= 23)) {
			cm = "CHANGE REPLICATION SOURCE TO "
		}

		if opt.Mode == "GROUP_REPL" {
			cm += masterOrSource + "_user='" + opt.User + "', " + masterOrSource + "_password='" + opt.Password + "'"
		} else {
			cm += " " + masterOrSource + "_host='" + misc.Unbracket(opt.Host) + "', " + masterOrSource + "_port=" + opt.Port + ", " + masterOrSource + "_user='" + opt.User + "', " + masterOrSource + "_password='" + opt.Password + "', " + masterOrSource + "_connect_retry=" + opt.Retry + ", " + masterOrSource + "_heartbeat_period=" + opt.Heartbeat
		}
		if opt.IsDelayed {
			cm += " ," + masterOrSource + "_delay=" + opt.Delay
		}
		if myver.IsMariaDB() {
			if opt.DoDomainIds != "" {
				cm += " ,DO_DOMAIN_IDS=" + opt.DoDomainIds
			}
			if opt.IgnoreDomainIds != "" {
				cm += " ,IGNORE_DOMAIN_IDS=" + opt.IgnoreDomainIds
			}
			if opt.IgnoreServerIds != "" {
				cm += " ,IGNORE_SERVER_IDS=" + opt.IgnoreServerIds
			}
		}
		switch opt.Mode {
		case "SLAVE_POS":
			cm += ", " + masterOrSource + "_USE_GTID=SLAVE_POS"
		case "CURRENT_POS":
			if myver.Greater("10.10.0") && myver.IsMariaDB() {
				cm += ", " + masterOrSource + "_USE_GTID=SLAVE_POS, MASTER_DEMOTE_TO_SLAVE=1"
			} else {
				cm += ", " + masterOrSource + "_USE_GTID=CURRENT_POS"
			}
		case "MXS":
			cm += ", " + masterOrSource + "_log_file='" + opt.Logfile + "', " + masterOrSource + "_log_pos=" + opt.Logpos
		case "POSITIONAL":
			cm += ", " + masterOrSource + "_log_file='" + opt.Logfile + "', " + masterOrSource + "_log_pos=" + opt.Logpos
			if myver.IsMariaDB() {
				cm += ", " + masterOrSource + "_USE_GTID=NO"
			} else if myver.IsMySQLOrPercona() && myver.GreaterEqual("5.6") {
				// a channel left on auto-position refuses a file/position (error 1776)
				cm += ", " + masterOrSource + "_AUTO_POSITION=0"
			}
		case "MASTER_AUTO_POSITION":
			cm += ", " + masterOrSource + "_AUTO_POSITION=1"
		}
		if opt.SSL {
			cm += ", " + masterOrSource + "_SSL=1"
		} else if opt.SSLOff {
			cm += ", " + masterOrSource + "_SSL=0"
		}
		// CHANGE MASTER keeps every parameter it does not name: the CA is named when it
		// signed the primary's certificate, emptied when the primary runs an
		// auto-generated one, else left as configured (#1933).
		if opt.SSLCa != "" {
			cm += ", " + masterOrSource + "_SSL_CA=" + QuoteMySQLString(opt.SSLCa)
		} else if opt.SSLCaClear {
			cm += ", " + masterOrSource + "_SSL_CA=''"
		}

		// MySQL 8's replication user is caching_sha2_password: without TLS it needs the
		// source's RSA public key, else every connection fails with error 2061 (#2218).
		// The group replication recovery channel has its own
		// group_replication_recovery_get_public_key.
		if myver.IsMySQLOrPercona() && myver.GreaterEqual("8.0") && opt.Mode != "GROUP_REPL" && !opt.SSL {
			cm += ", GET_" + masterOrSource + "_PUBLIC_KEY=1"
		}
		// Retry count supported from MariaDB 12 and MySQL 8.4, never on the group
		// replication recovery channel: MySQL 8.4 refuses the whole statement there (Error
		// 3139), which left the group without recovery credentials (#2164)
		if (myver.IsMariaDBGreater12() || myver.IsMySQLOrPerconaGreater84()) && opt.Mode != "GROUP_REPL" {
			if opt.RetryCount != "" {
				cm += ", " + masterOrSource + "_RETRY_COUNT=" + opt.RetryCount
			}
		}
		// opt.Channel is the channel of the statement, "" the default one: named as any other
		cm += mysqlChannelClause(opt.Channel, myver)
	}
	var err error
	if myver.IsPostgreSQL() {
		// a subscriber keeps a read-only default: the monitor's session is switched
		err = PostgresExecReadWrite(db, cm)
		if err == nil {
			// the apply worker runs as the owner: the role exempt from the read-only default
			var logs string
			if logs, err = PostgresOwnSubscription(db, opt.Channel); err != nil {
				cm += "; " + logs
			}
		}
	} else {
		_, err = db.Exec(cm)
	}
	cm = strings.Replace(cm, opt.Password, "XXX", -1)
	if err != nil {
		return cm, fmt.Errorf("Change "+masterOrSource+" statement %s failed, reason: %w", cm, err)
	}
	return cm, nil
}

// hostAccountMatch reports whether a mysql.user account host pattern matches
// a connecting client identified by hostname and/or IP, following MariaDB/MySQL
// account host syntax: literal hostname/IP, the "%" wildcard, SQL LIKE-style
// wildcards ('%' and '_', escapable with '\'), and IPv4 "network/netmask"
// notation. MariaDB/MySQL only support netmasks for IPv4 addresses.
func hostAccountMatch(accountHost, clientHost, clientIP string) bool {
	if accountHost == "" {
		return false
	}
	if accountHost == "%" {
		return true
	}
	if (clientHost != "" && strings.EqualFold(accountHost, clientHost)) ||
		(clientIP != "" && strings.EqualFold(accountHost, clientIP)) {
		return true
	}
	if strings.Contains(accountHost, "/") {
		return hostMatchesNetmask(accountHost, clientIP)
	}
	// Route through the LIKE-pattern matcher whenever the pattern contains a
	// wildcard OR a backslash: a pattern that only contains escaped
	// characters (e.g. "db1\_host") has no unescaped wildcard per
	// firstWildcardIndex, but still needs sqlLikeToRegexp to unescape it
	// before comparing -- the raw string still has the backslash in it, so
	// the exact-match check above never fires for it.
	if strings.ContainsAny(accountHost, "%_\\") {
		return hostMatchesWildcard(accountHost, clientHost) || hostMatchesWildcard(accountHost, clientIP)
	}
	return false
}

// hostMatchesNetmask evaluates MariaDB/MySQL IPv4 "network/netmask" account
// host notation (e.g. "10.0.0.0/255.0.0.0") against the connecting client IP.
func hostMatchesNetmask(accountHost, clientIP string) bool {
	if clientIP == "" {
		return false
	}
	parts := strings.SplitN(accountHost, "/", 2)
	if len(parts) != 2 {
		return false
	}
	network := parseIPv4(parts[0])
	mask := parseIPv4(parts[1])
	ip := parseIPv4(clientIP)
	if network == nil || mask == nil || ip == nil {
		return false
	}
	netmask := net.IPMask(mask)
	return ip.Mask(netmask).Equal(network.Mask(netmask))
}

// parseIPv4 parses s as an IPv4 address, returning nil if s is empty,
// malformed, or an IPv6 address.
func parseIPv4(s string) net.IP {
	ip := net.ParseIP(s)
	if ip == nil {
		return nil
	}
	return ip.To4()
}

// hostMatchesWildcard evaluates a mysql.user account host pattern containing
// SQL LIKE-style wildcards ('%' matches any sequence, '_' matches a single
// character, '\' escapes the following character) against a client hostname
// or IP.
func hostMatchesWildcard(pattern, value string) bool {
	if value == "" {
		return false
	}
	re, err := sqlLikeToRegexp(pattern)
	if err != nil {
		return false
	}
	return re.MatchString(value)
}

func sqlLikeToRegexp(pattern string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("(?i)^")
	runes := []rune(pattern)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch r {
		case '\\':
			if i+1 < len(runes) {
				i++
				b.WriteString(regexp.QuoteMeta(string(runes[i])))
			} else {
				b.WriteString(regexp.QuoteMeta(string(r)))
			}
		case '%':
			b.WriteString(".*")
		case '_':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

// firstWildcardIndex returns the byte index of the first unescaped SQL
// LIKE-style wildcard ('%' or '_') in pattern, or -1 if there is none.
// A backslash escapes the character that follows it.
func firstWildcardIndex(pattern string) int {
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '\\':
			i++
		case '%', '_':
			return i
		}
	}
	return -1
}

// hostAccountSpecificity ranks a mysql.user account host pattern by how
// specific it is, so that when several account rows match a connecting
// client, GetPrivileges can pick the single most specific one -- mirroring
// how MariaDB/MySQL resolve which account row applies to a connection --
// instead of taking the union (MAX) of privileges across every matching row.
// Higher return values are more specific; "%" is the least specific (0).
func hostAccountSpecificity(accountHost string) int {
	const (
		tierWildcard = 1 << 20
		tierNetmask  = 2 << 20
		tierExact    = 3 << 20
	)
	if accountHost == "%" {
		return 0
	}
	if strings.Contains(accountHost, "/") {
		score := tierNetmask
		parts := strings.SplitN(accountHost, "/", 2)
		if len(parts) == 2 {
			if mask := parseIPv4(parts[1]); mask != nil {
				// Size() returns (0, 0) for a non-contiguous mask (e.g. a
				// hypothetical 255.0.255.0), which silently ranks it as the
				// least specific netmask (same as /0). MySQL/MariaDB netmask
				// accounts are effectively always contiguous CIDR-style
				// masks in practice, so this is left unhandled.
				ones, _ := net.IPMask(mask).Size()
				score += ones
			}
		}
		return score
	}
	if idx := firstWildcardIndex(accountHost); idx >= 0 {
		return tierWildcard + idx
	}
	return tierExact
}

func GetPrivileges(db *sqlx.DB, user string, host string, ip string, myver *version.Version) (Privileges, string, error) {
	priv := Privileges{}
	if ip == "" {
		return priv, "", errors.New("Error getting privileges for non-existent IP address")
	}

	if myver.IsPostgreSQL() {
		// MapperFunc controls how StructScan maps column names to struct
		// fields; only the StructScan call below needs it.
		db.MapperFunc(strings.Title)
		stmt := `SELECT 'Y' as "Select_priv" ,'Y'  as "Process_priv",  CASE WHEN u.usesuper THEN 'Y' ELSE 'N' END  as "Super_priv",  CASE WHEN  u.userepl THEN 'Y' ELSE 'N' END as "Repl_slave_priv", CASE WHEN  u.userepl THEN 'Y' ELSE 'N' END as "Repl_client_priv" ,CASE WHEN u.usesuper THEN 'Y' ELSE 'N' END as "Reload_priv" FROM pg_catalog.pg_user u WHERE u.usename = $1`
		row := db.QueryRowx(stmt, user)
		err := row.StructScan(&priv)
		if err != nil && strings.Contains(err.Error(), "unsupported Scan") {
			return priv, stmt, errors.New("No replication user defined. Please check the replication user is created with the required privileges")
		}
		return priv, stmt, err
	}

	// Fetch every account row for this user and pick the single row that
	// MariaDB/MySQL would select for this client, rather than approximating
	// it with a host IN(...) list and unioning privileges across matches.
	// ORDER BY makes row order (and thus tie-breaking between equally
	// specific matches) deterministic across calls.
	stmt := "SELECT Host, Select_priv, Process_priv, Super_priv, Repl_slave_priv, Repl_client_priv, Reload_priv FROM mysql.user WHERE user = ? ORDER BY Host"
	rows, err := db.Query(stmt, user)
	if err != nil {
		return priv, stmt, err
	}
	defer rows.Close()

	found := false
	bestScore := 0
	for rows.Next() {
		var acctHost string
		var p Privileges
		if err := rows.Scan(&acctHost, &p.Select_priv, &p.Process_priv, &p.Super_priv, &p.Repl_slave_priv, &p.Repl_client_priv, &p.Reload_priv); err != nil {
			return priv, stmt, err
		}
		if !hostAccountMatch(acctHost, host, ip) {
			continue
		}
		if score := hostAccountSpecificity(acctHost); !found || score > bestScore {
			found = true
			bestScore = score
			priv = p
		}
	}
	if err := rows.Err(); err != nil {
		return priv, stmt, err
	}
	if !found {
		// No account row matches this client: report "N" for every privilege
		// (not an error) so callers evaluating individual priv.*_priv fields,
		// e.g. cluster.CheckPrivileges, keep raising their usual per-privilege
		// alerts instead of a generic connection/query error.
		priv = Privileges{
			Select_priv:      "N",
			Process_priv:     "N",
			Super_priv:       "N",
			Repl_slave_priv:  "N",
			Repl_client_priv: "N",
			Reload_priv:      "N",
		}
	}
	return priv, stmt, nil
}

func CheckReplicationAccount(db *sqlx.DB, pass string, user string, host string, ip string, myver *version.Version) (bool, string, error) {

	stmt := ""
	if myver.IsPostgreSQL() {
		stmt = "SELECT passwd  AS pass ,passwd AS upass  FROM pg_catalog.pg_user u WHERE usename = ?"
		rows, err := db.Query(stmt, user)
		if err != nil {
			return false, stmt, err
		}
		for rows.Next() {
			var pass, upass string
			err = rows.Scan(&pass, &upass)
			if err != nil {
				return false, stmt, err
			}
			if pass != upass {
				return false, stmt, nil
			}
		}
	} else {
		db.MapperFunc(strings.Title)

		splitip := strings.Split(ip, ".")

		iprange1 := splitip[0] + ".%.%.%"
		iprange2 := splitip[0] + "." + splitip[1] + ".%.%"
		iprange3 := splitip[0] + "." + splitip[1] + "." + splitip[2] + ".%"

		stmt = "SELECT STRCMP(Password) AS pass, PASSWORD(?) AS upass FROM mysql.user WHERE user = ? AND host IN(?,?,?,?,?,?,?,?,?)"
		rows, err := db.Query(stmt, pass, user, host, ip, "%", ip+"/255.0.0.0", ip+"/255.255.0.0", ip+"/255.255.255.0", iprange1, iprange2, iprange3)
		if err != nil {
			return false, stmt, err
		}
		for rows.Next() {
			var pass, upass string
			err = rows.Scan(&pass, &upass)
			if err != nil {
				return false, stmt, err
			}
			if pass != upass {
				return false, stmt, nil
			}
		}
	}
	return true, stmt, nil
}

// getSlaveStatusRaw reads the status of ONE channel. MySQL/Percona (5.7.6+) name it, the default
// one ("") included (SHOW REPLICA STATUS with the FOR CHANNEL clause): the statement without it
// lists every channel and its first row, whichever channel that is, is not the channel asked
// for. A channel the server does not have is an error (a named one, 3074) or no row
// (sql.ErrNoRows, the default one), never another channel's row.
func getSlaveStatusRaw(db *sqlx.DB, Channel string, myver *version.Version) (SlaveStatus, string, error) {
	db.MapperFunc(strings.Title)
	var err error
	udb := db.Unsafe()
	ss := SlaveStatus{}
	rs := ReplicaStatus{}
	query := ""
	if mysqlNamesChannel(Channel, myver) {
		// Validate channel name before using in SHOW commands (cannot be parameterized)
		if err := ValidateChannel(Channel); err != nil {
			return ss, query, fmt.Errorf("invalid channel name: %w", err)
		}
		query = "SHOW SLAVE STATUS"
		if myver.IsMySQLOrPerconaGreater84() {
			query = "SHOW REPLICA STATUS"
		}
		query += mysqlChannelClause(Channel, myver)
		if myver.IsMySQLOrPerconaGreater84() {
			err = udb.Get(&rs, query)
		} else {
			err = udb.Get(&ss, query)
		}
	} else if Channel == "" {
		// MariaDB and PostgreSQL (MySQL before 5.7.6 has the one link only)
		query = "SHOW SLAVE STATUS"
		if myver.IsPostgreSQL() {
			/*		query = `select
						received_lsn ,subname "Connection_name",
						pg_walfile_name(received_lsn) as "Master_Log_File",
						(SELECT file_offset  FROM pg_walfile_name_offset(received_lsn)) as "Master_Log_Pos" ,
						CASE WHEN latest_end_lsn = received_lsn   THEN 0 ELSE EXTRACT(EPOCH FROM latest_end_time -last_msg_send_time) END AS "Seconds_Behind_Master"
					from pg_catalog.pg_stat_subscription`
			*/
			query = `SELECT
								ss.subname as "Connection_name",
								ltrim((regexp_split_to_array(s.subconninfo, '\s+'))[2],'host=') as "Master_Host",
								ltrim((regexp_split_to_array(s.subconninfo, '\s+'))[4],'port=') as "Master_Port",
								ltrim((regexp_split_to_array(s.subconninfo, '\s+'))[3],'user=') as "Master_User",
								'master.' || pg_walfile_name(ss.received_lsn) as "Master_Log_File",
								(SELECT file_offset  FROM pg_walfile_name_offset(ss.received_lsn)) as "Read_Master_Log_Pos" ,
								'master.' || pg_walfile_name(ss.latest_end_lsn) as "Relay_Master_Log_File",
								CASE WHEN s.subenabled THEN 'Yes' ELSE 'No' END as "Slave_IO_Running"  ,
								CASE WHEN s.subenabled THEN 'Yes' ELSE 'No' END as "Slave_SQL_Running",
									(SELECT file_offset  FROM pg_walfile_name_offset(ss.latest_end_lsn)) as "Exec_Master_Log_Pos",
								CASE WHEN latest_end_lsn = received_lsn  THEN 0 ELSE EXTRACT(EPOCH FROM latest_end_time -last_msg_send_time) END AS "Seconds_Behind_Master",
								'' as  "Last_IO_Errno",
								'' as "Last_SQL_Errno",
								'' as "Last_SQL_Error" ,
								0 "Master_Server_Id",
								'Slave_Pos' as  "Using_Gtid" ,
								'0-0-' || ('x'|| replace(text(ss.received_lsn), '/' ,''))::bit(64)::bigint  as  "Gtid_IO_Pos" ,
								'0-0-' || ('x'|| replace(text(ss.latest_end_lsn), '/' ,''))::bit(64)::bigint as "Gtid_Slave_Pos" ,
								1 as "Slave_heartbeat_period" ,
								'' as "Slave_SQL_Running_State",
								ros.external_id
							FROM pg_replication_origin_status ros
								LEFT JOIN (
									pg_catalog.pg_stat_subscription ss
										INNER JOIN  pg_catalog.pg_subscription s
										ON ss.subname =s.subname
								) ON ros.external_id='pg_' || ss.subid::text ,
								(SELECT count(*) as nbrep FROM pg_stat_subscription) AS sqt `
			if postgresInRecovery(db) {
				// a physical standby: WAL receiver, not subscriptions
				query = postgresStandbyStatusQuery
			}
		}

		err = udb.Get(&ss, query)

	} else {
		// Validate channel name before using in SHOW commands (cannot be parameterized)
		if err := ValidateChannel(Channel); err != nil {
			return ss, query, fmt.Errorf("invalid channel name: %w", err)
		}

		if myver.IsMariaDB() {
			query = "SHOW SLAVE '" + EscapeSingleQuotes(Channel) + "' STATUS"
			err = udb.Get(&ss, query)
		}
	}

	if myver.IsMySQLOrPerconaGreater84() {
		ss.ImportFromReplicaStatus(&rs)
	}
	//
	if ss.ChannelName.Valid {
		if ss.ChannelName.String != "" {
			ss.ConnectionName.String = ss.ChannelName.String
			ss.ConnectionName.Valid = true
		}
	}

	return ss, query, err
}

func getChannelSlaveStatusRaw(db *sqlx.DB, myver *version.Version) ([]SlaveStatus, string, error) {
	var err error
	db.MapperFunc(strings.Title)
	udb := db.Unsafe()
	rs := []ReplicaStatus{}
	ss := []SlaveStatus{}
	uniss := []SlaveStatus{}
	query := "SHOW SLAVE STATUS"
	if myver.IsMySQLOrPerconaGreater84() {
		query = "SHOW REPLICA STATUS"
		err = udb.Select(&rs, query)
		if err == nil {
			for _, r := range rs {
				s := SlaveStatus{}
				s.ImportFromReplicaStatus(&r)
				uniss = append(uniss, s)
			}
		}
	} else {
		err = udb.Select(&ss, query)
		// Unified MariaDB MySQL ConnectionName and ChannelName
		if err == nil {
			for _, s := range ss {
				if s.ChannelName.Valid {
					if s.ChannelName.String != "" {
						s.ConnectionName.String = s.ChannelName.String
						s.ConnectionName.Valid = true
					}
				}
				uniss = append(uniss, s)
			}
		}
	}

	return uniss, query, err
}

func GetPGSlaveStatus(db *sqlx.DB, myver *version.Version) ([]SlaveStatus, error) {
	db.MapperFunc(strings.Title)
	udb := db.Unsafe()
	ss := []SlaveStatus{}
	query := `SELECT usename, application_name,
			COALESCE(client_hostname::text, client_addr::text, ''),
			COALESCE(EXTRACT(EPOCH FROM backend_start)::bigint, 0),
			backend_xmin, COALESCE(state, ''),
			COALESCE(sent_lsn::text, ''),
			COALESCE(write_lsn::text, ''),
			COALESCE(flush_lsn::text, ''),
			COALESCE(replay_lsn::text, ''),
			COALESCE(EXTRACT(EPOCH FROM write_lag)::bigint, 0),
			COALESCE(EXTRACT(EPOCH FROM flush_lag)::bigint, 0),
			COALESCE(EXTRACT(EPOCH FROM replay_lag)::bigint, 0),
			COALESCE(sync_priority, -1),
			COALESCE(sync_state, ''),
			pid
		  FROM pg_stat_replication
		  ORDER BY pid ASC`

	err := udb.Select(&ss, query)

	return ss, err
}

func GetMSlaveStatus(db *sqlx.DB, conn string, myver *version.Version) (SlaveStatus, string, error) {

	s := SlaveStatus{}
	ss := []SlaveStatus{}
	var err error
	logs := ""

	if myver.IsMariaDB() || myver.IsPostgreSQL() {
		ss, logs, err = GetAllSlavesStatus(db, myver)
	} else {
		var s SlaveStatus
		s, logs, err = GetSlaveStatus(db, conn, myver)
		ss = append(ss, s)
	}

	for _, s := range ss {
		if s.ConnectionName.String == conn {
			return s, logs, err
		}
	}
	return s, logs, err
}

func getAllSlavesStatusRaw(db *sqlx.DB, myver *version.Version) ([]SlaveStatus, string, error) {
	db.MapperFunc(strings.Title)
	udb := db.Unsafe()
	ss := []SlaveStatus{}
	var err error
	/*





		   type SlaveStatus struct {
		   	ConnectionName       sql.NullString `db:"Connection_name" json:"connectionName"`
		   	MasterHost           sql.NullString `db:"Master_Host" json:"masterHost"`
		   	MasterUser           sql.NullString `db:"Master_User" json:"masterUser"`
		   	MasterPort           sql.NullString `db:"Master_Port" json:"masterPort"`
		   	MasterLogFile        sql.NullString `db:"Master_Log_File" json:"masterLogFile"`
		   	ReadMasterLogPos     sql.NullString `db:"Read_Master_Log_Pos" json:"readMasterLogPos"`
		   	RelayMasterLogFile   sql.NullString `db:"Relay_Master_Log_File" json:"relayMasterLogFile"`
		   	SlaveIORunning       sql.NullString `db:"Slave_IO_Running" json:"slaveIoRunning"`
		   	SlaveSQLRunning      sql.NullString `db:"Slave_SQL_Running" json:"slaveSqlRunning"`
		   	ExecMasterLogPos     sql.NullString `db:"Exec_Master_Log_Pos" json:"execMasterLogPos"`
		   	SecondsBehindMaster  sql.NullInt64  `db:"Seconds_Behind_Master" json:"secondsBehindMaster"`
		   	LastIOErrno          sql.NullString `db:"Last_IO_Errno" json:"lastIoErrno"`
		   	LastIOError          sql.NullString `db:"Last_IO_Error" json:"lastIoError"`
		   	LastSQLErrno         sql.NullString `db:"Last_SQL_Errno" json:"lastSqlErrno"`
		   	LastSQLError         sql.NullString `db:"Last_SQL_Error" json:"lastSqlError"`
		   	MasterServerID       uint           `db:"Master_Server_Id" json:"masterServerId"`
		   	UsingGtid            sql.NullString `db:"Using_Gtid" json:"usingGtid"`
		   	GtidIOPos            sql.NullString `db:"Gtid_IO_Pos" json:"gtidIoPos"`
		   	GtidSlavePos         sql.NullString `db:"Gtid_Slave_Pos" json:"gtidSlavePos"`
		   	SlaveHeartbeatPeriod float64        `db:"Slave_heartbeat_period" json:"slaveHeartbeatPeriod"`
		   	ExecutedGtidSet      sql.NullString `db:"Executed_Gtid_Set" json:"executedGtidSet"`
		   	RetrievedGtidSet     sql.NullString `db:"Retrieved_Gtid_Set" json:"retrievedGtidSet"`
		   	SlaveSQLRunningState sql.NullString `db:"Slave_SQL_Running_State" json:"slaveSQLRunningState"`

				select * from pg_replication_origin_status

		   }
	*/

	query := "SHOW ALL SLAVES STATUS"
	//		CASE WHEN sqt.nbrep=1 THEN	 ss.subname ELSE '' END as "Connection_name",
	if myver.IsPostgreSQL() {
		query = `SELECT
								ss.subname as "Connection_name",
								ltrim((regexp_split_to_array(s.subconninfo, '\s+'))[2],'host=') as "Master_Host",
								ltrim((regexp_split_to_array(s.subconninfo, '\s+'))[4],'port=') as "Master_Port",
								ltrim((regexp_split_to_array(s.subconninfo, '\s+'))[3],'user=') as "Master_User",
								'master.' || pg_walfile_name(ss.received_lsn) as "Master_Log_File",
								(SELECT file_offset  FROM pg_walfile_name_offset(ss.received_lsn)) as "Read_Master_Log_Pos" ,
								'master.' || pg_walfile_name(ss.latest_end_lsn) as "Relay_Master_Log_File",
								CASE WHEN s.subenabled THEN 'Yes' ELSE 'No' END as "Slave_IO_Running"  ,
								CASE WHEN s.subenabled THEN 'Yes' ELSE 'No' END as "Slave_SQL_Running",
									(SELECT file_offset  FROM pg_walfile_name_offset(ss.latest_end_lsn)) as "Exec_Master_Log_Pos",
								CASE WHEN latest_end_lsn = received_lsn  THEN 0 ELSE EXTRACT(EPOCH FROM latest_end_time -last_msg_send_time) END AS "Seconds_Behind_Master",
								'' as  "Last_IO_Errno",
							  '' as "Last_SQL_Errno",
								'' as "Last_SQL_Error" ,
								0 "Master_Server_Id",
							  'Slave_Pos' as  "Using_Gtid" ,
								'0-0-' || ('x'|| replace(text(ss.received_lsn), '/' ,''))::bit(64)::bigint  as  "Gtid_IO_Pos" ,
								'0-0-' || ('x'|| replace(text(ss.latest_end_lsn), '/' ,''))::bit(64)::bigint as "Gtid_Slave_Pos" ,
								1 as "Slave_heartbeat_period" ,
								'' as "Slave_SQL_Running_State",
								ros.external_id
							FROM pg_replication_origin_status ros
							  LEFT JOIN (
									pg_catalog.pg_stat_subscription ss
								  	INNER JOIN  pg_catalog.pg_subscription s
									  ON ss.subname =s.subname
								) ON ros.external_id='pg_' || ss.subid::text ,
							  (SELECT count(*) as nbrep FROM pg_stat_subscription) AS sqt `
		if postgresInRecovery(db) {
			// a physical standby: WAL receiver, not subscriptions
			query = postgresStandbyStatusQuery
		}
	}
	err = udb.Select(&ss, query)
	return ss, query, err
}

func SetMultiSourceRepl(db *sqlx.DB, master_host string, master_port string, master_user string, master_password string, master_filter string) (string, error) {
	crcTable := crc64.MakeTable(crc64.ECMA) // http://golang.org/pkg/hash/crc64/#pkg-constants
	checksum64 := fmt.Sprintf("%d", crc64.Checksum([]byte(master_host+":"+master_port), crcTable))

	stmt := "CHANGE MASTER 'mrm_" + checksum64 + "' TO master_host='" + misc.Unbracket(master_host) + "', master_port=" + master_port + ", master_user='" + master_user + "', master_password='" + master_password + "' , master_use_gtid=slave_pos"
	logs := stmt
	_, err := db.Exec(stmt)
	if err != nil {
		return logs, err
	}
	if master_filter != "" {

		stmt = "SET GLOBAL mrm_" + checksum64 + ".replicate_do_table='" + master_filter + "'"
		logs += "\n" + stmt
		_, err = db.Exec(stmt)
		if err != nil {
			return logs, err
		}
	}
	stmt = "START SLAVE 'mrm_" + checksum64 + "'"
	logs += "\n" + stmt
	_, err = db.Exec(stmt)
	if err != nil {
		return logs, err
	}

	return logs, err
}

func InstallSemiSync(db *sqlx.DB, myver *version.Version) (string, error) {
	logs := ""
	var err error
	// MariaDB 10.3.3+ has semi-sync built into the server: INSTALL PLUGIN fails there and
	// the enable statements were never reached (the enforcement logged "Enforce semisync"
	// every tick and nothing changed, mahebourg 2026-10-06)
	if !(myver.IsMariaDB() && myver.GreaterEqual("10.3")) {
		stmt := "INSTALL PLUGIN rpl_semi_sync_slave SONAME 'semisync_slave.so'"
		if myver.IsMySQLOrPercona() && ((myver.Major >= 8 && myver.Minor > 0) || (myver.Major >= 8 && myver.Minor == 0 && myver.Release >= 26)) {
			stmt = "INSTALL PLUGIN rpl_semi_sync_replica SONAME 'semisync_replica.so'"
		}
		logs = stmt
		_, err = db.Exec(stmt)
		if err != nil {
			return logs, err
		}
		stmt = "INSTALL PLUGIN rpl_semi_sync_master SONAME 'semisync_master.so'"
		if myver.IsMySQLOrPercona() && ((myver.Major >= 8 && myver.Minor > 0) || (myver.Major >= 8 && myver.Minor == 0 && myver.Release >= 26)) {
			stmt = "INSTALL PLUGIN rpl_semi_sync_source SONAME 'semisync_source.so';"
		}
		logs += "\n" + stmt
		_, err = db.Exec(stmt)
		if err != nil {
			return logs, err
		}
	}
	stmt := "set global rpl_semi_sync_master_enabled='ON'"
	if myver.IsMySQLOrPercona() && ((myver.Major >= 8 && myver.Minor > 0) || (myver.Major >= 8 && myver.Minor == 0 && myver.Release >= 26)) {
		stmt = "SET GLOBAL rpl_semi_sync_source_enabled=ON"
	}
	logs += "\n" + stmt
	_, err = db.Exec(stmt)
	if err != nil {
		return logs, err
	}
	stmt = "set global rpl_semi_sync_slave_enabled='ON'"
	if myver.IsMySQLOrPercona() && ((myver.Major >= 8 && myver.Minor > 0) || (myver.Major >= 8 && myver.Minor == 0 && myver.Release >= 26)) {
		stmt = "SET GLOBAL rpl_semi_sync_replica_enabled=ON"
	}
	logs += "\n" + stmt
	_, err = db.Exec(stmt)
	if err != nil {
		return logs, err
	}
	return logs, nil
}

// ResetAllSlaves is the replication bootstrap's wipe: an explicit request for EVERY channel, not
// the reset of one link (ResetSlave). MariaDB: every connection of SHOW ALL SLAVES STATUS.
// MySQL/Percona: resetEveryChannel. Other engines: their default read.
func ResetAllSlaves(db *sqlx.DB, myver *version.Version) (string, error) {
	if myver.IsMySQLOrPercona() {
		return resetEveryChannel(db, myver)
	}

	ss := []SlaveStatus{}
	var err error
	logs := ""

	if myver.IsMariaDB() {
		ss, logs, err = GetAllSlavesStatus(db, myver)
	} else {
		var s SlaveStatus
		s, logs, err = GetSlaveStatus(db, "", myver)
		ss = append(ss, s)
	}
	if err != nil {
		return logs, err
	}

	for _, src := range ss {

		log, err := SetDefaultMasterConn(db, src.ConnectionName.String, myver)
		logs += "\n" + log
		if err != nil {
			return logs, err
		}

		log, err = ResetSlave(db, true, src.ConnectionName.String, myver)
		logs += "\n" + log
		if err != nil {
			return logs, err
		}
	}
	return logs, err
}

// resetEveryChannel is ResetAllSlaves on MySQL/Percona: STOP and RESET ALL without FOR CHANNEL,
// which act on EVERY channel the server has, whichever channel SHOW lists first or whether the
// default channel is among them. The SHOW only tells whether there is a channel to wipe: none is
// sql.ErrNoRows and no statement, as it always was.
func resetEveryChannel(db *sqlx.DB, myver *version.Version) (string, error) {
	channels, logs, err := GetChannelSlaveStatus(db, myver)
	if err != nil {
		return logs, err
	}
	if len(channels) == 0 {
		return logs, sql.ErrNoRows
	}
	stop := allChannelsStopStatement(myver)
	_, _ = db.Exec(stop) // a failed stop is not fatal to the wipe, as before
	logs += "\n" + stop
	reset := allChannelsResetStatement(myver)
	_, err = db.Exec(reset)
	logs += "\n" + reset
	return logs, err
}

// allChannelsStopStatement is STOP REPLICA with no FOR CHANNEL: on MySQL/Percona it stops EVERY
// channel. Only the explicit all-channel wipe (ResetAllSlaves) asks for it, a single link
// (StopSlave) names its channel, the default one ("") included.
func allChannelsStopStatement(myver *version.Version) string {
	if myver.IsMySQLOrPerconaGreater84() {
		return "STOP REPLICA"
	}
	return "STOP SLAVE"
}

// allChannelsResetStatement is RESET REPLICA ALL with no FOR CHANNEL: on MySQL/Percona it deletes
// EVERY channel (#2093). See allChannelsStopStatement.
func allChannelsResetStatement(myver *version.Version) string {
	if myver.IsMySQLOrPerconaGreater84() {
		return "RESET REPLICA ALL"
	}
	return "RESET SLAVE ALL"
}

func GetMasterStatus(db *sqlx.DB, myver *version.Version) (MasterStatus, string, error) {
	db.MapperFunc(strings.Title)
	ms := MasterStatus{}
	udb := db.Unsafe()
	query := "SHOW MASTER STATUS"
	if myver.IsPostgreSQL() {
		query = postgresMasterStatusQuery

	} else if myver.IsMySQLOrPerconaGreater84() {
		query = "SHOW BINARY LOG STATUS"
	}
	err := udb.Get(&ms, query)
	//Binlog can be off
	if err == sql.ErrNoRows {
		return ms, query, nil
	}
	return ms, query, err
}

func GetSlaveHosts(db *sqlx.DB, myver *version.Version) (map[string]interface{}, string, error) {
	query := "SHOW SLAVE HOSTS"
	if myver.IsMySQLOrPerconaGreater84() {
		query = "SHOW REPLICAS"
	}
	rows, err := db.Unsafe().Queryx(query)
	if err != nil {
		return nil, query, errors.New("Could not get slave hosts")
	}
	defer rows.Close()
	results := make(map[string]interface{})
	for rows.Next() {
		err = rows.MapScan(results)
		if err != nil {
			return nil, query, err
		}
	}
	return results, query, nil
}

func GetSlaveHostsArray(db *sqlx.DB, myver *version.Version) ([]SlaveHosts, string, error) {
	sh := []SlaveHosts{}
	query := "SHOW SLAVE HOSTS"
	if myver.IsMySQLOrPerconaGreater84() {
		query = "SHOW REPLICAS"
	}
	err := db.Unsafe().Select(&sh, query)
	if err != nil {
		return nil, query, errors.New("Could not get slave hosts array")
	}
	return sh, query, nil
}

func GetSlaveHostsDiscovery(db *sqlx.DB) ([]string, string, error) {
	slaveList := []string{}
	/* This method does not return the server ports, so we cannot rely on it for the time being. */
	query := "select host from information_schema.processlist where command ='binlog dump'"
	err := db.Select(&slaveList, query)
	if err != nil {
		return nil, query, errors.New("Could not get slave hosts from the processlist")
	}
	return slaveList, query, nil
}

func StopSlave(db *sqlx.DB, Channel string, myver *version.Version) (string, error) {
	cmd := ""
	if myver.IsPostgreSQL() {
		if Channel == "" {
			Channel = "alltables"
		}
		cmd += "ALTER SUBSCRIPTION " + Channel + " DISABLE"
	} else {
		if myver.IsMySQLOrPerconaGreater84() {
			cmd += "STOP REPLICA"
		} else {
			cmd += "STOP SLAVE"
		}
		if myver.IsMariaDB() && Channel != "" {
			cmd += " '" + Channel + "'"
		}
		// one link, the default channel ("") too: never STOP without a channel (every channel)
		cmd += mysqlChannelClause(Channel, myver)
	}
	if myver.IsPostgreSQL() {
		return cmd, PostgresExecReadWrite(db, cmd) // a subscriber keeps a read-only default
	}
	_, err := db.Exec(cmd)
	return cmd, err
}

func StopSlaveIOThread(db *sqlx.DB, Channel string, myver *version.Version) (string, error) {
	cmd := "STOP SLAVE IO_THREAD"
	if myver.IsMySQLOrPerconaGreater84() {
		cmd = "STOP REPLICA IO_THREAD"
	}

	if myver.IsMariaDB() && Channel != "" {
		cmd = "STOP SLAVE '" + Channel + "'  IO_THREAD"
	}
	cmd += mysqlChannelClause(Channel, myver)
	_, err := db.Exec(cmd)
	return cmd, err
}

func StopSlaveSQLThread(db *sqlx.DB, Channel string, myver *version.Version) (string, error) {
	cmd := "STOP SLAVE SQL_THREAD"
	if myver.IsMySQLOrPerconaGreater84() {
		cmd = "STOP REPLICA SQL_THREAD"
	}

	if myver.IsMariaDB() && Channel != "" {
		cmd = "STOP SLAVE '" + Channel + "' SQL_THREAD"
	}
	cmd += mysqlChannelClause(Channel, myver)
	_, err := db.Exec(cmd)
	return cmd, err
}

// ErrNoReplicationThread: the engine has no separate thread to start (PostgreSQL: a
// subscription or a WAL receiver is enabled or disabled whole, StartSlave and StopSlave).
var ErrNoReplicationThread = errors.New("no separate replication thread on this engine")

// startSlaveThreadStatement is START SLAVE <thread> of one channel ("" the default one):
// MariaDB names the connection before the thread, MySQL/Percona the channel after it, 8.4 says
// REPLICA. PostgreSQL has no such thread: ErrNoReplicationThread, no statement.
func startSlaveThreadStatement(thread string, Channel string, myver *version.Version) (string, error) {
	if myver.IsPostgreSQL() {
		return "", ErrNoReplicationThread
	}
	cmd := "START SLAVE " + thread
	if myver.IsMySQLOrPerconaGreater84() {
		cmd = "START REPLICA " + thread
	}
	if myver.IsMariaDB() && Channel != "" {
		cmd = "START SLAVE '" + Channel + "' " + thread
	}
	cmd += mysqlChannelClause(Channel, myver)
	return cmd, nil
}

// StartSlaveIOThread starts the IO thread of one channel (the copy of the source's events).
// PostgreSQL: ErrNoReplicationThread, no statement sent.
func StartSlaveIOThread(db *sqlx.DB, Channel string, myver *version.Version) (string, error) {
	cmd, err := startSlaveThreadStatement("IO_THREAD", Channel, myver)
	if err != nil {
		return cmd, err
	}
	_, err = db.Exec(cmd)
	return cmd, err
}

// StartSlaveSQLThread starts the SQL thread of one channel (the apply of the events copied).
// PostgreSQL: ErrNoReplicationThread, no statement sent.
func StartSlaveSQLThread(db *sqlx.DB, Channel string, myver *version.Version) (string, error) {
	cmd, err := startSlaveThreadStatement("SQL_THREAD", Channel, myver)
	if err != nil {
		return cmd, err
	}
	_, err = db.Exec(cmd)
	return cmd, err
}

// SetSlaveHeartbeat sets the heartbeat period (seconds) of one channel ("" for the default
// one): STOP SLAVE, the CHANGE MASTER naming that channel, START SLAVE. The statement named
// no channel before #2208, so on a named MariaDB connection it went to the default one.
// PostgreSQL has no replication heartbeat: an error, no statement.
func SetSlaveHeartbeat(db *sqlx.DB, interval string, Channel string, myver *version.Version) (string, error) {
	stmt, err := setSlaveHeartbeatStatement(interval, Channel, myver)
	if err != nil {
		return "", err
	}
	logs, err := StopSlave(db, Channel, myver)
	if err != nil {
		return logs, err
	}
	logs += "\n" + stmt
	_, changeErr := db.Exec(stmt)
	// started again even when the change failed: the channel was running before
	log, startErr := StartSlave(db, Channel, myver)
	logs += "\n" + log
	switch {
	case startErr != nil && changeErr != nil:
		return logs, fmt.Errorf("%v; the channel is left stopped: %v", changeErr, startErr)
	case startErr != nil:
		return logs, fmt.Errorf("the channel is left stopped: %v", startErr)
	}
	return logs, changeErr
}

// setSlaveHeartbeatStatement is the CHANGE MASTER / CHANGE REPLICATION SOURCE of
// SetSlaveHeartbeat, its channel named the flavor's way.
func setSlaveHeartbeatStatement(interval string, Channel string, myver *version.Version) (string, error) {
	if myver.IsPostgreSQL() {
		return "", errors.New("PostgreSQL has no replication heartbeat period")
	}
	if _, err := strconv.ParseFloat(interval, 64); err != nil {
		return "", fmt.Errorf("invalid heartbeat period %q", interval)
	}
	if err := ValidateChannel(Channel); err != nil {
		return "", err
	}
	if myver.IsMariaDB() {
		if Channel != "" {
			return "CHANGE MASTER '" + Channel + "' TO MASTER_HEARTBEAT_PERIOD=" + interval, nil
		}
		return "CHANGE MASTER TO MASTER_HEARTBEAT_PERIOD=" + interval, nil
	}
	stmt := "CHANGE MASTER TO MASTER_HEARTBEAT_PERIOD=" + interval
	if myver.GreaterEqual("8.0.23") {
		stmt = "CHANGE REPLICATION SOURCE TO SOURCE_HEARTBEAT_PERIOD=" + interval
	}
	if Channel != "" {
		stmt += " FOR CHANNEL '" + Channel + "'"
	}
	return stmt, nil
}

func SetSlaveGTIDMode(db *sqlx.DB, mode string, Channel string, myver *version.Version) (string, error) {
	var err error
	logs := ""
	log := ""
	logs, err = StopSlave(db, Channel, myver)
	logs += log
	if err != nil {
		return logs, err
	}

	stmt := "CHANGE MASTER TO MASTER_USE_GTID=" + mode
	if myver.IsMySQLOrPercona() {
		stmt = "CHANGE MASTER TO MASTER_AUTO_POSITION=1"
		if myver.GreaterEqual("8.0.23") {
			stmt = "CHANGE REPLICATION SOURCE TO SOURCE_AUTO_POSITION=1"
		}
	}

	logs += "\n" + stmt
	_, err = db.Exec(stmt)
	if err != nil {
		return logs, err
	}

	log, err = StartSlave(db, Channel, myver)
	logs += "\n" + stmt
	if err != nil {
		return logs, err
	}
	return logs, err
}

func SetSlaveExecMode(db *sqlx.DB, mode string, Channel string, myver *version.Version) (string, error) {
	var err error
	logs := ""
	log := ""
	logs, err = StopSlave(db, Channel, myver)
	logs += log
	if err != nil {
		return logs, err
	}
	stmt := "set global slave_exec_mode='" + mode + "'"
	logs += "\n" + stmt
	_, err = db.Exec(stmt)
	if err != nil {
		return logs, err
	}
	log, err = StartSlave(db, Channel, myver)
	logs += "\n" + stmt
	if err != nil {
		return logs, err
	}
	return logs, err
}

func SetSlaveParallelMode(db *sqlx.DB, mode string, Channel string, myver *version.Version) (string, error) {
	var err error
	logs := ""
	log := ""
	logs, err = StopSlave(db, Channel, myver)
	logs += log
	if err != nil {
		return logs, err
	}
	stmt := "set global slave_parallel_mode='" + mode + "'"
	logs += "\n" + stmt
	_, err = db.Exec(stmt)
	if err != nil {
		return logs, err
	}
	if Channel != "" {
		stmt := "set global " + Channel + ".slave_parallel_mode='" + mode + "'"
		_, err = db.Exec(stmt)
		if err != nil {
			return logs, err
		}
	}
	log, err = StartSlave(db, Channel, myver)
	logs += "\n" + stmt
	if err != nil {
		return logs, err
	}
	return logs, err
}

// SessionNoBinlog keeps a session's writes out of the server's binary log (MariaDB, MySQL,
// Percona; it needs SUPER or BINLOG ADMIN). A statement for a client session that repman does
// not hold itself, a mariadb client's --init-command (the flashback replay of a rejoin).
// PostgreSQL has no binary log: no PostgreSQL caller uses it.
const SessionNoBinlog = "SET SESSION " + SessionNoBinlogVariable + "=" + SessionNoBinlogValue

// SessionNoBinlogVariable and SessionNoBinlogValue are SessionNoBinlog as the session variable a
// driver sets on every connection it opens (a DSN parameter of go-sql-driver/mysql, which runs
// SET sql_log_bin=0 at each connect): a whole pool out of the binary log, the CDC apply of an
// index (cluster/replplugin/cdc endpointDB).
const (
	SessionNoBinlogVariable = "sql_log_bin"
	SessionNoBinlogValue    = "0"
)

func SetGTIDSlavePos(db *sqlx.DB, gtid string) (string, error) {
	query := "SET GLOBAL gtid_slave_pos = ?"
	_, err := db.Exec(query, gtid)
	return query, err
}

func GetBinlogDumpThreads(db *sqlx.DB, myver *version.Version) (int, string, error) {
	var i int
	query := "SELECT COUNT(*) AS n FROM INFORMATION_SCHEMA.PROCESSLIST WHERE command LIKE 'binlog dump%'"
	if myver.IsPostgreSQL() {
		// the replicas of this server: the attached WAL senders (standbys, subscribers)
		// plus the replication slots no sender holds right now -- a subscriber whose apply
		// worker is down (a DDL it misses, a restart) keeps its slot and comes back; the
		// primary must stay designated meanwhile
		query = "SELECT (SELECT COUNT(*) FROM pg_stat_replication) + (SELECT COUNT(*) FROM pg_replication_slots WHERE NOT active) AS n"
	}
	err := db.Get(&i, query)
	return i, query, err
}

func SetSemiSyncSlave(db *sqlx.DB, myver *version.Version) (string, error) {

	query := "SET GLOBAL rpl-semi-sync-slave-enabled=1"
	if myver.IsMySQLOrPercona() && ((myver.Major >= 8 && myver.Minor > 0) || (myver.Major >= 8 && myver.Minor == 0 && myver.Release >= 26)) {
		query = "SET GLOBAL rpl_semi_sync_replica_enabled=ON"
	}
	_, err := db.Exec(query)
	if err != nil {
		return query, err
	}
	query = "SET GLOBAL rpl-semi-sync-master-enabled=0"
	if myver.IsMySQLOrPercona() && ((myver.Major >= 8 && myver.Minor > 0) || (myver.Major >= 8 && myver.Minor == 0 && myver.Release >= 26)) {
		query = "SET GLOBAL rpl_semi_sync_source_enabled=OFF"
	}
	_, err = db.Exec(query)
	return query, err
}

// SetSemiSyncMasterEnabled switches only the source side of semi-sync on or off, the replica side
// untouched (a child or staging master is itself a semi-sync replica of its parent). MariaDB and
// MySQL / Percona before 8.0.26: rpl_semi_sync_master_enabled; MySQL / Percona 8.0.26+ (8.4, 9.x):
// rpl_semi_sync_source_enabled. PostgreSQL has no semi-sync plugin: nothing is sent and no error is
// returned.
func SetSemiSyncMasterEnabled(db *sqlx.DB, myver *version.Version, on bool) (string, error) {
	if myver.IsPostgreSQL() {
		return "", nil
	}
	query := "SET GLOBAL rpl_semi_sync_master_enabled=?"
	if myver.IsMySQLOrPercona() && myver.GreaterEqual("8.0.26") {
		query = "SET GLOBAL rpl_semi_sync_source_enabled=?"
	}
	_, err := db.Exec(query, on)
	return query, err
}

// SetSemiSyncSlaveEnabled switches only the replica side of semi-sync on or off, the source side
// untouched (the regression tests restore each side to the value they found). MariaDB and
// MySQL / Percona before 8.0.26: rpl_semi_sync_slave_enabled; MySQL / Percona 8.0.26+ (8.4, 9.x):
// rpl_semi_sync_replica_enabled. The setting is read when the IO thread connects: restart it to apply.
// PostgreSQL has no semi-sync plugin: nothing is sent and no error is returned.
func SetSemiSyncSlaveEnabled(db *sqlx.DB, myver *version.Version, on bool) (string, error) {
	if myver.IsPostgreSQL() {
		return "", nil
	}
	query := "SET GLOBAL rpl_semi_sync_slave_enabled=?"
	if myver.IsMySQLOrPercona() && myver.GreaterEqual("8.0.26") {
		query = "SET GLOBAL rpl_semi_sync_replica_enabled=?"
	}
	_, err := db.Exec(query, on)
	return query, err
}

func SetSemiSyncMaster(db *sqlx.DB, myver *version.Version) (string, error) {

	query := "SET GLOBAL rpl-semi-sync-master-enabled=1"
	if myver.IsMySQLOrPercona() && ((myver.Major >= 8 && myver.Minor > 0) || (myver.Major >= 8 && myver.Minor == 0 && myver.Release >= 26)) {
		query = "SET GLOBAL rpl_semi_sync_source_enabled=ON"
	}
	_, err := db.Exec(query)
	if err != nil {
		return query, err
	}
	query = "SET GLOBAL rpl-semi-sync-slave-enabled=0"
	if myver.IsMySQLOrPercona() && ((myver.Major >= 8 && myver.Minor > 0) || (myver.Major >= 8 && myver.Minor == 0 && myver.Release >= 26)) {
		query = "SET GLOBAL rpl_semi_sync_replica_enabled=OFF"
	}
	_, err = db.Exec(query)
	return query, err
}

func SetSlaveGTIDModeStrict(db *sqlx.DB, myver *version.Version) (string, error) {
	var err error
	stmt := ""
	//MySQL is strict per default with GTID tracking gap trx
	if myver.IsMariaDB() {
		stmt = "set global gtid_strict_mode=1"
		_, err = db.Exec(stmt)
		if err != nil {
			return stmt, err
		}
	}
	return stmt, nil
}

// StopAllSlaves stops EVERY channel: STOP ALL SLAVES on MariaDB; MySQL/Percona have no such
// statement, their STOP without FOR CHANNEL stops every channel (allChannelsStopStatement).
func StopAllSlaves(db *sqlx.DB, myver *version.Version) (string, error) {
	stmt := "STOP ALL SLAVES"
	if myver.IsMySQLOrPercona() {
		stmt = allChannelsStopStatement(myver)
	}
	_, err := db.Exec(stmt)
	return stmt, err
}

func SkipBinlogEvent(db *sqlx.DB, Channel string, myver *version.Version) (string, error) {
	if myver.IsMariaDB() {
		stmt := "SET @@default_master_connection='" + Channel + "'"
		_, err := db.Exec(stmt)
		if err != nil {
			return stmt, err
		}
	}
	query := "SET GLOBAL sql_slave_skip_counter=1"
	_, err := db.Exec(query)
	return query, err
}

func StartSlave(db *sqlx.DB, Channel string, myver *version.Version) (string, error) {
	cmd := ""
	if myver.IsPostgreSQL() {
		if Channel == "" {
			Channel = "alltables"
		}
		cmd += "ALTER SUBSCRIPTION " + Channel + " ENABLE"
	} else {
		if myver.IsMySQLOrPerconaGreater84() {
			cmd += "START REPLICA"
		} else {
			cmd += "START SLAVE"
		}

		if myver.IsMariaDB() && Channel != "" {
			cmd += " '" + Channel + "'"
		}
		// one link, the default channel ("") too: never START without a channel (every channel)
		cmd += mysqlChannelClause(Channel, myver)
	}
	var err error
	if myver.IsPostgreSQL() {
		err = PostgresExecReadWrite(db, cmd)
	} else {
		_, err = db.Exec(cmd)
	}
	return cmd, err
}

func ResetSlave(db *sqlx.DB, all bool, Channel string, myver *version.Version) (string, error) {
	stmt := ResetSlaveStatement(all, Channel, myver)
	if myver.IsPostgreSQL() {
		return stmt, PostgresExecReadWrite(db, stmt) // a read-only default may be in place
	}
	_, err := db.Exec(stmt)
	return stmt, err
}

// ResetSlaveStatement is the statement ResetSlave runs. all=false clears the channel's
// positions and relay logs and keeps the link; all=true also deletes the link's definition.
// MySQL/Percona name the channel, ALL or not, the default one ("") included: RESET REPLICA
// without FOR CHANNEL resets every channel (#2093), which is the explicit wipe of ResetAllSlaves
// only (allChannelsResetStatement). PostgreSQL: dropping the subscription is the only reset
// (all is not used): its callers decide whether that is wanted.
func ResetSlaveStatement(all bool, Channel string, myver *version.Version) string {
	if myver.IsPostgreSQL() {
		if Channel == "" {
			Channel = "alltables"
		}
		return "DROP SUBSCRIPTION " + Channel
	}
	stmt := "RESET SLAVE"
	if myver.IsMySQLOrPerconaGreater84() {
		stmt = "RESET REPLICA"
	}
	if myver.IsMariaDB() && Channel != "" {
		stmt += " '" + Channel + "'"
	}
	if all {
		stmt += " ALL"
	}
	stmt += mysqlChannelClause(Channel, myver)
	return stmt
}

func ResetMaster(db *sqlx.DB, Channel string, myver *version.Version) (string, error) {
	stmt := ""
	if myver.IsPostgreSQL() {
		if Channel == "" {
			Channel = "alltables"
		}
		stmt += "DROP PUBLICATION " + Channel
	} else if myver.IsMySQLOrPerconaGreater84() {
		stmt += "RESET BINARY LOGS AND GTIDS"
	} else {
		stmt += "RESET MASTER"
	}
	if myver.IsPostgreSQL() {
		return stmt, PostgresExecReadWrite(db, stmt) // a read-only default may be in place
	}
	_, err := db.Exec(stmt)

	return stmt, err
}

func SetGTIDBinlogState(db *sqlx.DB, binlogstate string) (string, error) {
	stmt := "SET GLOBAL gtid_binlog_state = '" + strings.ReplaceAll(binlogstate, "'", "''") + "'"
	_, err := db.Exec(stmt)

	return stmt, err
}

func PostgresGetChannel(db *sqlx.DB, myver *version.Version) (string, string, error) {
	stmt := ""
	if myver.IsPostgreSQL() {

		stmt += "select slot_name from pg_replication_slots"
		channels := []string{}
		err := db.Select(&channels, stmt)
		return channels[0], stmt, err
	}
	return "", stmt, errors.New("Not PostgreSQL")

}

func SetDefaultMasterConn(db *sqlx.DB, dmc string, myver *version.Version) (string, error) {

	if myver.IsMariaDB() {
		stmt := "SET @@default_master_connection='" + dmc + "'"
		_, err := db.Exec(stmt)
		return stmt, err
	}
	// MySQL replication channels are not supported at the moment
	return "", nil
}

func CheckSlavePrerequisites(db *sqlx.DB, s string, myver *version.Version) bool {
	if debug {
		log.Printf("CheckSlavePrerequisites called") // remove those warnings !!
	}
	err := db.Ping()
	/* If slave is not online, skip to next iteration */
	if err != nil {
		log.Printf("WARN : Slave %s is offline. Skipping", s)
		return false
	}
	vars, _, _ := GetVariables(db, myver)
	if vars["LOG_BIN"] == "OFF" {
		return false
	}
	return true
}

func CheckBinlogFilters(m *sqlx.DB, s *sqlx.DB, myver *version.Version) (bool, string, error) {
	logs := ""

	ms, log, err := GetMasterStatus(m, myver)
	logs += log
	if err != nil {
		return false, log, errors.New("Cannot check binlog status on master")
	}

	ss, log, err := GetMasterStatus(s, myver)
	logs += "\n" + log
	if err != nil {
		return false, logs, errors.New("ERROR: Can't check binlog status on slave")
	}
	if ms.Binlog_Do_DB == ss.Binlog_Do_DB && ms.Binlog_Ignore_DB == ss.Binlog_Ignore_DB {
		return true, logs, nil
	}
	return false, logs, nil
}

func CheckReplicationFilters(m *sqlx.DB, s *sqlx.DB, myver *version.Version) bool {
	mv, _, _ := GetVariables(m, myver)
	sv, _, _ := GetVariables(s, myver)
	if mv["REPLICATE_DO_TABLE"] == sv["REPLICATE_DO_TABLE"] && mv["REPLICATE_IGNORE_TABLE"] == sv["REPLICATE_IGNORE_TABLE"] && mv["REPLICATE_WILD_DO_TABLE"] == sv["REPLICATE_WILD_DO_TABLE"] && mv["REPLICATE_WILD_IGNORE_TABLE"] == sv["REPLICATE_WILD_IGNORE_TABLE"] && mv["REPLICATE_DO_DB"] == sv["REPLICATE_DO_DB"] && mv["REPLICATE_IGNORE_DB"] == sv["REPLICATE_IGNORE_DB"] {
		return true
	} else {
		return false
	}
}

func CheckSlaveSync(dbS *sqlx.DB, dbM *sqlx.DB, myver *version.Version) bool {
	if debug {
		log.Printf("CheckSlaveSync called")
	}
	sGtid, _, _ := GetVariableByNameToUpper(dbS, "GTID_CURRENT_POS", myver)
	mGtid, _, _ := GetVariableByNameToUpper(dbM, "GTID_CURRENT_POS", myver)
	if sGtid == mGtid {
		return true
	} else {
		return false
	}
}

func CheckSlaveSemiSync(dbS *sqlx.DB, myver *version.Version) bool {
	if debug {
		log.Printf("CheckSlaveSemiSync called")
	}
	sync, _, _ := GetVariableByNameToUpper(dbS, "RPL_SEMI_SYNC_SLAVE_STATUS", myver)

	if sync == "ON" {
		return true
	} else {
		return false
	}
}

func MasterWaitGTID(db *sqlx.DB, gtid string, timeout int) (string, error) {
	query := "SELECT MASTER_GTID_WAIT(?, ?)"
	_, err := db.Exec(query, gtid, timeout)
	return query + "(" + gtid + "-" + strconv.Itoa(timeout) + ")", err
}

// ErrWaitAborted: MASTER_GTID_WAIT or MASTER_POS_WAIT returned NULL (the wait aborted, the
// replication not running on that channel), which MasterWaitGTID and MasterPosWait ignore:
// wrapped by the Reached variants so a caller can tell it from an SQL error. MySQL and MariaDB
// only, as these functions (PostgreSQL has no such wait: the callers never send it there).
var ErrWaitAborted = errors.New("replication wait aborted")

// MasterWaitGTIDReached is MasterWaitGTID reading MASTER_GTID_WAIT's result: true once the
// replica applied gtid, false at the timeout (-1); NULL (the wait aborted) is an error, as
// MasterPosWaitReached's. MasterWaitGTID ignores it, a timeout looks like a success: kept as is
// for its callers (WaitSyncToMaster).
func MasterWaitGTIDReached(db *sqlx.DB, gtid string, timeout int) (bool, string, error) {
	query := "SELECT MASTER_GTID_WAIT(?, ?)"
	var res sql.NullInt64
	err := db.QueryRowx(query, gtid, timeout).Scan(&res)
	if err == nil && !res.Valid {
		err = fmt.Errorf("%w: MASTER_GTID_WAIT returned NULL: the wait was aborted", ErrWaitAborted)
	}
	return err == nil && res.Int64 >= 0, query + "(" + gtid + "-" + strconv.Itoa(timeout) + ")", err
}

// MasterPosWaitReached is MasterPosWait reading MASTER_POS_WAIT / SOURCE_POS_WAIT's result: true
// once the replica applied up to log:pos, false at the timeout (-1); NULL (replication not
// running on that channel) is an error. MasterPosWait ignores it: kept as is for its callers.
func MasterPosWaitReached(db *sqlx.DB, myver *version.Version, log string, pos string, timeout int, channel string) (bool, string, error) {
	funcname := "MASTER_POS_WAIT"
	if myver.IsMySQLOrPercona() && myver.GreaterEqual("8.0.26") {
		funcname = "SOURCE_POS_WAIT"
	}
	query := "SELECT " + funcname + "(?, ?, ?)"
	args := []interface{}{log, pos, timeout}
	// the 3-argument form is refused by a server with several channels (3079): MySQL/Percona
	// name the channel, the default one ("") included
	if channel != "" || mysqlNamesChannel(channel, myver) {
		query = "SELECT " + funcname + "(?, ?, ?, ?)"
		args = append(args, channel)
	}
	var res sql.NullInt64
	err := db.QueryRowx(query, args...).Scan(&res)
	if err == nil && !res.Valid {
		err = fmt.Errorf("%w: %s returned NULL: replication not running", ErrWaitAborted, funcname)
	}
	return err == nil && res.Int64 >= 0, query + "(" + log + "-" + pos + "-" + strconv.Itoa(timeout) + ")", err
}

func MasterPosWait(db *sqlx.DB, myver *version.Version, log string, pos string, timeout int, channel string) (string, error) {
	// SOURCE_POS_WAIT  before MySQL 8.0.26
	funcname := "MASTER_POS_WAIT"
	if myver.IsMySQLOrPercona() && myver.GreaterEqual("8.0.26") {
		funcname = "SOURCE_POS_WAIT"
	}

	if channel == "" && !mysqlNamesChannel(channel, myver) {
		query := "SELECT " + funcname + "(?, ?, ?)"
		_, err := db.Exec(query, log, pos, timeout)
		return query + "(" + log + "-" + pos + "-" + strconv.Itoa(timeout) + ")", err
	} else {
		query := "SELECT " + funcname + "(?, ?, ?, ?)"
		_, err := db.Exec(query, log, pos, timeout, channel)
		return query + "(" + log + "-" + pos + "-" + strconv.Itoa(timeout) + ")", err
	}
}

func SetMySQLGtidMode(db *sqlx.DB, mode string) (string, error) {
	// Validate GTID mode before using
	if err := ValidateGTIDMode(mode); err != nil {
		return "", err
	}
	query := "SET GLOBAL gtid_mode = ?"
	_, err := db.Exec(query, mode)
	return query, err
}

func SetEnforceGTIDConsistency(db *sqlx.DB, mode string) (string, error) {
	// Validate boolean value before using
	if err := ValidateBoolean(mode); err != nil {
		return "", fmt.Errorf("invalid ENFORCE_GTID_CONSISTENCY mode: %w", err)
	}
	query := "SET GLOBAL ENFORCE_GTID_CONSISTENCY = ?"
	_, err := db.Exec(query, mode)
	return query, err
}

// GetSlaveStatus reads the replication status of a channel, its errors' secrets masked
// (#2025).
func GetSlaveStatus(db *sqlx.DB, Channel string, myver *version.Version) (SlaveStatus, string, error) {
	ss, query, err := getSlaveStatusRaw(db, Channel, myver)
	ss.MaskSecrets()
	return ss, query, err
}

// GetChannelSlaveStatus reads the replication status of every channel, their errors'
// secrets masked (#2025).
func GetChannelSlaveStatus(db *sqlx.DB, myver *version.Version) ([]SlaveStatus, string, error) {
	ss, query, err := getChannelSlaveStatusRaw(db, myver)
	for i := range ss {
		ss[i].MaskSecrets()
	}
	return ss, query, err
}

// GetAllSlavesStatus reads SHOW ALL SLAVES STATUS, the errors' secrets masked (#2025).
func GetAllSlavesStatus(db *sqlx.DB, myver *version.Version) ([]SlaveStatus, string, error) {
	ss, query, err := getAllSlavesStatusRaw(db, myver)
	for i := range ss {
		ss[i].MaskSecrets()
	}
	return ss, query, err
}

// ReplicationLastReceived is when a replica's channel last received something from its
// source, a heartbeat (idle source) or an event (busy source), as the replica itself
// records it, and the channel's heartbeat period in seconds.
type ReplicationLastReceived struct {
	Received        bool          // false: nothing received since the channel started
	Age             time.Duration // how long ago, on the replica's clock
	HeartbeatPeriod float64
}

// GetReplicationLastReceived reads when a channel ("" for the default one) last received
// from its source. MySQL and Percona 5.7+ record it in performance_schema:
// LAST_HEARTBEAT_TIMESTAMP, and from 8.0 LAST_QUEUED_TRANSACTION_END_QUEUE_TIMESTAMP for the
// events of a busy source (5.7 sees the heartbeats of an idle source only), aged with the
// replica's NOW(6) so both ends use one clock. MariaDB records no such time (only the
// Slave_received_heartbeats counter of SHOW ALL SLAVES STATUS: the monitor stamps the time it
// sees it move), nor do MySQL before 5.7 and PostgreSQL: they return an error, no query (#2208).
func GetReplicationLastReceived(db *sqlx.DB, channel string, myver *version.Version) (ReplicationLastReceived, string, error) {
	var lr ReplicationLastReceived
	if !myver.IsMySQLOrPercona() || !myver.GreaterEqual("5.7") {
		return lr, "", errors.New("no last received time recorded by " + myver.Flavor + " " + myver.ToString())
	}
	// a channel that never received holds the zero timestamp, which MySQL 8 refuses in a
	// comparison (error 1525): compare Unix times, the zero one reads 0
	last := "UNIX_TIMESTAMP(s.LAST_HEARTBEAT_TIMESTAMP)"
	if myver.GreaterEqual("8.0") {
		last = "GREATEST(UNIX_TIMESTAMP(s.LAST_HEARTBEAT_TIMESTAMP), UNIX_TIMESTAMP(s.LAST_QUEUED_TRANSACTION_END_QUEUE_TIMESTAMP))"
	}
	query := "SELECT " + last + ", UNIX_TIMESTAMP(NOW(6)), c.HEARTBEAT_INTERVAL " +
		"FROM performance_schema.replication_connection_status s " +
		"JOIN performance_schema.replication_connection_configuration c ON c.CHANNEL_NAME = s.CHANNEL_NAME WHERE s.CHANNEL_NAME = ?"
	var lastReceived, now float64
	if err := db.QueryRowx(query, channel).Scan(&lastReceived, &now, &lr.HeartbeatPeriod); err != nil {
		return lr, query, err
	}
	lr.Received = lastReceived > 0
	if lr.Received {
		lr.Age = time.Duration((now - lastReceived) * float64(time.Second))
	}
	return lr, query, nil
}
