// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//
//	Stephane Varoqui  <svaroqui@gmail.com>
//
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.
package cluster

import (
	"errors"
	"fmt"
	"strconv"

	mysqldrv "github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
)

func (cluster *Cluster) GetProxyFromName(name string) DatabaseProxy {
	for _, pr := range cluster.Proxies {
		if pr.GetId() == name {
			return pr
		}
	}
	return nil
}

func (cluster *Cluster) GetClusterProxyConn() (*sqlx.DB, error) {
	if len(cluster.Proxies) == 0 {
		return nil, errors.New("No proxies defined")
	}
	prx := cluster.Proxies[0]
	if prx.GetHost() == "" {
		return nil, errors.New("No proxies definition")
	}
	if cluster.isPostgresMaster() {
		return cluster.postgresProxyConnection(prx.GetHost(), prx.GetWritePort())
	}

	buildDSN := func(tls bool) string {
		params := fmt.Sprintf("?timeout=%ds", cluster.Conf.Timeout)
		if tls {
			params += ConstTLSSkipVerify
		}
		return cluster.GetDbUser() + ":" + cluster.GetDbPass() + "@" +
			"tcp(" + prx.GetHost() + ":" + strconv.Itoa(prx.GetWritePort()) + ")/" + params
	}

	dsn := buildDSN(cluster.HaveAutoTLS || cluster.HaveDBTLSCert)
	conn, err := sqlx.Open("mysql", dsn)
	if err == nil {
		return conn, nil
	}
	// Auto-detect error 3159: server requires TLS — upgrade and remember for next calls.
	if driverErr, ok := err.(*mysqldrv.MySQLError); ok && driverErr.Number == 3159 && !cluster.HaveAutoTLS && !cluster.HaveDBTLSCert {
		cluster.Lock()
		cluster.HaveAutoTLS = true
		cluster.Unlock()
		conn, err = sqlx.Open("mysql", buildDSN(true))
		if err != nil {
			cluster.Lock()
			cluster.HaveAutoTLS = false
			cluster.Unlock()
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlWarn,
				"Auto-enabled TLS with InsecureSkipVerify=true for proxy cluster connection (error 3159)."+
					" Certificate authenticity is NOT verified — configure monitoring-ssl-ca/cert/key for full TLS validation.")
		}
	}
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
			"Can't get a proxy %s connection: %s", dsn, err)
	}
	return conn, err
}

// OpenProxyConnection opens a connection to the cluster's database through a proxy listening at
// host:port (the proxy's GetClusterConnection), with the cluster's credentials, or the
// monitoring-write-heartbeat-credential when set; TLS is upgraded on error 3159 and remembered.
func (cluster *Cluster) OpenProxyConnection(host string, port int) (*sqlx.DB, error) {
	if cluster.isPostgresMaster() {
		return cluster.postgresProxyConnection(host, port)
	}

	buildDSN := func(tls bool) string {
		params := fmt.Sprintf("?timeout=%ds", cluster.Conf.Timeout)
		if tls {
			params += ConstTLSSkipVerify
		}
		creds := cluster.GetDbUser() + ":" + cluster.GetDbPass()
		if cluster.Conf.MonitorWriteHeartbeatCredential != "" {
			creds = cluster.Conf.GetDecryptedValue("monitoring-write-heartbeat-credential")
		}
		dsn := creds + "@"
		if host != "" {
			dsn += "tcp(" + host + ":" + strconv.Itoa(port) + ")/" + params
		}
		return dsn
	}

	conn, err := sqlx.Open("mysql", buildDSN(cluster.HaveAutoTLS || cluster.HaveDBTLSCert))
	if err == nil {
		return conn, nil
	}
	// Auto-detect error 3159: server requires TLS — upgrade and remember for next calls.
	if driverErr, ok := err.(*mysqldrv.MySQLError); ok && driverErr.Number == 3159 && !cluster.HaveAutoTLS && !cluster.HaveDBTLSCert {
		cluster.Lock()
		cluster.HaveAutoTLS = true
		cluster.Unlock()
		conn, err = sqlx.Open("mysql", buildDSN(true))
		if err != nil {
			cluster.Lock()
			cluster.HaveAutoTLS = false
			cluster.Unlock()
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModProxy, config.LvlWarn,
				"Auto-enabled TLS with InsecureSkipVerify=true for proxy %s (error 3159)."+
					" Certificate authenticity is NOT verified — configure monitoring-ssl-ca/cert/key for full TLS validation.", host)
		}
	}
	return conn, err
}
