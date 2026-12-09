package domain

import (
	"net/netip"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type fakeEndpoints struct {
	local   map[string][]Backend // key: "<ns>/<name>:<port>@<node>"
	cluster map[string][]Backend // key: "<ns>/<name>:<port>"
}

func (f fakeEndpoints) Local(service types.NamespacedName, node string, portName string) []Backend {
	return f.local[service.String()+":"+portName+"@"+node]
}

func (f fakeEndpoints) Cluster(service types.NamespacedName, portName string) []Backend {
	return f.cluster[service.String()+":"+portName]
}

func loadBalancerService(namespace, name, group string, policy corev1.ServiceExternalTrafficPolicy, created time.Time, ports ...int32) *corev1.Service {
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         namespace,
			Name:              name,
			UID:               types.UID(namespace + "/" + name),
			CreationTimestamp: metav1.NewTime(created),
		},
		Spec: corev1.ServiceSpec{
			Type:                  corev1.ServiceTypeLoadBalancer,
			ExternalTrafficPolicy: policy,
		},
	}
	if group != "" {
		service.Labels = map[string]string{GroupLabel: group}
	}
	for _, port := range ports {
		service.Spec.Ports = append(service.Spec.Ports, corev1.ServicePort{Protocol: corev1.ProtocolTCP, Port: port})
	}
	return service
}

var (
	defaultAddr  = netip.MustParseAddr("203.0.113.141")
	internalAddr = netip.MustParseAddr("100.64.0.2")
	epoch        = time.Unix(1000, 0)
)

func dualGroupNode() NodeGroups {
	return NodeGroups{Node: "node-a", Groups: map[string][]netip.Addr{
		"default":  {defaultAddr},
		"internal": {internalAddr},
	}}
}

func TestTwoServicesSharePortOnDifferentAddresses(t *testing.T) {
	publicService := loadBalancerService("ingress", "public", "", corev1.ServiceExternalTrafficPolicyCluster, epoch, 443)
	internalService := loadBalancerService("ingress", "internal", "internal", corev1.ServiceExternalTrafficPolicyCluster, epoch, 443)
	endpoints := fakeEndpoints{cluster: map[string][]Backend{
		"ingress/public:":   {{Addr: netip.MustParseAddr("10.0.0.1"), Port: 8443, Node: "node-a"}},
		"ingress/internal:": {{Addr: netip.MustParseAddr("10.0.0.2"), Port: 8443, Node: "node-a"}},
	}}

	desired := ComputeDesired([]*corev1.Service{publicService, internalService}, []NodeGroups{dualGroupNode()}, endpoints, nil)

	if len(desired.Losses) != 0 {
		t.Fatalf("port 443 on different addresses must not conflict: %v", desired.Losses)
	}
	bindings := desired.Bindings["node-a"]
	if len(bindings) != 2 {
		t.Fatalf("want two bindings, got %v", bindings)
	}
	if bindings[0].Key.Addr == bindings[1].Key.Addr {
		t.Fatalf("bindings share an address: %v", bindings)
	}
}

func TestSameKeyHasOneWinnerAndIsSticky(t *testing.T) {
	older := loadBalancerService("a", "older", "", corev1.ServiceExternalTrafficPolicyCluster, epoch, 443)
	newer := loadBalancerService("b", "newer", "", corev1.ServiceExternalTrafficPolicyCluster, epoch.Add(time.Hour), 443)
	endpoints := fakeEndpoints{cluster: map[string][]Backend{
		"a/older:": {{Addr: netip.MustParseAddr("10.0.0.1"), Port: 80, Node: "node-a"}},
		"b/newer:": {{Addr: netip.MustParseAddr("10.0.0.2"), Port: 80, Node: "node-a"}},
	}}
	node := NodeGroups{Node: "node-a", Groups: map[string][]netip.Addr{"default": {defaultAddr}}}
	services := []*corev1.Service{newer, older}

	desired := ComputeDesired(services, []NodeGroups{node}, endpoints, nil)
	olderName := types.NamespacedName{Namespace: "a", Name: "older"}
	newerName := types.NamespacedName{Namespace: "b", Name: "newer"}
	if len(desired.Ingress[olderName]) != 1 || len(desired.Ingress[newerName]) != 0 {
		t.Fatalf("oldest fresh claim must win: %+v", desired.Ingress)
	}
	if desired.Pending[newerName] == "" {
		t.Fatalf("loser must be pending: %+v", desired.Pending)
	}

	key := PortKey{Addr: defaultAddr, Proto: corev1.ProtocolTCP, Port: 443}
	owned := ComputeDesired(services, []NodeGroups{node}, endpoints, map[PortKey]types.NamespacedName{key: newerName})
	if len(owned.Ingress[newerName]) != 1 || len(owned.Ingress[olderName]) != 0 {
		t.Fatalf("existing owner must stay bound: %+v", owned.Ingress)
	}
}

