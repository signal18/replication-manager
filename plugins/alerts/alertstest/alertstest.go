// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package alertstest is the cluster view the tests of the alert channels hand a channel: a
// configuration, a state machine and the suppression flag, nothing sent anywhere. Imported by
// tests only.
package alertstest

import (
	"fmt"
	"sync"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/alert/mailer"
	"github.com/signal18/replication-manager/utils/alert/slackman"
	"github.com/signal18/replication-manager/utils/state"
	log "github.com/sirupsen/logrus"
)

// Cluster implements alerts.Cluster for the tests.
type Cluster struct {
	Name       string
	Conf       *config.Config
	SM         *state.StateMachine
	Suppressed bool

	mu   sync.Mutex
	logs []string
}

// New is a test cluster named c1 with an empty configuration and an initialised state machine.
func New() *Cluster {
	sm := new(state.StateMachine)
	sm.Init()
	return &Cluster{Name: "c1", Conf: new(config.Config), SM: sm}
}

func (c *Cluster) GetName() string         { return c.Name }
func (c *Cluster) GetConf() *config.Config { return c.Conf }

// LogModulePrintf keeps the line (Logs).
func (c *Cluster) LogModulePrintf(_ bool, _ int, level string, format string, args ...interface{}) int {
	c.mu.Lock()
	c.logs = append(c.logs, level+" "+fmt.Sprintf(format, args...))
	c.mu.Unlock()
	return 0
}

// Logs are the lines logged so far.
func (c *Cluster) Logs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.logs...)
}

func (c *Cluster) LogPanicToFile(string)                {}
func (c *Cluster) GetInstanceAddress() string           { return "monitor:10001" }
func (c *Cluster) GetStateMachine() *state.StateMachine { return c.SM }
func (c *Cluster) IsAlertSuppressed() bool              { return c.Suppressed }
func (c *Cluster) GetAlertMailRecipients() string       { return c.Conf.MailTo }
func (c *Cluster) GetAlertMailer() (*mailer.Mailer, error) {
	return nil, fmt.Errorf("no mailer in tests")
}
func (c *Cluster) RecordAlertMailSend(error)           {}
func (c *Cluster) GetLogSlack() *slackman.SlackManager { return nil }
func (c *Cluster) GetLogPushover() *log.Logger         { return nil }
func (c *Cluster) GetLogrus() *log.Logger              { return log.New() }
