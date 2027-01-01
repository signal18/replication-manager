// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	k8sbackend "github.com/signal18/replication-manager/plugins/orchestrators/kubernetes"
	apiv1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

const (
	// k8sAppName is the test's own app. The name is fixed: the ConfigMap and the Secret an unprovision
	// keeps are the same ones at each run. It is reserved for the test: their label tells that they are
	// of an app of this name, not that the test made them.
	k8sAppName     = "regtest-grav"
	k8sAppTemplate = "grav/grav"
	// k8sAppVolume is the app's volume, on the pool drbd in the template: an added app's volumes are
	// named <app>-<pool>.
	k8sAppVolume = k8sAppName + "-drbd"
	// k8sAppWait bounds the wait for one state, the download of the image included.
	k8sAppWait = 5 * time.Minute
)

// TestK8SAppService (#2639) runs an app on a real Kubernetes cluster: the catalogue's Grav, one
// Deployment with one volume and one https route, provisioned, stopped, started, restarted and
// unprovisioned by the functions the API calls. The unit tests have a fake API server, without the
// controllers that make a pod, bind a claim or serve a route.
//
// While the app runs, Grav itself must answer on its route, through the ingress of the cluster
// (k8sAppGravAnswers). Each stop and start keeps the objects of the app, its claim included, and
// gives it another pod. An unprovision deletes the workload, the Service and the claim, and keeps
// the variables and the route, as on OpenSVC; the route goes with the app.
//
// What the cluster must have is in KUBERNETES_PROVISIONING.md ("Kubernetes regtests"); the test reads
// with the permissions of the Role documented there. It changes the objects of its own app only, and
// stops before any change when an app, a workload, a Service, a claim or an Ingress of that name exists,
// or a ConfigMap or a Secret of that name without the app's label.
func (regtest *RegTest) TestK8SAppService(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	logf := func(format string, args ...any) {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", "K8SAppService: "+format, args...)
	}
	fail := func(format string, args ...any) bool {
		logf("FAIL "+format, args...)
		return false
	}
	if cl.GetOrchestrator() != config.ConstOrchestratorKubernetes {
		test.SkipReason = "the orchestrator of the cluster is not Kubernetes"
		return false
	}
	client, err := cl.K8SConnectAPI()
	if err != nil {
		return fail("cannot connect to the Kubernetes API: %s", err)
	}
	findApp := func() *cluster.App {
		for _, a := range cl.GetAppsCopy() {
			if a != nil && a.Name == k8sAppName {
				return a
			}
		}
		return nil
	}

	if findApp() != nil {
		return fail("the cluster already has an app %s: nothing was changed", k8sAppName)
	}
	objects, err := k8sAppObjects(client, cl.Name)
	if err != nil {
		return fail("%s: nothing was changed", err)
	}
	for _, kind := range []string{"Deployment", "StatefulSet", "Service", "PVC", "Ingress"} {
		if _, found := objects[kind]; found {
			return fail("the namespace already has a %s of an app %s: nothing was changed", kind, k8sAppName)
		}
	}

	if err := cl.AddSeededApp(k8sAppName, "", "", k8sAppTemplate, false); err != nil {
		return fail("cannot add the app: %s", err)
	}
	app := findApp()
	if app == nil {
		return fail("the app is not found after its add")
	}
	provisioned, dropped := false, false
	defer func() {
		if provisioned {
			if err := cl.UnprovisionAppService(app); err != nil {
				logf("teardown: unprovision failed, the app is left in the cluster: %s", err)
				return
			}
			cl.ClearAppProvisioned(app)
		}
		if !dropped {
			if err := cl.RemoveAppMonitor(app.GetHost(), app.GetPort()); err != nil {
				logf("teardown: the app is not dropped: %s", err)
			}
		}
	}()

	// The template's route name is made of Cloud18 settings. This one never resolves (RFC 6761): the
	// route is asked for at the ingress's address.
	routeName := k8sAppName + "." + cl.Name + ".test"
	app.Lock()
	routes := app.AppConfig.Deployment.Routes
	if len(routes) == 1 {
		routes[0].CName = routeName
		app.AppConfig.Deployment.EnforceSinglePrimary()
	}
	app.Unlock()
	if len(routes) != 1 {
		return fail("the template %s has %d routes, expected one", k8sAppTemplate, len(routes))
	}

	sameObjects := func() error {
		found, err := k8sAppObjects(client, cl.Name)
		if err == nil && !maps.Equal(found, objects) {
			err = fmt.Errorf("the objects of the app are %v, expected %v", found, objects)
		}
		return err
	}
	var pod types.UID
	// running waits for another pod than the last one, then for Grav on the route.
	running := func(step string) bool {
		former := pod
		if err := tlsWait(k8sAppWait, func() (err error) {
			pod, err = k8sAppNewPod(client, cl.Name, former)
			return err
		}); err != nil {
			return fail("%s: %s", step, err)
		}
		if err := tlsWait(k8sAppWait, func() error {
			grav, answer, err := k8sAppGravAnswers(client, cl.Name, routeName)
			if err == nil && !grav {
				err = fmt.Errorf("the answer on the route is not Grav's: %s", answer)
			}
			return err
		}); err != nil {
			return fail("%s: %s", step, err)
		}
		logf("%s: pod %s is ready, Grav answers on https://%s, app state %s", step, pod, routeName, app.GetState())
		return true
	}

	provisioned = true
	if err := cl.InitAppService(app); err != nil {
		return fail("provision: %s", err)
	}
	if !running("provision") {
		return false
	}
	if objects, err = k8sAppObjects(client, cl.Name); err != nil {
		return fail("provision: %s", err)
	}
	for _, kind := range []string{"Deployment", "Service", "PVC", "Ingress", "ConfigMap"} {
		if _, found := objects[kind]; !found {
			return fail("provision: the app has no %s", kind)
		}
	}
	// a controller that sends every name to the app would prove nothing about its route
	if grav, answer, _ := k8sAppGravAnswers(client, cl.Name, "other."+routeName); grav {
		return fail("provision: Grav answers on a name without a route: %s", answer)
	}

	if err := cl.StopAppService(app, ""); err != nil {
		return fail("stop: %s", err)
	}
	if err := tlsWait(k8sAppWait, func() error {
		pods, err := k8sAppPods(client, cl.Name)
		if err == nil && len(pods) > 0 {
			err = fmt.Errorf("the app still has %d pods", len(pods))
		}
		if err != nil {
			return err
		}
		// the ingress answers by itself now: an answer, and not Grav's
		grav, answer, err := k8sAppGravAnswers(client, cl.Name, routeName)
		if err == nil && grav {
			err = fmt.Errorf("Grav still answers on the route: %s", answer)
		}
		return err
	}); err != nil {
		return fail("stop: %s", err)
	}
	if err := sameObjects(); err != nil {
		return fail("stop: %s", err)
	}
	logf("stop: no pod, the route is not answered by Grav")

	if err := cl.StartAppService(app, ""); err != nil {
		return fail("start: %s", err)
	}
	if !running("start") {
		return false
	}
	if err := sameObjects(); err != nil {
		return fail("start: %s", err)
	}

	if err := cl.RunAction(cluster.DeployAction{Kind: cluster.ActionRestart}, cl.AppActionMembers(app, "")); err != nil {
		return fail("restart: %s", err)
	}
	if !running("restart") {
		return false
	}
	if err := sameObjects(); err != nil {
		return fail("restart: %s", err)
	}

	if err := cl.UnprovisionAppService(app); err != nil {
		return fail("unprovision: %s", err)
	}
	cl.ClearAppProvisioned(app)
	provisioned = false
	for _, kind := range []string{"Deployment", "Service", "PVC"} {
		delete(objects, kind)
	}
	if err := tlsWait(k8sAppWait, sameObjects); err != nil {
		return fail("unprovision: %s", err)
	}
	logf("unprovision: the workload, the Service and the claim are gone, the variables and the route are kept")

	if err := cl.RemoveAppMonitor(app.GetHost(), app.GetPort()); err != nil {
		return fail("drop: %s", err)
	}
	dropped = true
	delete(objects, "Ingress")
	if err := tlsWait(k8sAppWait, sameObjects); err != nil {
		return fail("drop: %s", err)
	}
	return true
}