func TestLocalPolicyOmitsNodesWithoutLocalEndpoints(t *testing.T) {
	service := loadBalancerService("apps", "web", "", corev1.ServiceExternalTrafficPolicyLocal, epoch, 80)
	withEndpoint := NodeGroups{Node: "node-a", Groups: map[string][]netip.Addr{"default": {defaultAddr}}}
	withoutEndpoint := NodeGroups{Node: "node-b", Groups: map[string][]netip.Addr{"default": {netip.MustParseAddr("203.0.113.7")}}}
	endpoints := fakeEndpoints{local: map[string][]Backend{
		"apps/web:@node-a": {{Addr: netip.MustParseAddr("10.0.0.1"), Port: 8080, Node: "node-a"}},
	}}

	desired := ComputeDesired([]*corev1.Service{service}, []NodeGroups{withEndpoint, withoutEndpoint}, endpoints, nil)

	if len(desired.Bindings["node-b"]) != 0 {
		t.Fatalf("node without local endpoints must bind nothing: %v", desired.Bindings)
	}
	name := types.NamespacedName{Namespace: "apps", Name: "web"}
	if len(desired.Ingress[name]) != 1 || desired.Ingress[name][0] != defaultAddr {
		t.Fatalf("status must omit endpoint-less nodes: %v", desired.Ingress[name])
	}
	if desired.Bindings["node-a"][0].Backends[0].Masquerade {
		t.Fatalf("Local policy must never masquerade")
	}
}

func TestClusterPolicyMasqueradesOnlyOffNode(t *testing.T) {
	service := loadBalancerService("apps", "web", "", corev1.ServiceExternalTrafficPolicyCluster, epoch, 80)
	node := NodeGroups{Node: "node-a", Groups: map[string][]netip.Addr{"default": {defaultAddr}}}

	onNode := fakeEndpoints{cluster: map[string][]Backend{
		"apps/web:": {{Addr: netip.MustParseAddr("10.0.0.1"), Port: 8080, Node: "node-a"}},
	}}
	if desired := ComputeDesired([]*corev1.Service{service}, []NodeGroups{node}, onNode, nil); desired.Bindings["node-a"][0].Backends[0].Masquerade {
		t.Fatalf("on-node forwarding must not masquerade")
	}

	offNode := fakeEndpoints{cluster: map[string][]Backend{
		"apps/web:": {{Addr: netip.MustParseAddr("10.0.0.2"), Port: 8080, Node: "node-b"}},
	}}
	if desired := ComputeDesired([]*corev1.Service{service}, []NodeGroups{node}, offNode, nil); !desired.Bindings["node-a"][0].Backends[0].Masquerade {
		t.Fatalf("off-node forwarding must masquerade")
	}
}

func TestPendingWhenNoAddressesOrEndpoints(t *testing.T) {
	service := loadBalancerService("apps", "web", "internal", corev1.ServiceExternalTrafficPolicyCluster, epoch, 80)
	node := NodeGroups{Node: "node-a", Groups: map[string][]netip.Addr{"default": {defaultAddr}}}
	desired := ComputeDesired([]*corev1.Service{service}, []NodeGroups{node}, fakeEndpoints{}, nil)
	name := types.NamespacedName{Namespace: "apps", Name: "web"}
	if desired.Pending[name] != "no address in the selected group has ready endpoints" {
		t.Fatalf("got pending %q", desired.Pending[name])
	}
}

