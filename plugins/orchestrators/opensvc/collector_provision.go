// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
)

// The provisioning through the collector API (opensvc-use-collector-api): the service found or
// created on the collector, its tags set, its template created and provisioned on the agent.

// setServiceTags replaces the tags of the collector service idsrv by tags (comma separated),
// creating the ones the collector does not know.
func (b *Backend) setServiceTags(idsrv, tags string) {
	svc := b.Svc
	taglist := strings.Split(tags, ",")
	svctags, _ := svc.GetTags()
	for _, tag := range taglist {
		idtag, err := svc.GetTagIdFromTags(svctags, tag)
		if err != nil {
			idtag, _ = svc.CreateTag(tag)
		}
		svc.SetServiceTag(idtag, idsrv)
	}
}

// logTask logs the stderr of the collector action idaction.
func (b *Backend) logTask(idaction int) {
	task := b.Svc.GetAction(strconv.Itoa(idaction))
	if task != nil {
		b.Log(config.LvlInfo, "%s", task.Stderr)
	} else {
		b.Log(config.LvlErr, "Can't fetch task")
	}
}

// ProvisionDatabaseV1 provisions a database service through the collector API: the service
// found or created, its tags (the connection's database tags), its template (rendered by
// template once the tags are set) created and provisioned on the agent agentID, the action
// waited for.
func (b *Backend) ProvisionDatabaseV1(serviceName, agentID string, template func() (string, error)) error {
	svc := b.Svc
	var idsrv string
	mysrv, err := svc.GetServiceFromName(serviceName)
	if err == nil {
		b.Log(config.LvlInfo, "Found opensvc database service %s service %s", serviceName, mysrv.Svc_id)
		idsrv = mysrv.Svc_id
	} else {
		idsrv, err = svc.CreateService(serviceName, "MariaDB")
		if err != nil {
			b.Log(config.LvlErr, "Can't create OpenSVC service %s", err)
			return err
		}
	}
	err = svc.DeleteServiceTags(idsrv)
	if err != nil {
		b.Log(config.LvlErr, "Can't delete service tags: %s", err)
		return err
	}
	b.setServiceTags(idsrv, svc.ProvTags)

	// create template && bootstrap
	res, err := template()
	if err != nil {
		return err
	}
	idtemplate, _ := svc.CreateTemplate(serviceName, res)
	idaction, _ := svc.ProvisionTemplate(idtemplate, agentID, serviceName)
	err = b.WaitDequeue(idaction)
	if err != nil {
		b.Log(config.LvlErr, "%s", err)
		return err
	}
	b.logTask(idaction)
	return nil
}

// CollectorProxyService finds or creates the collector service of a proxy (namespace/svc/name)
// and sets its tags (the connection's proxy tags).
func (b *Backend) CollectorProxyService(namespace, name string) error {
	svc := b.Svc
	var idsrv string
	mysrv, err := svc.GetServiceFromName(namespace + "/svc/" + name)
	if err == nil {
		idsrv = mysrv.Svc_id
		b.Log(config.LvlInfo, "Found existing service %s service %s", namespace+"/"+name, idsrv)

	} else {
		idsrv, err = svc.CreateService(namespace+"/svc/"+name, "MariaDB")
		if err != nil {
			b.Log(config.LvlErr, "Can't create OpenSVC proxy service")
			return err
		}
	}
	b.Log(config.LvlInfo, "Attaching internal id  %s to opensvc service id %s", namespace+"/"+name, idsrv)

	err = svc.DeleteServiceTags(idsrv)
	if err != nil {
		b.Log(config.LvlErr, "Can't delete service tags")
		return err
	}
	b.setServiceTags(idsrv, svc.ProvProxTags)
	return nil
}

// ProvisionCollectorTemplate creates the template of serviceName on the collector and provisions
// it on the agent agentID; the action is waited for, its output logged.
func (b *Backend) ProvisionCollectorTemplate(serviceName, template, agentID string) error {
	svc := b.Svc
	idtemplate, err := svc.CreateTemplate(serviceName, template)
	if err != nil {
		return err
	}
	idaction, _ := svc.ProvisionTemplate(idtemplate, agentID, serviceName)
	b.WaitDequeue(idaction)
	b.logTask(idaction)
	return nil
}
