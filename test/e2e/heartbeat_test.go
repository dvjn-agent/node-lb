//go:build e2e

package e2e

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const (
	forwarderPods   = "app.kubernetes.io/name=node-lb-forwarder"
	forwarderLeases = "app.kubernetes.io/managed-by=node-lb-forwarder"

	// Mirror internal/domain: a Lease is stale 30s after its last renewal,
	// and a missing one only 2m after the controller started.
	leaseStaleAfter = 30 * time.Second
	leaseGrace      = 2 * time.Minute

	// withdrawBound allows a renewal interval and reconcile and poll latency
	// on top of the staleness threshold.
	withdrawBound = leaseStaleAfter + 20*time.Second
	notReporting  = "forwarder not reporting"
)

// leaseState is when every node first had a fresh forwarder Lease.
type leaseState struct {
	took   time.Duration
	detail string
}

// installWithdrawals are the withdrawals for a forwarder not reporting that
// the install phases caused.
var installWithdrawals []string

// awaitLeases waits until each node's forwarder Lease was renewed within
// the staleness threshold and reports how long after since that was.
func awaitLeases(e clusterEnv, since time.Time) (leaseState, error) {
	var state leaseState
	err := poll(leaseGrace+time.Minute, "a fresh forwarder Lease on every node", func() (bool, string) {
		renewed, err := leaseRenewals()
		if err != nil {
			return false, err.Error()
		}
		state.detail = fmt.Sprint(renewed)
		for _, node := range []string{e.defaultNode, e.internalNode} {
			at, ok := renewed["forwarder-"+node]
			if !ok || time.Since(at) > leaseStaleAfter {
				return false, state.detail
			}
		}
		state.took = time.Since(since)
		return true, state.detail
	})
	return state, err
}

func leaseRenewals() (map[string]time.Time, error) {
	out, err := kubectlOut("-n", gatewayNamespace, "get", "leases", "-l", forwarderLeases, "-o",
		`jsonpath={range .items[*]}{.metadata.name}{" "}{.spec.renewTime}{"\n"}{end}`)
	if err != nil {
		return nil, err
	}
	renewed := map[string]time.Time{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, fields[1])
		if err != nil {
			return nil, err
		}
		renewed[fields[0]] = at
	}
	return renewed, nil
}

// removeForwarder leaves the cluster as a 0.2.0 install had it: no
// forwarder, its RBAC or its Leases. The tables stay for the agent.
func removeForwarder() error {
	if _, err := kubectlOut("-n", gatewayNamespace, "delete", "daemonset/"+forwarderName, "serviceaccount/"+forwarderName,
		"role/"+forwarderName, "rolebinding/"+forwarderName, "clusterrole/"+forwarderName, "clusterrolebinding/"+forwarderName,
		"--ignore-not-found", "--wait=true"); err != nil {
		return err
	}
	if _, err := kubectlOut("-n", gatewayNamespace, "wait", "--for=delete", "pod", "-l", forwarderPods, "--timeout=90s"); err != nil &&
		!strings.Contains(err.Error(), "no matching resources") {
		return err
	}
	_, err := kubectlOut("-n", gatewayNamespace, "delete", "leases", "-l", forwarderLeases, "--wait=true")
	return err
}

func notReportingWithdrawals() ([]string, error) {
	out, err := kubectlOut("get", "events", "-A", "--field-selector", "reason=AddressesWithdrawn", "-o",
		`jsonpath={range .items[*]}{.involvedObject.name}{": "}{.message}{"\n"}{end}`)
	if err != nil {
		return nil, err
	}
	var withdrawals []string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, notReporting) {
			withdrawals = append(withdrawals, line)
		}
	}
	return withdrawals, nil
}

