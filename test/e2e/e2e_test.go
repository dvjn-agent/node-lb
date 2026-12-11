//go:build e2e

// Package e2e validates the project against a kind cluster.
package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	agnhostImage = "registry.k8s.io/e2e-test-images/agnhost:2.53"

	statusTimeout  = 2 * time.Minute
	gcTimeout      = 90 * time.Second
	settleDuration = 10 * time.Second
)

type clusterEnv struct {
	defaultNode  string
	defaultIP    string
	internalNode string
	internalIP   string
}

var (
	envOnce sync.Once
	env     clusterEnv
	envErr  error
)

func setupEnv(t *testing.T) clusterEnv {
	t.Helper()
	envOnce.Do(func() { env, envErr = prepareNodes() })
	if envErr != nil {
		t.Fatalf("cluster setup: %v", envErr)
	}
	return env
}

// prepareNodes finds the two nodes and gives each one group address.
func prepareNodes() (clusterEnv, error) {
	var e clusterEnv
	nodes, err := kubectlOut("get", "nodes", "-o", "jsonpath={.items[*].metadata.name}")
	if err != nil {
		return e, err
	}
	for _, node := range strings.Fields(nodes) {
		ip, err := nodeInternalIPv4(node)
		if err != nil {
			return e, err
		}
		if strings.HasSuffix(node, "-control-plane") {
			e.defaultNode, e.defaultIP = node, ip
		} else {
			e.internalNode, e.internalIP = node, ip
		}
	}
	if e.defaultNode == "" || e.internalNode == "" {
		return e, fmt.Errorf("expected a control-plane and a worker node, got: %s", nodes)
	}
	if _, err := kubectlOut("annotate", "node", e.defaultNode, "--overwrite",
		"node-lb.dvjn.dev/group.default="+e.defaultIP); err != nil {
		return e, err
	}
	if _, err := kubectlOut("annotate", "node", e.internalNode, "--overwrite",
		"node-lb.dvjn.dev/group.internal="+e.internalIP); err != nil {
		return e, err
	}
	return e, nil
}

func nodeInternalIPv4(node string) (string, error) {
	out, err := kubectlOut("get", "node", node, "-o",
		`jsonpath={.status.addresses[?(@.type=="InternalIP")].address}`)
	if err != nil {
		return "", err
	}
	for _, addr := range strings.Fields(out) {
		if ip := net.ParseIP(addr); ip != nil && ip.To4() != nil {
			return addr, nil
		}
	}
	return "", fmt.Errorf("node %s has no IPv4 InternalIP in status.addresses: %q", node, out)
}

func kubectlOut(args ...string) (string, error) {
	return output("kubectl", args...)
}

