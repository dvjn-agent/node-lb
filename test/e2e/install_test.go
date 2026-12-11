//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	defaultUpgradeFrom = "v0.2.0"
	releaseManifests   = "https://raw.githubusercontent.com/dvjn/node-lb/%s/deploy/%s"

	proxyPods      = "app.kubernetes.io/name=node-lb-proxy"
	controllerPods = "app.kubernetes.io/name=node-lb-controller"
	groupServices  = "app.kubernetes.io/managed-by=node-lb-proxy"
	retiredName    = "node-lb-proxy"
	retiredLease   = "proxy.node-lb.dvjn.dev"

	installTimeout = 3 * time.Minute
)

// layer4Result is what installing without the Gateway API CRDs showed.
type layer4Result struct {
	proxyReady        []string
	proxyRestarts     int
	controllerLogs    string
	controllerRestart int
	l4Ingress         string

	restartsAfterCRDs int
	classController   string
}

// groupSnapshot is the part of the upgrade Gateway's state that must not
// move during an upgrade.
type groupSnapshot struct {
	UID, Generation, Ports, Labels, Annotations, IP   string
	GatewayAccepted, GatewayProgrammed, RouteAccepted string
}

type probeFailure struct {
	at  time.Time
	err string
}

type upgradeResult struct {
	from             string
	before, after    groupSnapshot
	failures         []probeFailure
	probes           int
	leftovers        string
	leftoversChecked bool
}

var (
	layer4  layer4Result
	upgrade *upgradeResult
)

// install runs the three install phases: layer 4 alone without the CRDs,
// then the previous release with its proxy serving a Gateway, then this
// build over it.
func install() error {
	from, set := os.LookupEnv("E2E_UPGRADE_FROM")
	if !set {
		from = defaultUpgradeFrom
	}
	e, err := installLayer4Alone()
	if err != nil {
		return fmt.Errorf("layer 4 alone: %w", err)
	}
	if from == "" {
		return applyCurrent()
	}
	upgrade = &upgradeResult{from: from}
	if err := installPrevious(e, from); err != nil {
		return fmt.Errorf("installing %s: %w", from, err)
	}
	return upgradeToCurrent(e)
}

func installLayer4Alone() (clusterEnv, error) {
	if err := applyFile("node-lb.yaml"); err != nil {
		return clusterEnv{}, err
	}
	for _, workload := range []string{"deployment/node-lb-controller", "daemonset/node-lb-agent"} {
		if err := rollout(workload); err != nil {
			return clusterEnv{}, err
		}
	}
	if err := poll(statusTimeout, "proxy pods to run on both nodes", func() (bool, string) {
		phases, err := kubectlOut("-n", gatewayNamespace, "get", "pods", "-l", proxyPods, "-o", "jsonpath={.items[*].status.phase}")
		return err == nil && phases == "Running Running", phases
	}); err != nil {
		return clusterEnv{}, err
	}

	e, err := prepareNodes()
	if err != nil {
		return e, err
	}
	envOnce.Do(func() { env = e })
	if err := applyManifest(deploymentManifest("l4-only", "")); err != nil {
		return e, err
	}
	if err := applyManifest(serviceManifest("l4-only", "l4-only", "", "Cluster")); err != nil {
		return e, err
	}
	if err := poll(statusTimeout, "l4-only to get an address", func() (bool, string) {
		ip, err := serviceIngressIPs("l4-only")
		layer4.l4Ingress = ip
		return err == nil && ip == e.defaultIP, ip
	}); err != nil {
		return e, err
	}
	if _, err := kubectlOut("delete", "service,deployment", "l4-only", "--wait=true"); err != nil {
		return e, err
	}
	if err := poll(gcTimeout, "l4-only's tables to drop", func() (bool, string) {
		tables, err := listLBTables(e.defaultNode)
		return err == nil && len(tables) == 0, fmt.Sprint(tables, err)
	}); err != nil {
		return e, err
	}

	if layer4.proxyReady, err = podField(proxyPods, `{.items[*].status.conditions[?(@.type=="Ready")].status}`); err != nil {
		return e, err
	}
	if layer4.proxyRestarts, err = restarts(proxyPods); err != nil {
		return e, err
	}
	if layer4.controllerRestart, err = restarts(controllerPods); err != nil {
		return e, err
	}
	if layer4.controllerLogs, err = kubectlOut("-n", gatewayNamespace, "logs", "deployment/node-lb-controller"); err != nil {
		return e, err
	}

	if err := installGatewayAPI(); err != nil {
		return e, err
	}
	if err := poll(installTimeout, "the controller to create GatewayClass node-lb", func() (bool, string) {
		controller, err := kubectlOut("get", "gatewayclass", "node-lb", "-o", "jsonpath={.spec.controllerName}")
		layer4.classController = controller
		return err == nil && controller != "", fmt.Sprint(controller, err)
	}); err != nil {
		return e, err
	}
	if err := rollout("daemonset/node-lb-proxy"); err != nil {
		return e, err
	}
	layer4.restartsAfterCRDs, err = restarts(controllerPods)
	return e, err
}

