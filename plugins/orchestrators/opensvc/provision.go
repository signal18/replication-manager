// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// The definition of a service on a v3 agent: created and provisioned once, pushed in place
// after. What the definition says is the render's (DatabaseTemplateV3, ProxyTemplateV3,
// AppSections); what must exist before it (the namespace's secret and config, the jobs key, the
// sensor prerequisites) is the namespace level's.

// title is the kind of a service at the start of a log line.
func title(d orchestrators.ServiceDescription) string {
	switch d.Kind {
	case orchestrators.KindProxy:
		return "Proxy"
	case orchestrators.KindApp:
		return "App"
	}
	return "Database"
}

// CreateAndProvision creates the v3 object of the service from its definition (an object that
// exists already is reused; an app's creation waits out an orchestration in progress), waits the
// provision delay (prov-opensvc-v3-provision-delay), then provisions it. A database service
// placed for failover is started after (its provision leaves it stopped, and its orchestrator
// does not start it while the instance with the volume is in warn, the DRBD peer still syncing).
func (b *Backend) CreateAndProvision(d orchestrators.ServiceDescription, definition []byte) error {
	svc := b.Svc
	var body []byte
	create := func() error {
		var cerr error
		body, cerr = svc.CreateTemplateV3(d.Namespace, d.ServiceName, d.Placement.Agent, definition)
		return cerr
	}
	var err error
	if d.Kind == orchestrators.KindApp {
		err = b.ActionWhenIdle(d.Namespace, d.ServiceName, create)
	} else {
		err = create()
	}
	if err != nil {
		if !IsAlreadyExists(err) {
			b.Log(config.LvlErr, "Can not provision %s:  %s ", word(d), err)
			return err
		}
		b.Log(config.LvlInfo, "%s template already exists, reusing existing template: %s", title(d), d.ServiceName)
	} else {
		b.Log(config.LvlInfo, "Template created with response: %s", body)
	}

	delay := NormalizeV3ProvisionDelay(b.Settings.V3ProvisionDelay)
	time.Sleep(time.Duration(delay) * time.Second)

	if err := svc.ProvisionServiceV3(d.Namespace, d.ServiceName); err != nil {
		return err
	}
	if d.Kind == orchestrators.KindDatabase && d.Placement.Failover {
		return b.startOrRecover(d.Namespace, d.ServiceName)
	}
	return nil
}

// PushDefinition writes the definition of a live service in place (nothing restarts: the next
// restart runs it), calls pushed once the agent took it, and returns only once the node of the
// service has loaded it: om3 commits the file synchronously but reloads the instance config
// asynchronously, a start issued right after the write ran on the previous definition (#1792).
// The volume objects then follow the sizes the definition declares (GrowDefinitionVolumes):
// owner and ownerID name the server (its URL, server true) or the app (its name and id).
func (b *Backend) PushDefinition(d orchestrators.ServiceDescription, definition []byte, owner, ownerID string, server bool, pushed func()) error {
	ns, kind, name, err := SplitServiceName(d.ServiceName)
	if err != nil {
		return err
	}
	b.Log(config.LvlInfo, "Refreshing OpenSVC template for %s", d.ServiceName)
	if _, err = b.Svc.UpdateObjectV3(ns, kind, name, definition); err != nil {
		return err
	}
	if pushed != nil {
		pushed()
	}
	if err := b.Svc.WaitObjectConfigSettledV3(d.Placement.Agent, ns, kind, name, ConfigSettleTimeout); err != nil {
		return err
	}
	b.GrowDefinitionVolumes(d.ServiceName, d.Placement.Agent, definition, owner, ownerID, server)
	return nil
}
