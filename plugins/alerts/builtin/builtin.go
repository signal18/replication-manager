// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package builtin links the built-in alert channels into the binary: each registers its kind
// at init (alerts.RegisterKind). The server imports it. It cannot be plugins/alerts itself,
// which every channel imports (an import cycle).
package builtin

import (
	_ "github.com/signal18/replication-manager/plugins/alerts/alertmanager"
	_ "github.com/signal18/replication-manager/plugins/alerts/mail"
	_ "github.com/signal18/replication-manager/plugins/alerts/pushover"
	_ "github.com/signal18/replication-manager/plugins/alerts/script"
	_ "github.com/signal18/replication-manager/plugins/alerts/slack"
	_ "github.com/signal18/replication-manager/plugins/alerts/teams"
	_ "github.com/signal18/replication-manager/plugins/alerts/telegram"
)
