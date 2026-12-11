package forwarder

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/dvjn/node-lb/internal/domain"
	"github.com/dvjn/node-lb/internal/endpoints"
)

type recordingNFT struct {
	lastBindings []domain.Binding
	syncCount    int
}

func (r *recordingNFT) Sync(_ context.Context, bindings []domain.Binding) error {
	r.lastBindings = bindings
	r.syncCount++
	return nil
}

func newScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("adding corev1 to scheme: %v", err)
	}
	if err := discoveryv1.AddToScheme(scheme); err != nil {
		t.Fatalf("adding discoveryv1 to scheme: %v", err)
	}
	return scheme
}

func dualAddressNode() *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "node-a",
			Annotations: map[string]string{"node-lb.dvjn.dev/group.default": "203.0.113.141,198.51.100.9"},
		},
		Status: corev1.NodeStatus{Conditions: readyConditions(), Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeExternalIP, Address: "203.0.113.141"},
			{Type: corev1.NodeExternalIP, Address: "198.51.100.9"},
		}},
	}
}

func lbService(name string, ingressIPs ...string) *corev1.Service {
	var bound []string
	for _, ip := range ingressIPs {
		bound = append(bound, ip+"/TCP/443")
	}
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name,
			Annotations: map[string]string{domain.BoundAnnotation: strings.Join(bound, ",")}},
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeLoadBalancer,
			Ports: []corev1.ServicePort{{Port: 443, Protocol: corev1.ProtocolTCP}},
		},
	}
	for _, ip := range ingressIPs {
		service.Status.LoadBalancer.Ingress = append(service.Status.LoadBalancer.Ingress, corev1.LoadBalancerIngress{IP: ip})
	}
	return service
}

func readySlice(serviceName string) *discoveryv1.EndpointSlice {
	return &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      serviceName + "-abc",
			Labels:    map[string]string{endpoints.ServiceNameLabel: serviceName},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: ptr.To(""), Port: ptr.To(int32(8443))}},
		Endpoints: []discoveryv1.Endpoint{
			{Addresses: []string{"10.0.0.5"}, NodeName: ptr.To("node-a")},
		},
	}
}

func newReconciler(t *testing.T, nftables *recordingNFT, objects ...client.Object) *Reconciler {
	t.Helper()
	fakeClient := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objects...).Build()
	return &Reconciler{Client: fakeClient, NodeName: "node-a", NFT: nftables}
}

func runReconcile(t *testing.T, reconciler *Reconciler) {
	t.Helper()
	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
}

func TestOnlyAdvertisedAddressesAreProgrammed(t *testing.T) {
	nftables := &recordingNFT{}
	reconciler := newReconciler(t, nftables,
		dualAddressNode(),
		lbService("web", "203.0.113.141"),
		readySlice("web"),
	)

	runReconcile(t, reconciler)

	if len(nftables.lastBindings) != 1 {
		t.Fatalf("bindings = %v, want exactly one", nftables.lastBindings)
	}
	if got := nftables.lastBindings[0].Key.Addr.String(); got != "203.0.113.141" {
		t.Fatalf("bound address = %s, want 203.0.113.141", got)
	}
}

func TestServiceWithoutStatusProgramsNothing(t *testing.T) {
	nftables := &recordingNFT{}
	reconciler := newReconciler(t, nftables,
		dualAddressNode(),
		lbService("web"),
		readySlice("web"),
	)

	runReconcile(t, reconciler)

	if nftables.syncCount != 1 {
		t.Fatalf("syncCount = %d, want 1 (sync still runs, for table GC)", nftables.syncCount)
	}
	if len(nftables.lastBindings) != 0 {
		t.Fatalf("bindings = %v, want none", nftables.lastBindings)
	}
}

func TestBindingsForOtherNodesAreExcluded(t *testing.T) {
	otherNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "node-b",
			Annotations: map[string]string{"node-lb.dvjn.dev/group.default": "192.0.2.7"},
		},
		Status: corev1.NodeStatus{Conditions: readyConditions(), Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeExternalIP, Address: "192.0.2.7"},
		}},
	}

	nftables := &recordingNFT{}
	reconciler := newReconciler(t, nftables,
		dualAddressNode(), otherNode,
		lbService("web", "203.0.113.141", "192.0.2.7", "198.51.100.9"),
		readySlice("web"),
	)

	runReconcile(t, reconciler)

	for _, binding := range nftables.lastBindings {
		if binding.Node != "node-a" {
			t.Fatalf("binding for foreign node: %+v", binding)
		}
		if got := binding.Key.Addr.String(); got == "192.0.2.7" {
			t.Fatalf("node-a received node-b's address: %+v", binding)
		}
	}
	if len(nftables.lastBindings) != 2 {
		t.Fatalf("bindings = %v, want the two node-a addresses", nftables.lastBindings)
	}
}

func TestBoundAnnotationDrivesOwnershipInForwarder(t *testing.T) {
	incumbent := lbService("incumbent", "203.0.113.141")
	incumbent.CreationTimestamp = metav1.NewTime(time.Unix(2000, 0))
	incumbent.UID = "uid-incumbent"
	incumbent.Annotations = map[string]string{domain.BoundAnnotation: "203.0.113.141/TCP/443"}
	challenger := lbService("challenger")
	challenger.CreationTimestamp = metav1.NewTime(time.Unix(1000, 0))
	challenger.UID = "uid-challenger"

	nftables := &recordingNFT{}
	reconciler := newReconciler(t, nftables,
		dualAddressNode(), incumbent, challenger,
		readySlice("incumbent"), readySlice("challenger"),
	)

	runReconcile(t, reconciler)

	if len(nftables.lastBindings) != 1 {
		t.Fatalf("bindings = %v, want exactly the incumbent's", nftables.lastBindings)
	}
	if got := nftables.lastBindings[0].Service.Name; got != "incumbent" {
		t.Fatalf("bound service = %s, want incumbent", got)
	}
}