func installPrevious(e clusterEnv, version string) error {
	image := "ghcr.io/dvjn/node-lb:" + strings.TrimPrefix(version, "v")
	if err := stream("docker", "pull", "--platform", "linux/amd64", image); err != nil {
		return err
	}
	if err := loadImageArchive(image, func(archive string) error {
		return stream("docker", "save", "--platform", "linux/amd64", image, "-o", archive)
	}); err != nil {
		return err
	}
	for _, name := range []string{"node-lb.yaml", "proxy.yaml"} {
		manifest, err := fetchRelease(version, name)
		if err != nil {
			return err
		}
		if err := applyManifest(strings.ReplaceAll(manifest, manifestImage, image)); err != nil {
			return err
		}
	}
	for _, workload := range []string{"deployment/node-lb-controller", "daemonset/node-lb-agent", "daemonset/node-lb-proxy"} {
		if err := rollout(workload); err != nil {
			return err
		}
	}

	for _, manifest := range []string{
		deploymentManifest("up-web", ""),
		clusterIPServiceManifest("up-web"),
		gatewayManifest("up", "default", listenerSpec{name: "http", protocol: "HTTP", port: 80}),
		routeManifest("up", "up", "up.e2e.test", backendRule("up-web")),
	} {
		if err := applyManifest(manifest); err != nil {
			return err
		}
	}
	if _, err := kubectlOut("scale", "deployment", "up-web", "--replicas=2"); err != nil {
		return err
	}
	if _, err := kubectlOut("rollout", "status", "deployment/up-web", "--timeout="+rolloutTimeout); err != nil {
		return err
	}
	if err := poll(statusTimeout, "Gateway up to be programmed and answer", func() (bool, string) {
		programmed, _ := gatewayField("up", `{.status.conditions[?(@.type=="Programmed")].status}`)
		got, err := upGet(newGatewayClient(), e)
		return programmed == "True" && err == nil && got.code == 200, fmt.Sprintf("programmed %q: %d %v", programmed, got.code, err)
	}); err != nil {
		return err
	}
	var err error
	upgrade.before, err = snapshotUpgradeGroup()
	return err
}

func upgradeToCurrent(e clusterEnv) error {
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		probe(e, stop)
	}()
	err := applyCurrent()
	if err == nil {
		err = poll(installTimeout, "the 0.2.0 proxy lease and Role to be retired", func() (bool, string) {
			out, err := kubectlOut("-n", gatewayNamespace, "get", "lease/"+retiredLease, "role/"+retiredName, "rolebinding/"+retiredName,
				"--ignore-not-found", "-o", "name")
			upgrade.leftovers, upgrade.leftoversChecked = out, err == nil
			return err == nil && out == "", out
		})
	}
	if err == nil {
		time.Sleep(settleDuration)
	}
	close(stop)
	wg.Wait()
	if err != nil {
		return err
	}
	if upgrade.after, err = snapshotUpgradeGroup(); err != nil {
		return err
	}

	for _, args := range [][]string{
		{"delete", "httproute", "up", "--wait=true"},
		{"delete", "gateway", "up", "--wait=true"},
		{"delete", "service,deployment", "up-web", "--wait=true"},
	} {
		if _, err := kubectlOut(args...); err != nil {
			return err
		}
	}
	return poll(gcTimeout, "the upgrade's group Service to go", func() (bool, string) {
		out, err := kubectlOut("-n", gatewayNamespace, "get", "services", "-l", groupServices, "-o", "name")
		return err == nil && out == "", out
	})
}