// k8sAppObjects gives the UID of each object of the test's app, by kind. An object of that name without
// the app's label is an error: replication-manager did not make it, and a provision would write the
// app's variables into such a ConfigMap or Secret, as OpenSVC does.
func k8sAppObjects(client kubernetes.Interface, namespace string) (map[string]types.UID, error) {
	ctx, cancel := context.WithTimeout(context.Background(), k8sbackend.APICallTimeout)
	defer cancel()
	workload, get := k8sbackend.AppWorkloadName(k8sAppName), metav1.GetOptions{}
	found := map[string]types.UID{}
	for kind, read := range map[string]func() (metav1.Object, error){
		"Deployment": func() (metav1.Object, error) { return client.AppsV1().Deployments(namespace).Get(ctx, workload, get) },
		"StatefulSet": func() (metav1.Object, error) {
			return client.AppsV1().StatefulSets(namespace).Get(ctx, workload, get)
		},
		"Service": func() (metav1.Object, error) {
			return client.CoreV1().Services(namespace).Get(ctx, k8sbackend.AppServiceName(k8sAppName), get)
		},
		"PVC": func() (metav1.Object, error) {
			return client.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, k8sbackend.AppPVCName(k8sAppName, k8sAppVolume), get)
		},
		"ConfigMap": func() (metav1.Object, error) { return client.CoreV1().ConfigMaps(namespace).Get(ctx, workload, get) },
		"Secret":    func() (metav1.Object, error) { return client.CoreV1().Secrets(namespace).Get(ctx, workload, get) },
		"Ingress": func() (metav1.Object, error) {
			return client.NetworkingV1().Ingresses(namespace).Get(ctx, workload, get)
		},
	} {
		object, err := read()
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("cannot read the %s of the app: %w", kind, err)
		}
		if object.GetLabels()[k8sbackend.AppLabel] != k8sAppName {
			return nil, fmt.Errorf("the %s %s is not one of the app %s", kind, object.GetName(), k8sAppName)
		}
		found[kind] = object.GetUID()
	}
	return found, nil
}