func TestFreshInstallWithdrawsNothing(t *testing.T) {
	t.Logf("every node had a fresh forwarder Lease %s after the apply: %s", layer4.leases.took.Round(time.Second), layer4.leases.detail)
	if layer4.leases.took > leaseGrace {
		t.Errorf("the forwarder Leases took %s, longer than the %s grace", layer4.leases.took.Round(time.Second), leaseGrace)
	}
	for _, withdrawal := range installWithdrawals {
		t.Errorf("the install withdrew a node: %s", withdrawal)
	}
	e := setupEnv(t)
	for _, node := range []string{e.defaultNode, e.internalNode} {
		owner := kubectl(t, "-n", gatewayNamespace, "get", "lease", "forwarder-"+node, "-o",
			"jsonpath={.metadata.ownerReferences[0].kind}/{.metadata.ownerReferences[0].name}/{.metadata.ownerReferences[0].uid}")
		uid := kubectl(t, "get", "node", node, "-o", "jsonpath={.metadata.uid}")
		if owner != "Node/"+node+"/"+uid {
			t.Errorf("Lease forwarder-%s is owned by %q, want its Node", node, owner)
		}
	}
}

// Stopping one node's forwarder withdraws that node's addresses only, and
// starting it again restores them.
func TestStoppedForwarderWithdrawsItsNode(t *testing.T) {
	e := setupEnv(t)
	services := []string{"hb-default", "hb-internal"}
	defer cleanup(t, e, services, []string{"hb-web"})

	kubectlApply(t, deploymentManifest("hb-web", ""))
	kubectlApply(t, serviceManifest("hb-default", "hb-web", "", "Cluster"))
	kubectlApply(t, serviceManifest("hb-internal", "hb-web", "internal", "Cluster"))
	waitForRollout(t, "hb-web")
	waitForIngress(t, "hb-default", e.defaultIP)
	waitForIngress(t, "hb-internal", e.internalIP)

	restore := func() {
		kubectlOut("-n", gatewayNamespace, "patch", "daemonset", forwarderName, "--type=json",
			"-p", `[{"op":"remove","path":"/spec/template/spec/affinity"}]`)
	}
	defer restore()
	affinity := fmt.Sprintf(`{"spec":{"template":{"spec":{"affinity":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":`+
		`{"nodeSelectorTerms":[{"matchExpressions":[{"key":"kubernetes.io/hostname","operator":"NotIn","values":[%q]}]}]}}}}}}}`, e.internalNode)
	kubectl(t, "-n", gatewayNamespace, "patch", "daemonset", forwarderName, "--type=merge", "-p", affinity)
	waitFor(t, statusTimeout, "the forwarder on "+e.internalNode+" to stop", func() (bool, string) {
		nodes, err := kubectlOut("-n", gatewayNamespace, "get", "pods", "-l", forwarderPods, "-o", "jsonpath={.items[*].spec.nodeName}")
		return err == nil && !strings.Contains(nodes, e.internalNode), nodes
	})
	stopped := time.Now()

	var defaultLost string
	waitFor(t, withdrawBound+10*time.Second, "hb-internal to be withdrawn", func() (bool, string) {
		if got, _ := serviceIngressIPs("hb-default"); got != e.defaultIP {
			defaultLost = got
		}
		got, err := serviceIngressIPs("hb-internal")
		return err == nil && got == "", fmt.Sprintf("ingress %q", got)
	})
	withdrawnAfter := time.Since(stopped)
	t.Logf("withdrawn %s after the forwarder stopped", withdrawnAfter.Round(time.Second))
	if withdrawnAfter > withdrawBound {
		t.Errorf("withdrawn %s after the forwarder stopped, want within %s", withdrawnAfter.Round(time.Second), withdrawBound)
	}
	if defaultLost != "" {
		t.Errorf("hb-default changed to %q while only %s's forwarder was stopped", defaultLost, e.internalNode)
	}
	time.Sleep(settleDuration)
	if got, _ := serviceIngressIPs("hb-default"); got != e.defaultIP {
		t.Errorf("hb-default = %q after the withdrawal, want %s", got, e.defaultIP)
	}
	withdrawals, err := notReportingWithdrawals()
	if err != nil {
		t.Fatal(err)
	}
	if len(withdrawals) != 1 || !strings.HasPrefix(withdrawals[0], e.internalNode+": ") {
		t.Errorf("withdrawals for a forwarder not reporting = %q, want one on %s", withdrawals, e.internalNode)
	}

	restore()
	kubectl(t, "-n", gatewayNamespace, "rollout", "status", "daemonset/"+forwarderName, "--timeout="+rolloutTimeout)
	waitForIngress(t, "hb-internal", e.internalIP)
	waitForHTTPMarker(t, "http://"+e.internalIP+":80/hostname", "hb-web-")
}