func kubectl(t *testing.T, args ...string) string {
	t.Helper()
	out, err := kubectlOut(args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func kubectlApply(t *testing.T, manifest string) {
	t.Helper()
	if err := applyManifest(manifest); err != nil {
		t.Fatal(err)
	}
}

func applyManifest(manifest string) error {
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("kubectl apply: %v\n%s\nmanifest:\n%s", err, out, manifest)
	}
	return nil
}

func dockerExec(node string, args ...string) (string, error) {
	return output("docker", append([]string{"exec", node}, args...)...)
}

func waitFor(t *testing.T, timeout time.Duration, what string, check func() (bool, string)) {
	t.Helper()
	if err := poll(timeout, what, check); err != nil {
		t.Fatal(err)
	}
}

func poll(timeout time.Duration, what string, check func() (bool, string)) error {
	deadline := time.Now().Add(timeout)
	var detail string
	for time.Now().Before(deadline) {
		var ok bool
		if ok, detail = check(); ok {
			return nil
		}
		time.Sleep(2 * time.Second)
	}
	return fmt.Errorf("timed out after %s waiting for %s; last state: %s", timeout, what, detail)
}

func deploymentManifest(name, node string) string {
	nodeSelector := ""
	if node != "" {
		nodeSelector = fmt.Sprintf("      nodeSelector:\n        kubernetes.io/hostname: %s\n", node)
	}
	return fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: %[1]s
spec:
  replicas: 1
  selector:
    matchLabels:
      app: %[1]s
  template:
    metadata:
      labels:
        app: %[1]s
    spec:
      # The control-plane node keeps its NoSchedule taint on multi-node
      # kind clusters, and one test pins a backend there.
      tolerations:
        - key: node-role.kubernetes.io/control-plane
          operator: Exists
          effect: NoSchedule
%[2]s      containers:
        - name: netexec
          image: %[3]s
          args: ["netexec", "--http-port=80"]
          ports:
            - containerPort: 80
`, name, nodeSelector, agnhostImage)
}

func serviceManifest(name, app, group, trafficPolicy string) string {
	return classedServiceManifest(name, app, group, trafficPolicy, "")
}

func classedServiceManifest(name, app, group, trafficPolicy, class string) string {
	labels := ""
	if group != "" {
		labels = fmt.Sprintf("  labels:\n    node-lb.dvjn.dev/group: %s\n", group)
	}
	loadBalancerClass := ""
	if class != "" {
		loadBalancerClass = fmt.Sprintf("  loadBalancerClass: %s\n", class)
	}
	return fmt.Sprintf(`apiVersion: v1
kind: Service
metadata:
  name: %[1]s
%[2]sspec:
  type: LoadBalancer
%[5]s  externalTrafficPolicy: %[3]s
  selector:
    app: %[4]s
  ports:
    - port: 80
      targetPort: 80
      protocol: TCP
`, name, labels, trafficPolicy, app, loadBalancerClass)
}

// cleanup waits for rule collection to isolate subsequent tests.
func cleanup(t *testing.T, e clusterEnv, services, deployments []string) {
	t.Helper()
	for _, service := range services {
		kubectl(t, "delete", "service", service, "--ignore-not-found", "--wait=true")
	}
	for _, deployment := range deployments {
		kubectl(t, "delete", "deployment", deployment, "--ignore-not-found", "--wait=true")
	}
	for _, node := range []string{e.defaultNode, e.internalNode} {
		node := node
		waitFor(t, gcTimeout, "node-lb- tables to be garbage-collected on "+node, func() (bool, string) {
			tables, err := listLBTables(node)
			if err != nil {
				return false, err.Error()
			}
			return len(tables) == 0, fmt.Sprintf("remaining tables: %v", tables)
		})
	}
}

func listLBTables(node string) ([]string, error) {
	out, err := dockerExec(node, "nft", "list", "tables", "inet")
	if err != nil {
		return nil, err
	}
	var tables []string
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "table" && strings.HasPrefix(fields[2], "node-lb-") {
			tables = append(tables, fields[2])
		}
	}
	return tables, nil
}

func findServiceTable(node, namespacedName string) (string, error) {
	tables, err := listLBTables(node)
	if err != nil {
		return "", err
	}
	for _, table := range tables {
		ruleset, err := dockerExec(node, "nft", "list", "table", "inet", table)
		if err != nil {
			return "", err
		}
		if strings.Contains(ruleset, fmt.Sprintf("comment %q", namespacedName)) {
			return ruleset, nil
		}
	}
	return "", fmt.Errorf("no node-lb- table with comment %q on %s (tables: %v)", namespacedName, node, tables)
}

func serviceIngressIPs(name string) (string, error) {
	return kubectlOut("get", "service", name, "-o",
		"jsonpath={.status.loadBalancer.ingress[*].ip}")
}

func waitForIngress(t *testing.T, service, want string) {
	t.Helper()
	waitFor(t, statusTimeout, fmt.Sprintf("service %s ingress to equal %s", service, want), func() (bool, string) {
		got, err := serviceIngressIPs(service)
		if err != nil {
			return false, err.Error()
		}
		return got == want, fmt.Sprintf("ingress %q", got)
	})
}

func waitForRollout(t *testing.T, deployment string) {
	t.Helper()
	kubectl(t, "rollout", "status", "deployment/"+deployment, "--timeout=180s")
}

// Host traffic crosses the prerouting hook; node-local traffic would not.
func httpGetBody(url string) (int, string, error) {
	client := http.Client{Timeout: 5 * time.Second}
	response, err := client.Get(url)
	if err != nil {
		return 0, "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return 0, "", err
	}
	return response.StatusCode, string(body), nil
}

func waitForHTTPMarker(t *testing.T, url, marker string) {
	t.Helper()
	waitFor(t, statusTimeout, fmt.Sprintf("%s to answer with %q", url, marker), func() (bool, string) {
		code, body, err := httpGetBody(url)
		if err != nil {
			return false, err.Error()
		}
		return code == 200 && strings.HasPrefix(body, marker),
			fmt.Sprintf("code %d body %q", code, body)
	})
}

func podIPs(t *testing.T, app string) []string {
	t.Helper()
	out := kubectl(t, "get", "pods", "-l", "app="+app, "-o", "jsonpath={.items[*].status.podIP}")
	return strings.Fields(out)
}

func TestStatusAndRules(t *testing.T) {
	e := setupEnv(t)
	defer cleanup(t, e, []string{"sr-web"}, []string{"sr-web"})

	kubectlApply(t, deploymentManifest("sr-web", ""))
	kubectlApply(t, serviceManifest("sr-web", "sr-web", "", "Cluster"))
	waitForRollout(t, "sr-web")
	waitForIngress(t, "sr-web", e.defaultIP)

	waitFor(t, statusTimeout, "dnat rule on "+e.defaultNode, func() (bool, string) {
		ruleset, err := findServiceTable(e.defaultNode, "default/sr-web")
		if err != nil {
			return false, err.Error()
		}
		wantMatch := fmt.Sprintf("ip daddr %s tcp dport 80", e.defaultIP)
		return strings.Contains(ruleset, wantMatch) && strings.Contains(ruleset, "dnat"),
			ruleset
	})

	ipMode := kubectl(t, "get", "service", "sr-web", "-o", "jsonpath={.status.loadBalancer.ingress[*].ipMode}")
	if ipMode != "Proxy" {
		t.Errorf("ingress ipMode = %q, want Proxy so kube-proxy leaves the address to node-lb", ipMode)
	}

	waitForHTTPMarker(t, "http://"+e.defaultIP+":80/hostname", "sr-web-")
}

func TestSamePortDifferentGroups(t *testing.T) {
	e := setupEnv(t)
	services := []string{"sp-public", "sp-internal"}
	defer cleanup(t, e, services, services)

	kubectlApply(t, deploymentManifest("sp-public", ""))
	kubectlApply(t, deploymentManifest("sp-internal", ""))
	kubectlApply(t, serviceManifest("sp-public", "sp-public", "", "Cluster"))
	kubectlApply(t, serviceManifest("sp-internal", "sp-internal", "internal", "Cluster"))
	waitForRollout(t, "sp-public")
	waitForRollout(t, "sp-internal")

	waitForIngress(t, "sp-public", e.defaultIP)
	waitForIngress(t, "sp-internal", e.internalIP)

	waitForHTTPMarker(t, "http://"+e.defaultIP+":80/hostname", "sp-public-")
	waitForHTTPMarker(t, "http://"+e.internalIP+":80/hostname", "sp-internal-")

	assertTableBackends(t, e.defaultNode, "default/sp-public", podIPs(t, "sp-public"), podIPs(t, "sp-internal"))
	assertTableBackends(t, e.internalNode, "default/sp-internal", podIPs(t, "sp-internal"), podIPs(t, "sp-public"))
}

func assertTableBackends(t *testing.T, node, namespacedName string, wantIPs, forbiddenIPs []string) {
	t.Helper()
	var ruleset string
	waitFor(t, statusTimeout, fmt.Sprintf("table for %s on %s to carry backends %v", namespacedName, node, wantIPs), func() (bool, string) {
		var err error
		ruleset, err = findServiceTable(node, namespacedName)
		if err != nil {
			return false, err.Error()
		}
		for _, ip := range wantIPs {
			if !strings.Contains(ruleset, ip) {
				return false, ruleset
			}
		}
		return true, ruleset
	})
	for _, ip := range forbiddenIPs {
		if strings.Contains(ruleset, ip) {
			t.Errorf("table for %s on %s wrongly contains foreign pod IP %s:\n%s", namespacedName, node, ip, ruleset)
		}
	}
}

func TestLocalTrafficPolicy(t *testing.T) {
	e := setupEnv(t)
	services := []string{"lp-public", "lp-internal"}
	defer cleanup(t, e, services, services)

	kubectlApply(t, deploymentManifest("lp-public", e.defaultNode))
	kubectlApply(t, deploymentManifest("lp-internal", e.internalNode))
	kubectlApply(t, serviceManifest("lp-public", "lp-public", "", "Local"))
	kubectlApply(t, serviceManifest("lp-internal", "lp-internal", "internal", "Local"))
	waitForRollout(t, "lp-public")
	waitForRollout(t, "lp-internal")

	waitForIngress(t, "lp-public", e.defaultIP)
	waitForIngress(t, "lp-internal", e.internalIP)

	waitForHTTPMarker(t, "http://"+e.defaultIP+":80/hostname", "lp-public-")
	waitForHTTPMarker(t, "http://"+e.internalIP+":80/hostname", "lp-internal-")

	ruleset, err := findServiceTable(e.defaultNode, "default/lp-public")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(ruleset, "masquerade") {
		t.Errorf("Local-policy table wrongly contains a masquerade rule:\n%s", ruleset)
	}
}

func TestConflict(t *testing.T) {
	e := setupEnv(t)
	defer cleanup(t, e, []string{"web-first", "web-second"}, []string{"web-first"})

	kubectlApply(t, deploymentManifest("web-first", ""))
	kubectlApply(t, serviceManifest("web-first", "web-first", "", "Cluster"))
	waitForRollout(t, "web-first")
	waitForIngress(t, "web-first", e.defaultIP)

	kubectlApply(t, serviceManifest("web-second", "web-first", "", "Cluster"))

	waitFor(t, statusTimeout, "AddressConflict event on web-second", func() (bool, string) {
		events, err := kubectlOut("get", "events",
			"--field-selector", "involvedObject.name=web-second,reason=AddressConflict",
			"-o", "name")
		if err != nil {
			return false, err.Error()
		}
		return events != "", "no AddressConflict event yet"
	})

	if got := kubectl(t, "get", "service", "web-second", "-o",
		"jsonpath={.status.loadBalancer.ingress[*].ip}"); got != "" {
		t.Errorf("conflicting service web-second has ingress %q, want empty", got)
	}
}

func TestInertness(t *testing.T) {
	e := setupEnv(t)
	defer cleanup(t, e, []string{"web-inert"}, []string{"web-inert"})

	kubectlApply(t, deploymentManifest("web-inert", ""))
	kubectlApply(t, serviceManifest("web-inert", "web-inert", "nonexistent", "Cluster"))
	waitForRollout(t, "web-inert")

	time.Sleep(settleDuration)
	if got := kubectl(t, "get", "service", "web-inert", "-o",
		"jsonpath={.status.loadBalancer.ingress[*].ip}"); got != "" {
		t.Fatalf("service in nonexistent group has ingress %q, want empty", got)
	}

	const foreignIP = "192.0.2.99"
	kubectl(t, "patch", "service", "web-inert", "--subresource=status", "--type=merge",
		"-p", fmt.Sprintf(`{"status":{"loadBalancer":{"ingress":[{"ip":"%s"}]}}}`, foreignIP))
	kubectl(t, "label", "service", "web-inert", "e2e-poke=true", "--overwrite")

	time.Sleep(settleDuration)
	if got := kubectl(t, "get", "service", "web-inert", "-o",
		"jsonpath={.status.loadBalancer.ingress[*].ip}"); got != foreignIP {
		t.Errorf("foreign status was modified: got %q, want %q", got, foreignIP)
	}
}

func TestForeignStatusOnAnnotatedAddress(t *testing.T) {
	e := setupEnv(t)
	defer cleanup(t, e, []string{"fs-web"}, []string{"fs-web"})

	kubectlApply(t, deploymentManifest("fs-web", ""))
	kubectlApply(t, serviceManifest("fs-web", "fs-web", "nonexistent", "Cluster"))
	waitForRollout(t, "fs-web")

	kubectl(t, "patch", "service", "fs-web", "--subresource=status", "--type=merge",
		"-p", fmt.Sprintf(`{"status":{"loadBalancer":{"ingress":[{"ip":"%s"}]}}}`, e.defaultIP))
	kubectl(t, "label", "service", "fs-web", "e2e-poke=true", "--overwrite")

	time.Sleep(settleDuration)

	if got := kubectl(t, "get", "service", "fs-web", "-o",
		"jsonpath={.status.loadBalancer.ingress[*].ip}"); got != e.defaultIP {
		t.Errorf("foreign status on an annotated address was modified: got %q, want %q", got, e.defaultIP)
	}
	if got := kubectl(t, "get", "service", "fs-web", "-o",
		"jsonpath={.metadata.annotations['node-lb\\.dvjn\\.dev/bound']}"); got != "" {
		t.Errorf("a Service we never bound gained bound annotation %q", got)
	}
	if _, err := findServiceTable(e.defaultNode, "default/fs-web"); err == nil {
		t.Error("a Service we do not own was programmed into nftables")
	}
}

func TestServiceLeavingLoadBalancer(t *testing.T) {
	e := setupEnv(t)
	defer cleanup(t, e, []string{"lv-web"}, []string{"lv-web"})

	kubectlApply(t, deploymentManifest("lv-web", ""))
	kubectlApply(t, serviceManifest("lv-web", "lv-web", "", "Cluster"))
	waitForRollout(t, "lv-web")
	waitForIngress(t, "lv-web", e.defaultIP)
	waitFor(t, statusTimeout, "table for default/lv-web on "+e.defaultNode, func() (bool, string) {
		ruleset, err := findServiceTable(e.defaultNode, "default/lv-web")
		if err != nil {
			return false, err.Error()
		}
		return strings.Contains(ruleset, "dnat"), ruleset
	})

	kubectl(t, "patch", "service", "lv-web", "--type=merge",
		"-p", `{"spec":{"type":"ClusterIP"}}`)

	waitFor(t, gcTimeout, "default/lv-web rules to be removed from "+e.defaultNode, func() (bool, string) {
		ruleset, err := findServiceTable(e.defaultNode, "default/lv-web")
		if err != nil {
			return true, ""
		}
		return false, ruleset
	})
	waitFor(t, statusTimeout, "default/lv-web to be released", func() (bool, string) {
		ingress, err := serviceIngressIPs("lv-web")
		if err != nil {
			return false, err.Error()
		}
		bound, err := kubectlOut("get", "service", "lv-web", "-o",
			"jsonpath={.metadata.annotations['node-lb\\.dvjn\\.dev/bound']}")
		if err != nil {
			return false, err.Error()
		}
		return ingress == "" && bound == "", fmt.Sprintf("ingress %q bound %q", ingress, bound)
	})
}

func TestForeignLoadBalancerClassIsIgnored(t *testing.T) {
	e := setupEnv(t)
	defer cleanup(t, e, []string{"fc-web"}, []string{"fc-web"})

	kubectlApply(t, deploymentManifest("fc-web", ""))
	kubectlApply(t, classedServiceManifest("fc-web", "fc-web", "", "Cluster", "other.example/lb"))
	waitForRollout(t, "fc-web")

	time.Sleep(settleDuration)

	if got := kubectl(t, "get", "service", "fc-web", "-o",
		"jsonpath={.status.loadBalancer.ingress[*].ip}"); got != "" {
		t.Errorf("service of a foreign class has ingress %q, want empty", got)
	}
	if got := kubectl(t, "get", "service", "fc-web", "-o",
		"jsonpath={.metadata.annotations['node-lb\\.dvjn\\.dev/bound']}"); got != "" {
		t.Errorf("service of a foreign class gained bound annotation %q", got)
	}
	if _, err := findServiceTable(e.defaultNode, "default/fc-web"); err == nil {
		t.Error("a service of a foreign class was programmed into nftables")
	}
}

func TestStagedUninstall(t *testing.T) {
	e := setupEnv(t)
	// Restore shared state after test-specific cleanup.
	defer restoreDefaultGroup(t, e)
	defer cleanup(t, e, []string{"un-web"}, []string{"un-web"})

	kubectlApply(t, deploymentManifest("un-web", ""))
	kubectlApply(t, serviceManifest("un-web", "un-web", "", "Cluster"))
	waitForRollout(t, "un-web")
	waitForIngress(t, "un-web", e.defaultIP)
	waitFor(t, statusTimeout, "table for default/un-web on "+e.defaultNode, func() (bool, string) {
		ruleset, err := findServiceTable(e.defaultNode, "default/un-web")
		if err != nil {
			return false, err.Error()
		}
		return strings.Contains(ruleset, "dnat"), ruleset
	})

	kubectl(t, "annotate", "node", e.defaultNode, "node-lb.dvjn.dev/group.default-")

	waitFor(t, statusTimeout, "default/un-web to be withdrawn from status", func() (bool, string) {
		ingress, err := serviceIngressIPs("un-web")
		if err != nil {
			return false, err.Error()
		}
		bound, err := kubectlOut("get", "service", "un-web", "-o",
			"jsonpath={.metadata.annotations['node-lb\\.dvjn\\.dev/bound']}")
		if err != nil {
			return false, err.Error()
		}
		return ingress == "" && bound == "", fmt.Sprintf("ingress %q bound %q", ingress, bound)
	})

	waitFor(t, gcTimeout, "node-lb- tables to be collected on "+e.defaultNode, func() (bool, string) {
		tables, err := listLBTables(e.defaultNode)
		if err != nil {
			return false, err.Error()
		}
		return len(tables) == 0, fmt.Sprintf("remaining tables: %v", tables)
	})

	if got := kubectl(t, "get", "deployment", "un-web", "-o",
		"jsonpath={.status.readyReplicas}"); got != "1" {
		t.Errorf("backend workload readyReplicas is %q during uninstall, want %q", got, "1")
	}
}

func restoreDefaultGroup(t *testing.T, e clusterEnv) {
	t.Helper()
	kubectl(t, "annotate", "node", e.defaultNode, "--overwrite",
		"node-lb.dvjn.dev/group.default="+e.defaultIP)
}

func TestLoadBalancerClassMode(t *testing.T) {
	e := setupEnv(t)
	const class = "node-lb.dvjn.dev/e2e"

	// Restore shared mode after test-specific cleanup.
	original := captureWorkloadArgs(t)
	defer restoreWorkloadArgs(t, original)
	defer cleanup(t, e, []string{"cm-classed", "cm-classless"}, []string{"cm-web"})

	setWorkloadClass(t, original, class)

	kubectlApply(t, deploymentManifest("cm-web", ""))
	waitForRollout(t, "cm-web")

	kubectlApply(t, classedServiceManifest("cm-classed", "cm-web", "", "Cluster", class))
	waitForIngress(t, "cm-classed", e.defaultIP)
	waitFor(t, statusTimeout, "bound annotation on cm-classed", func() (bool, string) {
		bound, err := kubectlOut("get", "service", "cm-classed", "-o",
			"jsonpath={.metadata.annotations['node-lb\\.dvjn\\.dev/bound']}")
		if err != nil {
			return false, err.Error()
		}
		return bound != "", fmt.Sprintf("bound %q", bound)
	})
	waitFor(t, statusTimeout, "table for default/cm-classed on "+e.defaultNode, func() (bool, string) {
		ruleset, err := findServiceTable(e.defaultNode, "default/cm-classed")
		if err != nil {
			return false, err.Error()
		}
		return strings.Contains(ruleset, "dnat"), ruleset
	})

	kubectlApply(t, serviceManifest("cm-classless", "cm-web", "internal", "Cluster"))
	time.Sleep(settleDuration)

	if got := kubectl(t, "get", "service", "cm-classless", "-o",
		"jsonpath={.status.loadBalancer.ingress[*].ip}"); got != "" {
		t.Errorf("classless service in class mode has ingress %q, want empty", got)
	}
	if got := kubectl(t, "get", "service", "cm-classless", "-o",
		"jsonpath={.metadata.annotations['node-lb\\.dvjn\\.dev/bound']}"); got != "" {
		t.Errorf("classless service in class mode gained bound annotation %q", got)
	}
	if _, err := findServiceTable(e.internalNode, "default/cm-classless"); err == nil {
		t.Error("a classless service was programmed into nftables in class mode")
	}
}

var classModeWorkloads = []string{"deployment/node-lb-controller", "daemonset/node-lb-forwarder"}

func captureWorkloadArgs(t *testing.T) map[string]string {
	t.Helper()
	captured := map[string]string{}
	for _, workload := range classModeWorkloads {
		captured[workload] = kubectl(t, "-n", "node-lb-system", "get", workload,
			"-o", "jsonpath={.spec.template.spec.containers[0].args}")
	}
	return captured
}

// setWorkloadClass adds the class to each workload's own args, so flags the
// manifest sets stay.
func setWorkloadClass(t *testing.T, captured map[string]string, class string) {
	t.Helper()
	for _, workload := range classModeWorkloads {
		var args []string
		if captured[workload] != "" {
			if err := json.Unmarshal([]byte(captured[workload]), &args); err != nil {
				t.Fatalf("args of %s: %v", workload, err)
			}
		}
		value, err := json.Marshal(append(args, "-loadbalancer-class", class))
		if err != nil {
			t.Fatal(err)
		}
		patch := fmt.Sprintf(`[{"op":"add","path":"/spec/template/spec/containers/0/args","value":%s}]`, value)
		kubectl(t, "-n", "node-lb-system", "patch", workload, "--type=json", "-p", patch)
	}
	waitForWorkloadRollouts(t)
}

func restoreWorkloadArgs(t *testing.T, captured map[string]string) {
	t.Helper()
	for _, workload := range classModeWorkloads {
		const path = "/spec/template/spec/containers/0/args"
		patch := fmt.Sprintf(`[{"op":"remove","path":"%s"}]`, path)
		if args := captured[workload]; args != "" {
			patch = fmt.Sprintf(`[{"op":"add","path":"%s","value":%s}]`, path, args)
		}
		kubectl(t, "-n", "node-lb-system", "patch", workload, "--type=json", "-p", patch)
	}
	waitForWorkloadRollouts(t)
}

func waitForWorkloadRollouts(t *testing.T) {
	t.Helper()
	for _, workload := range classModeWorkloads {
		kubectl(t, "-n", "node-lb-system", "rollout", "status", workload,
			"--timeout="+rolloutTimeout)
	}
}