func k8sAppPods(client kubernetes.Interface, namespace string) ([]apiv1.Pod, error) {
	ctx, cancel := context.WithTimeout(context.Background(), k8sbackend.APICallTimeout)
	defer cancel()
	pods, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: k8sbackend.AppLabel + "=" + k8sAppName})
	if err != nil {
		return nil, fmt.Errorf("cannot list the pods of the app: %w", err)
	}
	return pods.Items, nil
}

// k8sAppNewPod gives the one pod of the app once it is ready and is not the former one.
func k8sAppNewPod(client kubernetes.Interface, namespace string, former types.UID) (types.UID, error) {
	pods, err := k8sAppPods(client, namespace)
	if err != nil {
		return former, err
	}
	if len(pods) != 1 {
		return former, fmt.Errorf("the app has %d pods, expected one", len(pods))
	}
	if pods[0].UID == former {
		return former, fmt.Errorf("the app still has its former pod %s", pods[0].Name)
	}
	for _, c := range pods[0].Status.Conditions {
		if c.Type == apiv1.PodReady && c.Status == apiv1.ConditionTrue && pods[0].DeletionTimestamp == nil {
			return pods[0].UID, nil
		}
	}
	return former, fmt.Errorf("the pod %s is not ready (%s)", pods[0].Name, pods[0].Status.Phase)
}

// k8sAppGravAnswers asks for https://<name>/ at the address the ingress controller published for the
// app's route.
func k8sAppGravAnswers(client kubernetes.Interface, namespace, name string) (grav bool, answer string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), k8sbackend.APICallTimeout)
	defer cancel()
	ingress, err := client.NetworkingV1().Ingresses(namespace).Get(ctx, k8sbackend.AppWorkloadName(k8sAppName), metav1.GetOptions{})
	if err != nil {
		return false, "", fmt.Errorf("cannot read the Ingress of the app: %w", err)
	}
	for _, a := range ingress.Status.LoadBalancer.Ingress {
		if address := a.IP + a.Hostname; address != "" { // a controller gives one of them
			return k8sAppGravPage(address, name)
		}
	}
	return false, "", fmt.Errorf("the Ingress has no address in its status: no ingress controller serves it")
}

// k8sAppGravPage opens https://<name>/ at an address, the name being the one of the TLS handshake and
// of the request, and says whether the page is Grav's. A status is not enough, the ingress has pages
// of its own: the page holds the generator tag Grav gives the pages of a site or, on a new site, which
// Grav redirects to its admin page, the settings it writes into that one.
func k8sAppGravPage(address, name string) (grav bool, answer string, err error) {
	client := http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		// the redirects too go to the ingress
		DialContext: func(ctx context.Context, network, target string) (net.Conn, error) {
			_, port, err := net.SplitHostPort(target)
			if err != nil {
				return nil, err
			}
			return new(net.Dialer).DialContext(ctx, network, net.JoinHostPort(address, port))
		},
		// the certificate is the ingress's own, not checked here nor by the app's monitor (GetAppHTTPStatus)
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		// Grav's own redirects stay on the route. Any other one is not followed: it is then the answer,
		// which is not Grav's page.
		port := req.URL.Port()
		if req.URL.Scheme != "https" || !strings.EqualFold(req.URL.Hostname(), name) || (port != "" && port != "443") || len(via) >= 10 {
			return http.ErrUseLastResponse
		}
		return nil
	}}
	resp, err := client.Get("https://" + name + "/")
	if err != nil {
		return false, "", err
	}
	defer resp.Body.Close()
	page, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return false, "", err
	}
	grav = resp.StatusCode == http.StatusOK &&
		(strings.Contains(string(page), `content="GravCMS"`) || strings.Contains(string(page), "window.__GRAV_CONFIG__"))
	return grav, strings.TrimSpace(resp.Request.URL.String() + " " + resp.Status + " " + resp.Header.Get("Location")), nil
}
