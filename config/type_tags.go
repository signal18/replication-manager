// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

// TypeTags is the configuration key holding the configurator tags of an app type
// (cluster/configurator/module.go): the field, its key, nil for an unknown type.
func (conf *Config) TypeTags(t string) (*string, string) {
	switch t {
	case "db":
		return &conf.ProvTags, "prov-db-tags"
	case "proxy":
		return &conf.ProvProxTags, "prov-proxy-tags"
	case "postgres":
		return &conf.ProvPostgresTags, "prov-postgres-tags"
	case "php":
		return &conf.ProvPhpTags, "prov-php-tags"
	case "manticore":
		return &conf.ProvManticoreTags, "prov-manticore-tags"
	case "clickhouse":
		return &conf.ProvClickhouseTags, "prov-clickhouse-tags"
	case "elasticsearch":
		return &conf.ProvElasticsearchTags, "prov-elasticsearch-tags"
	case "kafka":
		return &conf.ProvKafkaTags, "prov-kafka-tags"
	case "valkey":
		return &conf.ProvValkeyTags, "prov-valkey-tags"
	case "memcached":
		return &conf.ProvMemcachedTags, "prov-memcached-tags"
	case "rabbitmq":
		return &conf.ProvRabbitmqTags, "prov-rabbitmq-tags"
	}
	return nil, ""
}