func applyCurrent() error {
	if err := applyFile("node-lb.yaml"); err != nil {
		return err
	}
	for _, workload := range []string{"deployment/node-lb-controller", "daemonset/node-lb-agent", "daemonset/node-lb-proxy"} {
		if err := rollout(workload); err != nil {
			return err
		}
	}
	return nil
}

// probe sends one request on a new connection every 200ms until stop and
// records every failure.
func probe(e clusterEnv, stop <-chan struct{}) {
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
		got, err := upGet(client, e)
		upgrade.probes++
		switch {
		case err != nil:
			upgrade.failures = append(upgrade.failures, probeFailure{time.Now(), err.Error()})
		case got.code != 200 || !strings.HasPrefix(got.body, "up-web-"):
			upgrade.failures = append(upgrade.failures, probeFailure{time.Now(), fmt.Sprintf("%d %q", got.code, got.body)})
		}
	}
}

func upGet(client *http.Client, e clusterEnv) (response, error) {
	return gatewayGet(client, "http://"+e.defaultIP+"/hostname", "up.e2e.test")
}

func snapshotUpgradeGroup() (groupSnapshot, error) {
	var s groupSnapshot
	out, err := kubectlOut("-n", gatewayNamespace, "get", "services", "-l", groupServices+",node-lb.dvjn.dev/group=default", "-o", "json")
	if err != nil {
		return s, err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				UID         string            `json:"uid"`
				Generation  int64             `json:"generation"`
				Labels      map[string]string `json:"labels"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
			Spec struct {
				Ports json.RawMessage `json:"ports"`
			} `json:"spec"`
			Status struct {
				LoadBalancer struct {
					Ingress []struct {
						IP string `json:"ip"`
					} `json:"ingress"`
				} `json:"loadBalancer"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return s, err
	}
	if len(list.Items) != 1 {
		return s, fmt.Errorf("found %d default group Services, want 1", len(list.Items))
	}
	item := list.Items[0]
	labels, _ := json.Marshal(item.Metadata.Labels)
	annotations, _ := json.Marshal(item.Metadata.Annotations)
	s.UID, s.Generation = item.Metadata.UID, strconv.FormatInt(item.Metadata.Generation, 10)
	s.Labels, s.Annotations, s.Ports = string(labels), string(annotations), string(item.Spec.Ports)
	for _, ingress := range item.Status.LoadBalancer.Ingress {
		s.IP += ingress.IP
	}
	if s.GatewayAccepted, err = gatewayField("up", `{.status.conditions[?(@.type=="Accepted")].lastTransitionTime}`); err != nil {
		return s, err
	}
	if s.GatewayProgrammed, err = gatewayField("up", `{.status.conditions[?(@.type=="Programmed")].lastTransitionTime}`); err != nil {
		return s, err
	}
	s.RouteAccepted, err = kubectlOut("get", "httproute", "up", "-o",
		`jsonpath={.status.parents[0].conditions[?(@.type=="Accepted")].lastTransitionTime}`)
	return s, err
}

