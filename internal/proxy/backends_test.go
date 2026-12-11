package proxy

import (
	"net/netip"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/dvjn/node-lb/internal/endpoints"
)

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

func TestBalanceUniformPoolsUseRoundRobin(t *testing.T) {
	addr := func(s string) netip.AddrPort { return netip.MustParseAddrPort(s) }
	upstreams, weighted := Balance([]Pool{
		{Weight: 2, Endpoints: []netip.AddrPort{addr("10.0.0.1:80"), addr("10.0.0.2:80")}},
		{Weight: 2, Endpoints: []netip.AddrPort{addr("10.0.0.3:80"), addr("10.0.0.4:80")}},
	})
	if weighted || len(upstreams) != 4 {
		t.Errorf("equal weights and pod counts: weighted %v upstreams %v, want plain round robin over 4", weighted, dials(upstreams))
	}
	single, weighted := Balance([]Pool{{Weight: 5, Endpoints: []netip.AddrPort{addr("10.0.0.1:80"), addr("10.0.0.2:80")}}})
	if weighted || len(single) != 2 {
		t.Errorf("one backendRef: weighted %v upstreams %v, want plain round robin", weighted, dials(single))
	}
}

func TestBalanceWeightsSpreadPerBackend(t *testing.T) {
	addr := func(s string) netip.AddrPort { return netip.MustParseAddrPort(s) }
	upstreams, weighted := Balance([]Pool{
		{Weight: 1, Endpoints: []netip.AddrPort{addr("10.0.0.1:80")}},
		{Weight: 2, Endpoints: []netip.AddrPort{addr("10.0.0.2:80"), addr("10.0.0.3:80"), addr("10.0.0.4:80")}},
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
	upstreams, _ := Balance([]Pool{
		{Weight: 5000, Endpoints: []netip.AddrPort{netip.MustParseAddrPort("10.1.0.1:80")}},
		{Weight: 10, Endpoints: big},
	})
	if got := weights(upstreams); got[0] != 5000 || got[1] != 1 {
		t.Errorf("capped weights = %v, want 5000 then 1 per endpoint", got)
	}
}

func TestServiceEndpointsProblems(t *testing.T) {
	name := func(n string) types.NamespacedName { return types.NamespacedName{Namespace: "apps", Name: n} }
	services := map[types.NamespacedName]*corev1.Service{
		name("api"): {ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "api"},
			Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "http", Port: 80}}}},
		name("external"): {ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "external"},
			Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeExternalName}},
	}
	lookup := endpoints.NewLookup(nil, nil)
	tests := []struct {
		service string
		port    int32
		want    Problem
		message string
	}{
		{"api", 80, NoProblem, ""},
		{"api", 81, NoPort, "Service apps/api has no port 81"},
		{"absent", 80, NotFound, "Service apps/absent not found"},
		{"external", 80, ExternalName, "Service apps/external is an ExternalName Service"},
	}
	for _, test := range tests {
		_, problem, message := ServiceEndpoints(services, lookup, name(test.service), test.port)
		if problem != test.want || message != test.message {
			t.Errorf("%s:%d = %v %q, want %v %q", test.service, test.port, problem, message, test.want, test.message)
		}
	}
}