func TestComputeDesiredIsOrderIndependent(t *testing.T) {
	first := loadBalancerService("a", "one", "", corev1.ServiceExternalTrafficPolicyCluster, epoch, 443, 80)
	second := loadBalancerService("b", "two", "internal", corev1.ServiceExternalTrafficPolicyCluster, epoch.Add(time.Minute), 443)
	endpoints := fakeEndpoints{cluster: map[string][]Backend{
		"a/one:": {{Addr: netip.MustParseAddr("10.0.0.1"), Port: 80, Node: "node-a"}},
		"b/two:": {{Addr: netip.MustParseAddr("10.0.0.2"), Port: 80, Node: "node-a"}},
	}}
	nodes := []NodeGroups{dualGroupNode()}

	forward := ComputeDesired([]*corev1.Service{first, second}, nodes, endpoints, nil)
	reverse := ComputeDesired([]*corev1.Service{second, first}, nodes, endpoints, nil)

	forwardBindings := forward.Bindings["node-a"]
	reverseBindings := reverse.Bindings["node-a"]
	if len(forwardBindings) != len(reverseBindings) {
		t.Fatalf("binding counts differ: %d vs %d", len(forwardBindings), len(reverseBindings))
	}
	for i := range forwardBindings {
		if forwardBindings[i].Key != reverseBindings[i].Key || forwardBindings[i].Service != reverseBindings[i].Service {
			t.Fatalf("binding %d differs:\n%+v\n%+v", i, forwardBindings[i], reverseBindings[i])
		}
	}
}

func TestPartialConflictWithholdsWholeAddress(t *testing.T) {
	web := loadBalancerService("apps", "web", "", corev1.ServiceExternalTrafficPolicyCluster, epoch.Add(time.Hour), 80, 443)
	api := loadBalancerService("apps", "api", "", corev1.ServiceExternalTrafficPolicyCluster, epoch, 443)
	endpoints := fakeEndpoints{cluster: map[string][]Backend{
		"apps/web:": {{Addr: netip.MustParseAddr("10.0.0.1"), Port: 8080, Node: "node-a"}},
		"apps/api:": {{Addr: netip.MustParseAddr("10.0.0.2"), Port: 8443, Node: "node-a"}},
	}}
	node := NodeGroups{Node: "node-a", Groups: map[string][]netip.Addr{"default": {defaultAddr}}}

	desired := ComputeDesired([]*corev1.Service{web, api}, []NodeGroups{node}, endpoints, nil)

	webName := types.NamespacedName{Namespace: "apps", Name: "web"}
	if len(desired.Ingress[webName]) != 0 {
		t.Fatalf("partially lost address must not be advertised: %v", desired.Ingress[webName])
	}
	if desired.Pending[webName] == "" {
		t.Fatalf("web must be pending")
	}
	for _, binding := range desired.Bindings["node-a"] {
		if binding.Service == webName {
			t.Fatalf("no web binding may be programmed on a half-owned address: %+v", binding)
		}
	}
}

func TestOwnerWithoutEndpointsKeepsItsKey(t *testing.T) {
	incumbent := loadBalancerService("a", "incumbent", "", corev1.ServiceExternalTrafficPolicyLocal, epoch, 443)
	competitor := loadBalancerService("b", "competitor", "", corev1.ServiceExternalTrafficPolicyCluster, epoch.Add(time.Hour), 443)
	endpoints := fakeEndpoints{cluster: map[string][]Backend{
		"b/competitor:": {{Addr: netip.MustParseAddr("10.0.0.2"), Port: 80, Node: "node-a"}},
	}}
	node := NodeGroups{Node: "node-a", Groups: map[string][]netip.Addr{"default": {defaultAddr}}}
	key := PortKey{Addr: defaultAddr, Proto: corev1.ProtocolTCP, Port: 443}
	incumbentName := types.NamespacedName{Namespace: "a", Name: "incumbent"}
	owners := map[PortKey]types.NamespacedName{key: incumbentName}

	desired := ComputeDesired([]*corev1.Service{incumbent, competitor}, []NodeGroups{node}, endpoints, owners)

	competitorName := types.NamespacedName{Namespace: "b", Name: "competitor"}
	if len(desired.Ingress[competitorName]) != 0 {
		t.Fatalf("competitor must not take the incumbent's key: %v", desired.Ingress)
	}
	if len(desired.Losses) != 1 || desired.Losses[0].Owner != incumbentName {
		t.Fatalf("loss must name the incumbent: %v", desired.Losses)
	}
}

