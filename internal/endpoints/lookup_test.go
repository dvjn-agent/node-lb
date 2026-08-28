package endpoints

import (
	"net/netip"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/dvjn/node-lb/internal/domain"
)

func service(namespace, name, portName string, port int32) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{Name: portName, Port: port}},
		},
	}
}

func slice(namespace, serviceName, sliceName string, ports []discoveryv1.EndpointPort, endpoints []discoveryv1.Endpoint) discoveryv1.EndpointSlice {
	return discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      sliceName,
			Labels:    map[string]string{ServiceNameLabel: serviceName},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       ports,
		Endpoints:   endpoints,
	}
}

func mustAddr(t *testing.T, raw string) netip.Addr {
	t.Helper()
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		t.Fatalf("parsing %q: %v", raw, err)
	}
	return addr
}

func TestClusterMapsTargetPortByServicePortName(t *testing.T) {
	services := []*corev1.Service{service("default", "web", "https", 443)}
	slices := []discoveryv1.EndpointSlice{slice("default", "web", "web-abc",
		[]discoveryv1.EndpointPort{
			{Name: ptr.To("metrics"), Port: ptr.To(int32(9100))},
			{Name: ptr.To("https"), Port: ptr.To(int32(8443))},
		},
		[]discoveryv1.Endpoint{
			{Addresses: []string{"10.0.0.5"}, NodeName: ptr.To("node-a")},
		},
	)}

	got := NewLookup(services, slices).Cluster(types.NamespacedName{Namespace: "default", Name: "web"}, "https")
	want := []domain.Backend{{Addr: mustAddr(t, "10.0.0.5"), Port: 8443, Node: "node-a"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Cluster() = %v, want %v", got, want)
	}
}

func TestNilReadyConditionCountsAsReady(t *testing.T) {
	services := []*corev1.Service{service("default", "web", "", 80)}
	slices := []discoveryv1.EndpointSlice{slice("default", "web", "web-abc",
		[]discoveryv1.EndpointPort{{Name: ptr.To(""), Port: ptr.To(int32(8080))}},
		[]discoveryv1.Endpoint{
			{Addresses: []string{"10.0.0.1"}, NodeName: ptr.To("node-a")},
			{Addresses: []string{"10.0.0.2"}, NodeName: ptr.To("node-a"),
				Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(false)}},
			{Addresses: []string{"10.0.0.3"}, NodeName: ptr.To("node-b"),
				Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)}},
		},
	)}

	got := NewLookup(services, slices).Cluster(types.NamespacedName{Namespace: "default", Name: "web"}, "")
	want := []domain.Backend{
		{Addr: mustAddr(t, "10.0.0.1"), Port: 8080, Node: "node-a"},
		{Addr: mustAddr(t, "10.0.0.3"), Port: 8080, Node: "node-b"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Cluster() = %v, want %v", got, want)
	}
}

func TestLocalFiltersByNode(t *testing.T) {
	services := []*corev1.Service{service("default", "web", "", 80)}
	slices := []discoveryv1.EndpointSlice{slice("default", "web", "web-abc",
		[]discoveryv1.EndpointPort{{Name: ptr.To(""), Port: ptr.To(int32(8080))}},
		[]discoveryv1.Endpoint{
			{Addresses: []string{"10.0.0.1"}, NodeName: ptr.To("node-a")},
			{Addresses: []string{"10.0.0.2"}, NodeName: ptr.To("node-b")},
			{Addresses: []string{"10.0.0.3"}},
		},
	)}
	lookup := NewLookup(services, slices)
	name := types.NamespacedName{Namespace: "default", Name: "web"}

	got := lookup.Local(name, "node-b", "")
	want := []domain.Backend{{Addr: mustAddr(t, "10.0.0.2"), Port: 8080, Node: "node-b"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Local(node-b) = %v, want %v", got, want)
	}
	if got := lookup.Local(name, "node-c", ""); got != nil {
		t.Fatalf("Local(node-c) = %v, want nil", got)
	}
}

func TestOverlappingSlicesDoNotDuplicateBackends(t *testing.T) {
	services := []*corev1.Service{service("default", "web", "", 80)}
	endpoint := []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.1"}, NodeName: ptr.To("node-a")}}
	ports := []discoveryv1.EndpointPort{{Name: ptr.To(""), Port: ptr.To(int32(8080))}}
	slices := []discoveryv1.EndpointSlice{
		slice("default", "web", "web-abc", ports, endpoint),
		slice("default", "web", "web-def", ports, endpoint),
	}

	got := NewLookup(services, slices).Cluster(types.NamespacedName{Namespace: "default", Name: "web"}, "")
	if len(got) != 1 {
		t.Fatalf("Cluster() has %d backends, want 1: %v", len(got), got)
	}
}

func TestSlicesWithoutMatchingServiceOrPortAreIgnored(t *testing.T) {
	services := []*corev1.Service{service("default", "web", "https", 443)}
	slices := []discoveryv1.EndpointSlice{
		slice("default", "other", "other-abc",
			[]discoveryv1.EndpointPort{{Name: ptr.To("https"), Port: ptr.To(int32(8443))}},
			[]discoveryv1.Endpoint{{Addresses: []string{"10.0.0.9"}}}),
		slice("default", "web", "web-abc",
			[]discoveryv1.EndpointPort{{Name: ptr.To("http"), Port: ptr.To(int32(8080))}},
			[]discoveryv1.Endpoint{{Addresses: []string{"10.0.0.5"}}}),
	}

	if got := NewLookup(services, slices).Cluster(types.NamespacedName{Namespace: "default", Name: "web"}, ""); got != nil {
		t.Fatalf("Cluster() = %v, want nil", got)
	}
}

func TestMultiPortServiceResolvesEachPortToItsOwnTarget(t *testing.T) {
	ingress := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ingress", Name: "ingress"},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{
				{Name: "web", Port: 80},
				{Name: "websecure", Port: 443},
			},
		},
	}
	slices := []discoveryv1.EndpointSlice{slice("ingress", "ingress", "ingress-abc",
		[]discoveryv1.EndpointPort{
			{Name: ptr.To("web"), Port: ptr.To(int32(8080))},
			{Name: ptr.To("websecure"), Port: ptr.To(int32(8443))},
		},
		[]discoveryv1.Endpoint{
			{Addresses: []string{"10.0.0.5"}, NodeName: ptr.To("node-a")},
		},
	)}
	lookup := NewLookup([]*corev1.Service{ingress}, slices)
	name := types.NamespacedName{Namespace: "ingress", Name: "ingress"}

	web := lookup.Cluster(name, "web")
	wantWeb := []domain.Backend{{Addr: mustAddr(t, "10.0.0.5"), Port: 8080, Node: "node-a"}}
	if !reflect.DeepEqual(web, wantWeb) {
		t.Fatalf("Cluster(web) = %v, want %v", web, wantWeb)
	}
	websecure := lookup.Cluster(name, "websecure")
	wantWebsecure := []domain.Backend{{Addr: mustAddr(t, "10.0.0.5"), Port: 8443, Node: "node-a"}}
	if !reflect.DeepEqual(websecure, wantWebsecure) {
		t.Fatalf("Cluster(websecure) = %v, want %v", websecure, wantWebsecure)
	}
}
