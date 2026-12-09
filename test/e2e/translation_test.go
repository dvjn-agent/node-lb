//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"testing"
)

const translatedAdvertised = "203.0.113.77"

// spareKindAddress picks an unused host address in the kind network for a
// node to hold as a translated local address.
func spareKindAddress(t *testing.T) string {
	t.Helper()
	out := kubectlOutOrFatal(t, "docker", "network", "inspect", "kind", "--format", "{{json .IPAM.Config}}")
	var configs []struct {
		Subnet string `json:"Subnet"`
	}
	if err := json.Unmarshal([]byte(out), &configs); err != nil {
		t.Fatalf("parsing kind network: %v", err)
	}
	for _, config := range configs {
		prefix, err := netip.ParsePrefix(config.Subnet)
		if err != nil || !prefix.Addr().Is4() || prefix.Bits() > 24 {
			continue
		}
		base := prefix.Masked().Addr().As4()
		base[3] = 250
		return netip.AddrFrom4(base).String()
	}
	t.Fatalf("no IPv4 subnet of /24 or larger in the kind network: %s", out)
	return ""
}

func kubectlOutOrFatal(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := output(name, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestTranslatedAddress(t *testing.T) {
	e := setupEnv(t)
	local := spareKindAddress(t)
	if _, err := dockerExec(e.internalNode, "ip", "addr", "add", local+"/32", "dev", "eth0"); err != nil {
		t.Fatal(err)
	}
	kubectl(t, "annotate", "node", e.internalNode, "--overwrite",
		fmt.Sprintf("node-lb.dvjn.dev/group.translated=%s@%s", translatedAdvertised, local))
	defer func() {
		kubectl(t, "annotate", "node", e.internalNode, "node-lb.dvjn.dev/group.translated-")
		if _, err := dockerExec(e.internalNode, "ip", "addr", "del", local+"/32", "dev", "eth0"); err != nil {
			t.Error(err)
		}
	}()
	defer cleanup(t, e, []string{"tr-web"}, []string{"tr-web"})

	kubectlApply(t, deploymentManifest("tr-web", e.internalNode))
	kubectlApply(t, serviceManifest("tr-web", "tr-web", "translated", "Local"))
	waitForRollout(t, "tr-web")
	waitForIngress(t, "tr-web", translatedAdvertised)

	waitFor(t, statusTimeout, "dnat rule for the local address on "+e.internalNode, func() (bool, string) {
		ruleset, err := findServiceTable(e.internalNode, "default/tr-web")
		if err != nil {
			return false, err.Error()
		}
		wantMatch := fmt.Sprintf("ip daddr %s tcp dport 80", local)
		return strings.Contains(ruleset, wantMatch) && !strings.Contains(ruleset, translatedAdvertised), ruleset
	})

	waitForHTTPMarker(t, "http://"+local+":80/hostname", "tr-web-")
}

func TestCordonWithdrawsAddresses(t *testing.T) {
	e := setupEnv(t)
	defer kubectl(t, "uncordon", e.internalNode)
	defer cleanup(t, e, []string{"cw-web"}, []string{"cw-web"})

	kubectlApply(t, deploymentManifest("cw-web", e.internalNode))
	kubectlApply(t, serviceManifest("cw-web", "cw-web", "internal", "Cluster"))
	waitForRollout(t, "cw-web")
	waitForIngress(t, "cw-web", e.internalIP)

	kubectl(t, "cordon", e.internalNode)
	waitForIngress(t, "cw-web", "")
	waitFor(t, gcTimeout, "the cw-web table to be removed from "+e.internalNode, func() (bool, string) {
		_, err := findServiceTable(e.internalNode, "default/cw-web")
		return err != nil, fmt.Sprint(err)
	})

	kubectl(t, "uncordon", e.internalNode)
	waitForIngress(t, "cw-web", e.internalIP)
	waitForHTTPMarker(t, "http://"+e.internalIP+":80/hostname", "cw-web-")
}