func TestDuplicateAddressAcrossNodesKeptOnce(t *testing.T) {
	service := loadBalancerService("apps", "web", "", corev1.ServiceExternalTrafficPolicyCluster, epoch, 80)
	first := NodeGroups{Node: "node-a", Groups: map[string][]netip.Addr{"default": {defaultAddr}}}
	second := NodeGroups{Node: "node-b", Groups: map[string][]netip.Addr{"default": {defaultAddr}}}
	endpoints := fakeEndpoints{cluster: map[string][]Backend{
		"apps/web:": {{Addr: netip.MustParseAddr("10.0.0.1"), Port: 8080, Node: "node-a"}},
	}}

	desired := ComputeDesired([]*corev1.Service{service}, []NodeGroups{second, first}, endpoints, nil)

	if len(desired.Bindings["node-a"]) != 1 || len(desired.Bindings["node-b"]) != 0 {
		t.Fatalf("duplicate address must bind on exactly the first node by name: %v", desired.Bindings)
	}
	if len(desired.DuplicateAddresses) != 1 || desired.DuplicateAddresses[0].KeptNode != "node-a" {
		t.Fatalf("duplicate must be reported: %v", desired.DuplicateAddresses)
	}
}

func TestBackendSlicesAreNotAliasedAcrossBindings(t *testing.T) {
	service := loadBalancerService("apps", "web", "", corev1.ServiceExternalTrafficPolicyCluster, epoch, 80, 443)
	shared := []Backend{{Addr: netip.MustParseAddr("10.0.0.1"), Port: 8080, Node: "node-a"}}
	endpoints := fakeEndpoints{cluster: map[string][]Backend{"apps/web:": shared}}
	node := NodeGroups{Node: "node-a", Groups: map[string][]netip.Addr{"default": {defaultAddr}}}

	desired := ComputeDesired([]*corev1.Service{service}, []NodeGroups{node}, endpoints, nil)

	bindings := desired.Bindings["node-a"]
	bindings[0].Backends[0].Port = 9999
	if shared[0].Port == 9999 {
		t.Fatalf("lookup-owned slice was mutated through a Binding")
	}
}

func TestZeroCreationTimestampDoesNotWinArbitration(t *testing.T) {
	stamped := loadBalancerService("a", "stamped", "", corev1.ServiceExternalTrafficPolicyCluster, epoch, 443)
	unstamped := loadBalancerService("b", "unstamped", "", corev1.ServiceExternalTrafficPolicyCluster, time.Time{}, 443)
	endpoints := fakeEndpoints{cluster: map[string][]Backend{
		"a/stamped:":   {{Addr: netip.MustParseAddr("10.0.0.1"), Port: 80, Node: "node-a"}},
		"b/unstamped:": {{Addr: netip.MustParseAddr("10.0.0.2"), Port: 80, Node: "node-a"}},
	}}
	node := NodeGroups{Node: "node-a", Groups: map[string][]netip.Addr{"default": {defaultAddr}}}

	desired := ComputeDesired([]*corev1.Service{stamped, unstamped}, []NodeGroups{node}, endpoints, nil)

	if len(desired.Ingress[types.NamespacedName{Namespace: "a", Name: "stamped"}]) != 1 {
		t.Fatalf("zero-timestamp claim must not beat a stamped one: %v", desired.Ingress)
	}
}

func TestEmptyProtocolCollidesWithExplicitTCP(t *testing.T) {
	explicit := loadBalancerService("a", "explicit", "", corev1.ServiceExternalTrafficPolicyCluster, epoch, 443)
	defaulted := loadBalancerService("b", "defaulted", "", corev1.ServiceExternalTrafficPolicyCluster, epoch.Add(time.Hour), 443)
	defaulted.Spec.Ports[0].Protocol = ""
	endpoints := fakeEndpoints{cluster: map[string][]Backend{
		"a/explicit:":  {{Addr: netip.MustParseAddr("10.0.0.1"), Port: 80, Node: "node-a"}},
		"b/defaulted:": {{Addr: netip.MustParseAddr("10.0.0.2"), Port: 80, Node: "node-a"}},
	}}
	node := NodeGroups{Node: "node-a", Groups: map[string][]netip.Addr{"default": {defaultAddr}}}

	desired := ComputeDesired([]*corev1.Service{explicit, defaulted}, []NodeGroups{node}, endpoints, nil)

	if len(desired.Losses) != 1 {
		t.Fatalf("unset protocol must collide with explicit TCP: %+v", desired.Losses)
	}
}

