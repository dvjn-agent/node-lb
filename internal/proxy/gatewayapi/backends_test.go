package gatewayapi

import (
	"net/netip"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func backendsModel(t *testing.T, services []corev1.Service, slices []discoveryv1.EndpointSlice, rules ...gatewayv1.HTTPRouteRule) *Route {
	t.Helper()
	m := Resolve(Snapshot{
		GatewayClasses: []gatewayv1.GatewayClass{ourClass()},
		Gateways:       []gatewayv1.Gateway{gateway("apps", "web", "", 0, httpListener("http", 80, ""))},
		HTTPRoutes:     []gatewayv1.HTTPRoute{route("apps", "r", nil, []gatewayv1.ParentReference{parent("", "web")}, rules...)},
		Services:       services,
		EndpointSlices: slices,
	}, testOptions)
	return findRoute(t, m, "apps", "r")
}

func dials(upstreams []Upstream) []string {
	var out []string
	for _, u := range upstreams {
		out = append(out, u.Addr.String())
	}
	return out
}

func weights(upstreams []Upstream) []int {
	var out []int
	for _, u := range upstreams {
		out = append(out, u.Weight)
	}
	return out
}

func TestBackendsUseReadyEndpointsNotClusterIP(t *testing.T) {
	svc := service("apps", "api", 8080, "http")
	svc.Spec.ClusterIP = "10.96.0.10"
	s := slice("apps", "api", "api-1", "http", 9000, "10.0.0.2", "10.0.0.1", "10.0.0.3")
	s.Endpoints[2].Conditions = discoveryv1.EndpointConditions{Ready: ptr.To(false), Terminating: ptr.To(true)}

	r := backendsModel(t, []corev1.Service{svc}, []discoveryv1.EndpointSlice{s}, backendRule(backend("api", 8080)))
	rule := r.Rules[0]
	if want := []string{"10.0.0.1:9000", "10.0.0.2:9000"}; !slices.Equal(dials(rule.Upstreams), want) || rule.Weighted {
		t.Errorf("upstreams = %v weighted %v, want %v round robin", dials(rule.Upstreams), rule.Weighted, want)
	}
	if r.RefsReason != "" || !r.Parents[0].Accepted {
		t.Errorf("route refs %q accepted %v", r.RefsReason, r.Parents[0].Accepted)
	}
}

func TestBackendsResolveNamedTargetPortsPerSlice(t *testing.T) {
	svc := service("apps", "api", 80, "web")
	r := backendsModel(t, []corev1.Service{svc}, []discoveryv1.EndpointSlice{
		slice("apps", "api", "api-old", "web", 8080, "10.0.0.1"),
		slice("apps", "api", "api-new", "web", 9090, "10.0.0.2"),
	}, backendRule(backend("api", 80)))
	if want := []string{"10.0.0.1:8080", "10.0.0.2:9090"}; !slices.Equal(dials(r.Rules[0].Upstreams), want) {
		t.Errorf("upstreams = %v, want %v", dials(r.Rules[0].Upstreams), want)
	}
}

func TestBackendsIPv6(t *testing.T) {
	s := slice("apps", "api", "api-v6", "http", 80, "fd00::1")
	s.AddressType = discoveryv1.AddressTypeIPv6
	r := backendsModel(t, []corev1.Service{service("apps", "api", 80, "http")}, []discoveryv1.EndpointSlice{s}, backendRule(backend("api", 80)))
	if got := dials(r.Rules[0].Upstreams); len(got) != 1 || got[0] != "[fd00::1]:80" {
		t.Errorf("upstreams = %v, want [fd00::1]:80", got)
	}
}

func TestBackendRefFailures(t *testing.T) {
	external := service("apps", "external", 80, "http")
	external.Spec.Type = corev1.ServiceTypeExternalName
	crossNamespace := backend("api", 80)
	crossNamespace.Namespace = ptr.To(gatewayv1.Namespace("other"))
	wrongKind := backend("api", 80)
	wrongKind.Kind = ptr.To(gatewayv1.Kind("ServiceImport"))
	noPort := backend("api", 80)
	noPort.Port = nil

	tests := []struct {
		name string
		ref  gatewayv1.HTTPBackendRef
		want string
	}{
		{"missing service", backend("absent", 80), "BackendNotFound"},
		{"missing port", backend("api", 81), "BackendNotFound"},
		{"no port", noPort, "BackendNotFound"},
		{"other namespace", crossNamespace, "RefNotPermitted"},
		{"wrong kind", wrongKind, "InvalidKind"},
		{"external name", backend("external", 80), "InvalidKind"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := backendsModel(t,
				[]corev1.Service{service("apps", "api", 80, "http"), service("other", "api", 80, "http"), external},
				[]discoveryv1.EndpointSlice{slice("other", "api", "api-1", "http", 80, "10.0.0.9")},
				backendRule(test.ref))
			if r.RefsReason != test.want {
				t.Errorf("refs reason = %q (%s), want %q", r.RefsReason, r.RefsMessage, test.want)
			}
			if !r.Parents[0].Accepted {
				t.Errorf("a route with unresolved refs must still be accepted")
			}
			if len(r.Rules[0].Upstreams) != 0 {
				t.Errorf("unresolved backend produced upstreams %v", dials(r.Rules[0].Upstreams))
			}
		})
	}
}

