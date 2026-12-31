// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	kclient "k8s.io/client-go/kubernetes"
)

// The routes of an app on the ingress the cluster has (#2639), where OpenSVC writes them on its
// HAProxy gateway: one Ingress, with the name of the app's workload.

// AppIngress publishes the host routes of the app, each name over https to its destination port on
// the app's Service; nil without routes. It names no class and no certificate: the cluster's default
// ingress class serves it with its own, as the gateway does. A port route is refused.
func AppIngress(d orchestrators.ServiceDescription) (*networkingv1.Ingress, error) {
	if d.App.Config.Deployment == nil || len(d.App.Config.Deployment.Routes) == 0 {
		return nil, nil
	}
	prefix := networkingv1.PathTypePrefix
	var tls networkingv1.IngressTLS
	var rules []networkingv1.IngressRule
	for _, route := range config.NormalizedCopy(d.App.Config.Deployment.Routes) {
		if err := route.Validate(); err != nil {
			return nil, fmt.Errorf("route %s: %w", route.Label(), err)
		}
		if route.Mode != "host" {
			return nil, fmt.Errorf("route %s: a port route is not supported on Kubernetes, an Ingress serves host names on the ports 80 and 443 only", route.Label())
		}
		port, _ := strconv.Atoi(route.DestinationPort) // checked by Validate
		tls.Hosts = append(tls.Hosts, route.CName)
		rules = append(rules, networkingv1.IngressRule{Host: route.CName, IngressRuleValue: networkingv1.IngressRuleValue{
			HTTP: &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{{
				Path:     "/",
				PathType: &prefix,
				Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{
					Name: AppServiceName(d.Name),
					Port: networkingv1.ServiceBackendPort{Number: int32(port)},
				}},
			}}},
		}})
	}
	return &networkingv1.Ingress{
		ObjectMeta: appMeta(d.Name, AppWorkloadName(d.Name)),
		Spec:       networkingv1.IngressSpec{TLS: []networkingv1.IngressTLS{tls}, Rules: rules},
	}, nil
}

// ProvisionAppRoutes publishes the app's routes as its configuration gives them now, or withdraws
// them when it has none any more. A refused route changes nothing.
func (b *Backend) ProvisionAppRoutes(client kclient.Interface, h AppHandle) (err error) {
	defer func() { err = b.appActionError("publish the routes of", h, err) }()
	d, err := h.Describe()
	if err != nil {
		return err
	}
	ingress, err := AppIngress(d)
	if err != nil {
		return err
	}
	if ingress == nil {
		return b.WithdrawAppRoutes(client, h.Name())
	}
	service, err := appService(d, d.App.Config.Deployment.Routes)
	if err != nil {
		return err
	}

	services := client.CoreV1().Services(b.Settings.Namespace)
	if _, found, err := readAppObject(services, h.Name(), service.Name); err != nil {
		return fmt.Errorf("cannot read Service %s: %w", service.Name, err)
	} else if !found {
		return fmt.Errorf("it has no Service %s: it is not provisioned", service.Name)
	}
	// the Ingress first: one the API server refuses leaves the published routes as they are
	ingresses := client.NetworkingV1().Ingresses(b.Settings.Namespace)
	if err := ensureAppObject(ingresses, "Ingress", h.Name(), ingress); err != nil {
		return err
	}
	// one that existed has the former routes; its class, given at its creation, stays
	if err := patchAppSpec(ingresses, "Ingress", ingress.Name, map[string]any{"tls": ingress.Spec.TLS, "rules": ingress.Spec.Rules}); err != nil {
		return err
	}
	// the Service has the ports of its creation, and an Ingress reaches only the ports it has
	return patchAppSpec(services, "Service", service.Name, map[string]any{"ports": service.Spec.Ports})
}

// WithdrawAppRoutes deletes the app's Ingress: its last route is gone, or the app is dropped from the
// cluster. An unprovision keeps it, as OpenSVC keeps the routes on the gateway.
func (b *Backend) WithdrawAppRoutes(client kclient.Interface, appName string) error {
	return deleteAppObject(client.NetworkingV1().Ingresses(b.Settings.Namespace), "Ingress", appName, AppWorkloadName(appName))
}

// patchAppSpec replaces fields of the spec of an object of the app.
func patchAppSpec[T metav1.Object](api appObjectClient[T], kind, name string, fields map[string]any) error {
	patch, err := json.Marshal(map[string]any{"spec": fields})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), APICallTimeout)
	defer cancel()
	if _, err := api.Patch(ctx, name, ktypes.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("cannot change %s %s: %w", kind, name, err)
	}
	return nil
}