func TestFamilyMismatchKeepsAddressOutOfStatus(t *testing.T) {
	service := loadBalancerService("apps", "web", "", corev1.ServiceExternalTrafficPolicyCluster, epoch, 443)
	endpoints := fakeEndpoints{cluster: map[string][]Backend{
		"apps/web:": {{Addr: netip.MustParseAddr("2001:db8::5"), Port: 8443, Node: "node-a"}},
	}}
	node := NodeGroups{Node: "node-a", Groups: map[string][]netip.Addr{"default": {defaultAddr}}}

	desired := ComputeDesired([]*corev1.Service{service}, []NodeGroups{node}, endpoints, nil)

	name := types.NamespacedName{Namespace: "apps", Name: "web"}
	if len(desired.Ingress[name]) != 0 {
		t.Fatalf("family-mismatched address must not be advertised: %v", desired.Ingress[name])
	}
	if len(desired.Bindings["node-a"]) != 0 {
		t.Fatalf("family-mismatched address must bind nothing: %v", desired.Bindings)
	}
	if desired.Pending[name] == "" {
		t.Fatalf("service must be pending: %+v", desired.Pending)
	}
}

func TestAddressRequiresBackendsOnEveryPort(t *testing.T) {
	service := loadBalancerService("apps", "web", "", corev1.ServiceExternalTrafficPolicyCluster, epoch, 80, 443)
	service.Spec.Ports[0].Name = "http"
	service.Spec.Ports[1].Name = "https"
	endpoints := fakeEndpoints{cluster: map[string][]Backend{
		"apps/web:http": {{Addr: netip.MustParseAddr("10.0.0.1"), Port: 8080, Node: "node-a"}},
	}}
	node := NodeGroups{Node: "node-a", Groups: map[string][]netip.Addr{"default": {defaultAddr}}}

	desired := ComputeDesired([]*corev1.Service{service}, []NodeGroups{node}, endpoints, nil)

	name := types.NamespacedName{Namespace: "apps", Name: "web"}
	if len(desired.Ingress[name]) != 0 {
		t.Fatalf("partially served address must not be advertised: %v", desired.Ingress[name])
	}
	if len(desired.Bindings["node-a"]) != 0 {
		t.Fatalf("partially served address must bind nothing: %v", desired.Bindings)
	}
	if desired.Pending[name] != "no selected address has ready, same-family endpoints for every Service port" {
		t.Fatalf("pending reason = %q", desired.Pending[name])
	}
}

func TestTranslatedAddressAdvertisesPublicAndBindsLocal(t *testing.T) {
	local := netip.MustParseAddr("10.0.0.23")
	node := NodeGroups{
		Node:   "node-a",
		Groups: map[string][]netip.Addr{"default": {defaultAddr}},
		Local:  map[netip.Addr]netip.Addr{defaultAddr: local},
	}
	service := loadBalancerService("apps", "web", "", corev1.ServiceExternalTrafficPolicyLocal, epoch, 443)
	endpoints := fakeEndpoints{local: map[string][]Backend{
		"apps/web:@node-a": {{Addr: netip.MustParseAddr("10.244.0.5"), Port: 8443, Node: "node-a"}},
	}}

	desired := ComputeDesired([]*corev1.Service{service}, []NodeGroups{node}, endpoints, nil)

	name := types.NamespacedName{Namespace: "apps", Name: "web"}
	if got := desired.Ingress[name]; len(got) != 1 || got[0] != defaultAddr {
		t.Fatalf("ingress = %v, want the advertised %s", got, defaultAddr)
	}
	bindings := desired.Bindings["node-a"]
	if len(bindings) != 1 || bindings[0].Key.Addr != defaultAddr || bindings[0].Local != local {
		t.Fatalf("bindings = %+v, want key %s with local %s", bindings, defaultAddr, local)
	}
}