func TestBackendWeights(t *testing.T) {
	services := []corev1.Service{service("apps", "one", 80, "http"), service("apps", "three", 80, "http"), service("apps", "empty", 80, "http")}
	slices_ := []discoveryv1.EndpointSlice{
		slice("apps", "one", "one-1", "http", 80, "10.0.1.1"),
		slice("apps", "three", "three-1", "http", 80, "10.0.3.1", "10.0.3.2", "10.0.3.3"),
	}
	weighted := func(name string, weight int32) gatewayv1.HTTPBackendRef {
		ref := backend(name, 80)
		ref.Weight = ptr.To(weight)
		return ref
	}

	r := backendsModel(t, services, slices_,
		backendRule(backend("one", 80), backend("three", 80)),
		backendRule(weighted("one", 1), weighted("three", 3)),
		backendRule(weighted("one", 0), weighted("three", 5)),
		backendRule(weighted("empty", 1)),
		backendRule(weighted("one", 3), weighted("three", 1)),
	)

	if rule := r.Rules[0]; !rule.Weighted || !slices.Equal(weights(rule.Upstreams), []int{3, 1, 1, 1}) {
		t.Errorf("default weights with 1 and 3 pods = %v, want [3 1 1 1] so each backendRef gets half", weights(rule.Upstreams))
	}
	if rule := r.Rules[1]; !rule.Weighted || !slices.Equal(weights(rule.Upstreams), []int{3, 3, 3, 3}) {
		t.Errorf("weights 1:3 with 1 and 3 pods = %v, want [3 3 3 3]", weights(rule.Upstreams))
	}
	if rule := r.Rules[2]; rule.Weighted || len(rule.Upstreams) != 3 {
		t.Errorf("weight 0 must drop the backend: %v", dials(rule.Upstreams))
	}
	if rule := r.Rules[3]; len(rule.Upstreams) != 0 {
		t.Errorf("a backend without endpoints produced upstreams %v", dials(rule.Upstreams))
	}
	if rule := r.Rules[4]; !slices.Equal(weights(rule.Upstreams), []int{9, 1, 1, 1}) {
		t.Errorf("weights 3:1 with 1 and 3 pods = %v, want [9 1 1 1]", weights(rule.Upstreams))
	}
}

func TestBalanceUniformPoolsUseRoundRobin(t *testing.T) {
	addr := func(s string) netip.AddrPort { return netip.MustParseAddrPort(s) }
	upstreams, weighted := balance([]pool{
		{weight: 2, endpoints: []netip.AddrPort{addr("10.0.0.1:80"), addr("10.0.0.2:80")}},
		{weight: 2, endpoints: []netip.AddrPort{addr("10.0.0.3:80"), addr("10.0.0.4:80")}},
	})
	if weighted || len(upstreams) != 4 {
		t.Errorf("equal weights and pod counts: weighted %v upstreams %v, want plain round robin over 4", weighted, dials(upstreams))
	}
	single, weighted := balance([]pool{{weight: 5, endpoints: []netip.AddrPort{addr("10.0.0.1:80"), addr("10.0.0.2:80")}}})
	if weighted || len(single) != 2 {
		t.Errorf("one backendRef: weighted %v upstreams %v, want plain round robin", weighted, dials(single))
	}
}

func TestBalanceWeightsSpreadPerBackend(t *testing.T) {
	addr := func(s string) netip.AddrPort { return netip.MustParseAddrPort(s) }
	upstreams, weighted := balance([]pool{
		{weight: 1, endpoints: []netip.AddrPort{addr("10.0.0.1:80")}},
		{weight: 2, endpoints: []netip.AddrPort{addr("10.0.0.2:80"), addr("10.0.0.3:80"), addr("10.0.0.4:80")}},
	})
	if !weighted || !slices.Equal(weights(upstreams), []int{3, 2, 2, 2}) {
		t.Errorf("weights = %v, want [3 2 2 2]", weights(upstreams))
	}
}

func TestBalanceCapFallsBackToDivision(t *testing.T) {
	var big []netip.AddrPort
	for i := range 7 {
		big = append(big, netip.AddrPortFrom(netip.AddrFrom4([4]byte{10, 0, 0, byte(i + 1)}), 80))
	}
	upstreams, _ := balance([]pool{
		{weight: 5000, endpoints: []netip.AddrPort{netip.MustParseAddrPort("10.1.0.1:80")}},
		{weight: 10, endpoints: big},
	})
	if got := weights(upstreams); got[0] != 5000 || got[1] != 1 {
		t.Errorf("capped weights = %v, want 5000 then 1 per endpoint", got)
	}
}