func TestStatusWithoutBoundAnnotationProgramsNothing(t *testing.T) {
	foreignOwned := lbService("web", "203.0.113.141")
	delete(foreignOwned.Annotations, domain.BoundAnnotation)

	nftables := &recordingNFT{}
	reconciler := newReconciler(t, nftables, dualAddressNode(), foreignOwned, readySlice("web"))

	runReconcile(t, reconciler)

	if len(nftables.lastBindings) != 0 {
		t.Fatalf("bindings = %v, want none for a Service we do not own", nftables.lastBindings)
	}
}

func TestOnlyBoundAddressesAreProgrammed(t *testing.T) {
	service := lbService("web", "203.0.113.141", "198.51.100.9")
	service.Annotations = map[string]string{domain.BoundAnnotation: "203.0.113.141/TCP/443"}

	nftables := &recordingNFT{}
	reconciler := newReconciler(t, nftables, dualAddressNode(), service, readySlice("web"))

	runReconcile(t, reconciler)

	if len(nftables.lastBindings) != 1 {
		t.Fatalf("bindings = %v, want exactly the bound address", nftables.lastBindings)
	}
	if got := nftables.lastBindings[0].Key.Addr.String(); got != "203.0.113.141" {
		t.Fatalf("bound address = %s, want 203.0.113.141", got)
	}
}

func TestBoundAddressWithoutStatusIsWithheld(t *testing.T) {
	service := lbService("web")
	service.Annotations = map[string]string{domain.BoundAnnotation: "203.0.113.141/TCP/443"}

	nftables := &recordingNFT{}
	reconciler := newReconciler(t, nftables, dualAddressNode(), service, readySlice("web"))

	runReconcile(t, reconciler)

	if len(nftables.lastBindings) != 0 {
		t.Fatalf("bindings = %v, want none until the address is advertised", nftables.lastBindings)
	}
}

func readyConditions() []corev1.NodeCondition {
	return []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
}

func TestIneligibleNodeIsNotProgrammed(t *testing.T) {
	node := dualAddressNode()
	node.Spec.Unschedulable = true
	nftables := &recordingNFT{}
	reconciler := newReconciler(t, nftables, node, lbService("web", "203.0.113.141"), readySlice("web"))

	runReconcile(t, reconciler)

	if len(nftables.lastBindings) != 0 {
		t.Fatalf("bindings = %v, want none on a cordoned node", nftables.lastBindings)
	}
}

func TestTranslatedBindingCarriesLocalAddress(t *testing.T) {
	node := dualAddressNode()
	node.Annotations["node-lb.dvjn.dev/group.default"] = "203.0.113.141@10.0.0.23"
	nftables := &recordingNFT{}
	reconciler := newReconciler(t, nftables, node, lbService("web", "203.0.113.141"), readySlice("web"))

	runReconcile(t, reconciler)

	if len(nftables.lastBindings) != 1 || nftables.lastBindings[0].Local.String() != "10.0.0.23" {
		t.Fatalf("bindings = %+v, want one with local address 10.0.0.23", nftables.lastBindings)
	}
}

func TestMissingLocalAddresses(t *testing.T) {
	present := []netip.Addr{netip.MustParseAddr("10.0.0.23"), netip.MustParseAddr("100.64.0.2")}
	bindings := []domain.Binding{
		{Key: domain.PortKey{Addr: netip.MustParseAddr("203.0.113.141"), Port: 443}, Local: netip.MustParseAddr("10.0.0.23")},
		{Key: domain.PortKey{Addr: netip.MustParseAddr("203.0.113.141"), Port: 80}, Local: netip.MustParseAddr("10.0.0.23")},
		{Key: domain.PortKey{Addr: netip.MustParseAddr("198.51.100.9"), Port: 443}, Local: netip.MustParseAddr("10.0.0.99")},
		{Key: domain.PortKey{Addr: netip.MustParseAddr("100.64.0.2"), Port: 443}},
		{Key: domain.PortKey{Addr: netip.MustParseAddr("100.64.0.3"), Port: 443}},
	}
	got := MissingLocalAddresses(bindings, present)
	want := []string{"10.0.0.99", "100.64.0.3"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("missing = %v, want %v", got, want)
	}
}

type failingNFT struct{}

func (failingNFT) Sync(context.Context, []domain.Binding) error { return errors.New("nft failed") }

func TestReconcileReportsEverySyncToTheHeartbeat(t *testing.T) {
	heartbeat := &Heartbeat{}
	reconciler := newReconciler(t, &recordingNFT{}, dualAddressNode())
	reconciler.Heartbeat = heartbeat

	runReconcile(t, reconciler)
	if !heartbeat.synced {
		t.Fatal("a successful sync left the heartbeat stopped")
	}

	reconciler.NFT = failingNFT{}
	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{}); err == nil {
		t.Fatal("a failed sync reconciled without error")
	}
	if heartbeat.synced {
		t.Fatal("a failed sync left the heartbeat renewing")
	}
}