func fetchRelease(version, name string) (string, error) {
	url := fmt.Sprintf(releaseManifests, version, name)
	var lastErr error
	for range 2 {
		resp, err := http.Get(url)
		if err != nil {
			lastErr = err
			continue
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err == nil && resp.StatusCode == http.StatusOK {
			return string(body), nil
		}
		lastErr = fmt.Errorf("GET %s: %d %v", url, resp.StatusCode, err)
	}
	return "", lastErr
}

func applyFile(name string) error {
	manifest, err := renderManifest(name)
	if err != nil {
		return err
	}
	defer os.Remove(manifest)
	return stream("kubectl", "apply", "-f", manifest)
}

func rollout(workload string) error {
	return stream("kubectl", "-n", gatewayNamespace, "rollout", "status", workload, "--timeout="+rolloutTimeout)
}

func podField(selector, jsonpath string) ([]string, error) {
	out, err := kubectlOut("-n", gatewayNamespace, "get", "pods", "-l", selector, "-o", "jsonpath="+jsonpath)
	return strings.Fields(out), err
}

func restarts(selector string) (int, error) {
	counts, err := podField(selector, "{.items[*].status.containerStatuses[*].restartCount}")
	total := 0
	for _, count := range counts {
		n, _ := strconv.Atoi(count)
		total += n
	}
	return total, err
}

func TestLayer4WithoutGatewayAPI(t *testing.T) {
	if len(layer4.proxyReady) != 2 || slices.Contains(layer4.proxyReady, "True") {
		t.Errorf("proxy Ready without the CRDs = %v, want two pods, neither ready", layer4.proxyReady)
	}
	if layer4.proxyRestarts != 0 {
		t.Errorf("proxy containers restarted %d times without the CRDs", layer4.proxyRestarts)
	}
	if layer4.controllerRestart != 0 || !strings.Contains(layer4.controllerLogs, "layer 7 is off") {
		t.Errorf("controller restarted %d times without the CRDs; logs:\n%s", layer4.controllerRestart, layer4.controllerLogs)
	}
	if layer4.l4Ingress != env.defaultIP {
		t.Errorf("a layer 4 Service got %q without the CRDs, want %s", layer4.l4Ingress, env.defaultIP)
	}
	if layer4.restartsAfterCRDs < 1 {
		t.Error("the controller turned layer 7 on without restarting")
	}
	if layer4.classController != "node-lb.dvjn.dev/gateway" {
		t.Errorf("GatewayClass node-lb names controller %q", layer4.classController)
	}
}

func TestUpgradeFromPreviousRelease(t *testing.T) {
	if upgrade == nil {
		t.Skip("E2E_UPGRADE_FROM is empty")
	}
	t.Logf("upgraded from %s with %d probes", upgrade.from, upgrade.probes)
	if upgrade.probes == 0 {
		t.Error("no request probed the upgrade")
	}
	for _, failure := range upgrade.failures {
		t.Errorf("request failed at %s: %s", failure.at.Format(time.RFC3339Nano), failure.err)
	}
	if upgrade.before != upgrade.after {
		t.Errorf("the group Service or status moved during the upgrade:\nbefore %+v\nafter  %+v", upgrade.before, upgrade.after)
	}
	if !upgrade.leftoversChecked || upgrade.leftovers != "" {
		t.Errorf("0.2.0 leftovers remain: %q", upgrade.leftovers)
	}
}

// selfReviews are what every authenticated user may create.
var selfReviews = []string{"selfsubjectaccessreviews", "selfsubjectrulesreviews", "selfsubjectreviews"}

func TestProxyIsReadOnly(t *testing.T) {
	const account = "system:serviceaccount:node-lb-system:node-lb-proxy"
	for _, namespace := range []string{gatewayNamespace, "default"} {
		out := kubectl(t, "auth", "can-i", "--list", "--as="+account, "-n", namespace)
		for _, line := range strings.Split(out, "\n")[1:] {
			resource := strings.Fields(line + " -")[0]
			if slices.ContainsFunc(selfReviews, func(r string) bool { return strings.HasPrefix(resource, r+".") }) {
				continue
			}
			verbs := line[strings.LastIndex(line, "[")+1 : strings.LastIndex(line, "]")]
			for _, verb := range strings.Fields(verbs) {
				if verb != "get" && verb != "list" && verb != "watch" {
					t.Errorf("in %s the proxy may %s: %s", namespace, verb, line)
				}
			}
		}
	}

	for _, check := range [][]string{
		{"create", "services"},
		{"update", "gateways.gateway.networking.k8s.io", "--subresource=status"},
		{"update", "httproutes.gateway.networking.k8s.io", "--subresource=status"},
		{"create", "leases.coordination.k8s.io"},
		{"create", "events"},
	} {
		args := append([]string{"auth", "can-i", "--as=" + account, "-n", gatewayNamespace}, check...)
		if out, _ := exec.Command("kubectl", args...).Output(); strings.TrimSpace(string(out)) != "no" {
			t.Errorf("can-i %v = %q, want no", check, out)
		}
	}

	holders := kubectl(t, "-n", gatewayNamespace, "get", "leases", "-o", "jsonpath={.items[*].spec.holderIdentity}")
	if strings.Contains(holders, "node-lb-proxy") {
		t.Errorf("a proxy pod holds a lease: %s", holders)
	}
	logs := kubectl(t, "-n", gatewayNamespace, "logs", "-l", proxyPods, "--all-containers", "--tail=-1", "--prefix")
	if strings.Contains(strings.ToLower(logs), "forbidden") {
		t.Errorf("the proxy was refused an API call:\n%s", logs)
	}
}
