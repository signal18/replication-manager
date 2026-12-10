// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

// withDBTags is a Configurator whose db type has tags in force (the tests of the db rendering).
func withDBTags(tags []string) *Configurator {
	c := &Configurator{}
	c.SetTags(TypeDB, tags)
	return c
}
