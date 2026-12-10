// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017 Signal 18 Cloud SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <stephane@signal18.io>
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/sirupsen/logrus"
)

func (configurator *Configurator) SetConfig(conf config.Config) {
	configurator.ClusterConfig = conf
	// the tags of every type from its key (prov-db-tags, prov-proxy-tags, prov-<type>-tags); the db
	// and proxy lists keep their split as before (an empty key is one empty tag)
	for _, t := range Types() {
		v, _ := conf.TypeTags(t)
		if v == nil {
			continue
		}
		if t == TypeDB || t == TypeProxy {
			configurator.SetTags(t, strings.Split(*v, ","))
		} else if *v != "" {
			configurator.SetTags(t, strings.Split(*v, ","))
		}
	}
}

func (configurator *Configurator) SetLogger(logger *logrus.Logger) {
	configurator.Logger = logger
}

func (configurator *Configurator) SetDBCores(value string) {
	configurator.ClusterConfig.ProvCores = value
}

func (configurator *Configurator) SetDBMemory(value string) {
	configurator.ClusterConfig.ProvMem = value
}

func (configurator *Configurator) SetDBDisk(value string) {
	configurator.ClusterConfig.ProvDisk = value
}

func (configurator *Configurator) SetDBDiskIOPS(value string) {
	configurator.ClusterConfig.ProvIops = value
}

func (configurator *Configurator) SetDBMaxConnections(value string) {
	valueNum, err := strconv.Atoi(value)
	if err != nil {
		configurator.ClusterConfig.ProvMaxConnections = 1000
		return
	}
	configurator.ClusterConfig.ProvMaxConnections = valueNum
}

func (configurator *Configurator) SetDBReplicationParallelThreads(value string) {
	valueNum, err := strconv.Atoi(value)
	if err != nil || valueNum < 0 {
		valueNum = 32
	}
	configurator.ClusterConfig.ProvReplicationParallelThreads = valueNum
}

func (configurator *Configurator) SetDBReplicationDomainParallelThreads(value string) {
	valueNum, err := strconv.Atoi(value)
	if err != nil || valueNum < 0 {
		valueNum = 0
	}
	configurator.ClusterConfig.ProvReplicationDomainParallelThreads = valueNum
}

// SetDBBinlogTotalSizePct keeps a value between 1 and 100, the current one otherwise.
func (configurator *Configurator) SetDBBinlogTotalSizePct(value string) {
	if v, err := strconv.Atoi(value); err == nil && v > 0 && v <= 100 {
		configurator.ClusterConfig.ProvBinlogTotalSizePct = v
	}
}

func (configurator *Configurator) SetDBExpireLogDays(value string) {
	valueNum, err := strconv.Atoi(value)
	if err != nil {
		configurator.ClusterConfig.ProvExpireLogDays = 5
	}
	configurator.ClusterConfig.ProvExpireLogDays = valueNum
}

func (configurator *Configurator) SetProxyCores(value string) {
	configurator.ClusterConfig.ProvProxCores = value
}

func (configurator *Configurator) SetProxyMemorySize(value string) {
	configurator.ClusterConfig.ProvProxMem = value
}

func (configurator *Configurator) SetProxyDiskSize(value string) {
	configurator.ClusterConfig.ProvProxDisk = value
}
