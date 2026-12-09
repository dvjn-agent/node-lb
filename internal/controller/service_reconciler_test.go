package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/dvjn/node-lb/internal/domain"
	"github.com/dvjn/node-lb/internal/endpoints"
)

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

func lbNode() *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "node-a",
			Annotations: map[string]string{"node-lb.dvjn.dev/group.default": "203.0.113.141"},
		},
		Status: corev1.NodeStatus{Conditions: readyConditions(), Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeExternalIP, Address: "203.0.113.141"},
		}},
	}
}

func lbService(name string, created time.Time, uid string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "default",
			Name:              name,
			UID:               types.UID(uid),
			CreationTimestamp: metav1.NewTime(created),
		},
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeLoadBalancer,
			Ports: []corev1.ServicePort{{Port: 443, Protocol: corev1.ProtocolTCP}},
		},
	}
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

func newReconciler(t *testing.T, recorder record.EventRecorder, objects ...client.Object) *ServiceReconciler {
	t.Helper()
	fakeClient := fake.NewClientBuilder().
		WithScheme(newScheme(t)).
		WithObjects(objects...).
		WithStatusSubresource(&corev1.Service{}).
		Build()
	return &ServiceReconciler{Client: fakeClient, Recorder: recorder}
}

func runReconcile(t *testing.T, reconciler *ServiceReconciler) {
	t.Helper()
	if _, err := reconciler.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
}

func serviceIngress(t *testing.T, reconciler *ServiceReconciler, name string) []string {
	t.Helper()
	var service corev1.Service
	if err := reconciler.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, &service); err != nil {
		t.Fatalf("getting service %s: %v", name, err)
	}
	var addresses []string
	for _, ingress := range service.Status.LoadBalancer.Ingress {
		addresses = append(addresses, ingress.IP)
	}
	return addresses
}

func drainEvents(recorder *record.FakeRecorder) []string {
	var events []string
	for {
		select {
		case event := <-recorder.Events:
			events = append(events, event)
		default:
			return events
		}
	}
}

func serviceObject(t *testing.T, reconciler *ServiceReconciler, name string) *corev1.Service {
	t.Helper()
	var service corev1.Service
	if err := reconciler.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, &service); err != nil {
		t.Fatalf("getting service %s: %v", name, err)
	}
	return &service
}

func TestWinnerGetsStatusIngressAndBoundAnnotation(t *testing.T) {
	recorder := record.NewFakeRecorder(32)
	reconciler := newReconciler(t, recorder,
		lbNode(),
		lbService("web", time.Unix(1000, 0), "uid-web"),
		readySlice("web"),
	)

	runReconcile(t, reconciler)

	got := serviceIngress(t, reconciler, "web")
	if len(got) != 1 || got[0] != "203.0.113.141" {
		t.Fatalf("ingress = %v, want [203.0.113.141]", got)
	}
	if bound := serviceObject(t, reconciler, "web").Annotations[domain.BoundAnnotation]; bound != "203.0.113.141/TCP/443" {
		t.Fatalf("bound annotation = %q, want 203.0.113.141/TCP/443", bound)
	}
}

func TestConflictClearsLoserStatusAndEmitsEvent(t *testing.T) {
	winner := lbService("older", time.Unix(1000, 0), "uid-older")
	loser := lbService("younger", time.Unix(2000, 0), "uid-younger")
	loser.Annotations = map[string]string{domain.BoundAnnotation: "198.51.100.9/TCP/443"}
	loser.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "198.51.100.9"}}

	recorder := record.NewFakeRecorder(32)
	reconciler := newReconciler(t, recorder,
		lbNode(), winner, loser, readySlice("older"), readySlice("younger"),
	)

	runReconcile(t, reconciler)

	if got := serviceIngress(t, reconciler, "older"); len(got) != 1 || got[0] != "203.0.113.141" {
		t.Fatalf("winner ingress = %v, want [203.0.113.141]", got)
	}
	if got := serviceIngress(t, reconciler, "younger"); got != nil {
		t.Fatalf("loser ingress = %v, want empty", got)
	}

	conflictSeen := false
	for _, event := range drainEvents(recorder) {
		if strings.Contains(event, "AddressConflict") && strings.Contains(event, "default/older") {
			conflictSeen = true
		}
	}
	if !conflictSeen {
		t.Fatal("no AddressConflict event naming the owner was recorded")
	}
}

func TestOwnershipIsStickyAcrossReconciles(t *testing.T) {
	incumbent := lbService("incumbent", time.Unix(2000, 0), "uid-incumbent")
	incumbent.Annotations = map[string]string{domain.BoundAnnotation: "203.0.113.141/TCP/443"}
	incumbent.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "203.0.113.141"}}
	challenger := lbService("challenger", time.Unix(1000, 0), "uid-challenger")

	recorder := record.NewFakeRecorder(64)
	reconciler := newReconciler(t, recorder,
		lbNode(), incumbent, challenger, readySlice("incumbent"), readySlice("challenger"),
	)

	runReconcile(t, reconciler)
	runReconcile(t, reconciler)

	if got := serviceIngress(t, reconciler, "incumbent"); len(got) != 1 || got[0] != "203.0.113.141" {
		t.Fatalf("incumbent ingress = %v, want [203.0.113.141]", got)
	}
	if got := serviceIngress(t, reconciler, "challenger"); got != nil {
		t.Fatalf("challenger ingress = %v, want empty", got)
	}
}

func TestPendingServiceGetsPendingEvent(t *testing.T) {
	recorder := record.NewFakeRecorder(32)
	reconciler := newReconciler(t, recorder,
		lbNode(),
		lbService("web", time.Unix(1000, 0), "uid-web"),
	)

	runReconcile(t, reconciler)

	if got := serviceIngress(t, reconciler, "web"); got != nil {
		t.Fatalf("ingress = %v, want empty", got)
	}
	pendingSeen := false
	for _, event := range drainEvents(recorder) {
		if strings.Contains(event, "Pending") {
			pendingSeen = true
		}
	}
	if !pendingSeen {
		t.Fatal("no Pending event was recorded")
	}
}

func TestInvalidGroupAddressEmitsNodeEvent(t *testing.T) {
	node := lbNode()
	node.Annotations["node-lb.dvjn.dev/group.default"] = "203.0.113.141,not-an-ip"

	recorder := record.NewFakeRecorder(32)
	reconciler := newReconciler(t, recorder, node,
		lbService("web", time.Unix(1000, 0), "uid-web"), readySlice("web"))

	runReconcile(t, reconciler)

	invalidSeen := false
	for _, event := range drainEvents(recorder) {
		if strings.Contains(event, "InvalidGroupAddress") && strings.Contains(event, "not-an-ip") {
			invalidSeen = true
		}
	}
	if !invalidSeen {
		t.Fatal("no InvalidGroupAddress event was recorded")
	}
}

func TestForeignStatusIsLeftUntouchedWhenInert(t *testing.T) {
	service := lbService("web", time.Unix(1000, 0), "uid-web")
	service.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "198.51.100.9"}}

	recorder := record.NewFakeRecorder(32)
	reconciler := newReconciler(t, recorder, lbNode(), service)

	runReconcile(t, reconciler)

	if got := serviceIngress(t, reconciler, "web"); len(got) != 1 || got[0] != "198.51.100.9" {
		t.Fatalf("foreign ingress = %v, want [198.51.100.9] untouched", got)
	}
}

func TestExistingOwnersComeFromBoundAnnotationOnly(t *testing.T) {
	service := lbService("web", time.Unix(1000, 0), "uid-web")
	service.Spec.Ports = append(service.Spec.Ports, corev1.ServicePort{Port: 8080, Protocol: corev1.ProtocolTCP})
	service.Annotations = map[string]string{domain.BoundAnnotation: "203.0.113.141/TCP/443"}
	service.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "203.0.113.141"}}

	owners, conflicts := ExistingOwners([]*corev1.Service{service})

	if len(conflicts) != 0 {
		t.Fatalf("conflicts = %v, want none", conflicts)
	}
	if len(owners) != 1 {
		t.Fatalf("owners = %v, want exactly the annotated key", owners)
	}
	for key := range owners {
		if key.Port != 443 {
			t.Fatalf("owned port = %d, want 443", key.Port)
		}
	}
}

func TestBoundAnnotationConflictPrefersOlderService(t *testing.T) {
	older := lbService("older", time.Unix(1000, 0), "uid-older")
	older.Annotations = map[string]string{domain.BoundAnnotation: "203.0.113.141/TCP/443"}
	younger := lbService("younger", time.Unix(2000, 0), "uid-younger")
	younger.Annotations = map[string]string{domain.BoundAnnotation: "203.0.113.141/TCP/443"}

	owners, conflicts := ExistingOwners([]*corev1.Service{younger, older})

	olderName := types.NamespacedName{Namespace: "default", Name: "older"}
	youngerName := types.NamespacedName{Namespace: "default", Name: "younger"}
	if len(owners) != 1 {
		t.Fatalf("owners = %v, want one", owners)
	}
	for _, owner := range owners {
		if owner != olderName {
			t.Fatalf("owner = %v, want %v", owner, olderName)
		}
	}
	if len(conflicts) != 1 || conflicts[0].Dropped != youngerName || conflicts[0].Kept != olderName {
		t.Fatalf("conflicts = %v, want younger dropped in favor of older", conflicts)
	}
}

func TestEventsAreEmittedOnlyOnStateTransition(t *testing.T) {
	recorder := record.NewFakeRecorder(64)
	reconciler := newReconciler(t, recorder,
		lbNode(),
		lbService("web", time.Unix(1000, 0), "uid-web"),
	)

	runReconcile(t, reconciler)
	runReconcile(t, reconciler)
	runReconcile(t, reconciler)

	pendingCount := 0
	for _, event := range drainEvents(recorder) {
		if strings.Contains(event, "Pending") {
			pendingCount++
		}
	}
	if pendingCount != 1 {
		t.Fatalf("Pending emitted %d times across three reconciles, want 1", pendingCount)
	}
}

func TestInvalidGroupAddressEventIsNotRepeated(t *testing.T) {
	node := lbNode()
	node.Annotations["node-lb.dvjn.dev/group.default"] = "203.0.113.141,not-an-ip"

	recorder := record.NewFakeRecorder(64)
	reconciler := newReconciler(t, recorder, node,
		lbService("web", time.Unix(1000, 0), "uid-web"), readySlice("web"))

	runReconcile(t, reconciler)
	runReconcile(t, reconciler)

	invalidCount := 0
	for _, event := range drainEvents(recorder) {
		if strings.Contains(event, "InvalidGroupAddress") {
			invalidCount++
		}
	}
	if invalidCount != 1 {
		t.Fatalf("InvalidGroupAddress emitted %d times across two reconciles, want 1", invalidCount)
	}
}

func TestMapSliceToServiceIgnoresNonLoadBalancerServices(t *testing.T) {
	clusterIP := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "internal-only"},
		Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP},
	}
	recorder := record.NewFakeRecorder(8)
	reconciler := newReconciler(t, recorder, clusterIP,
		lbService("web", time.Unix(1000, 0), "uid-web"))

	if got := reconciler.mapSliceToService(context.Background(), readySlice("internal-only")); got != nil {
		t.Fatalf("ClusterIP slice enqueued %v, want nothing", got)
	}
	if got := reconciler.mapSliceToService(context.Background(), readySlice("web")); len(got) != 1 {
		t.Fatalf("LoadBalancer slice enqueued %v, want one request", got)
	}
	if got := reconciler.mapSliceToService(context.Background(), readySlice("missing")); len(got) != 1 {
		t.Fatalf("slice with missing Service enqueued %v, want one request", got)
	}
}

func TestNodePredicateIgnoresHeartbeatUpdates(t *testing.T) {
	predicateFuncs := NodeChangePredicate()

	before := lbNode()
	heartbeat := lbNode()
	heartbeat.ResourceVersion = "2"
	if predicateFuncs.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: heartbeat}) {
		t.Fatal("heartbeat update must not trigger a reconcile")
	}

	annotated := lbNode()
	annotated.Annotations["node-lb.dvjn.dev/group.internal"] = "100.64.0.2"
	if !predicateFuncs.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: annotated}) {
		t.Fatal("annotation change must trigger a reconcile")
	}

	readdressed := lbNode()
	readdressed.Status.Addresses = append(readdressed.Status.Addresses,
		corev1.NodeAddress{Type: corev1.NodeExternalIP, Address: "198.51.100.9"})
	if !predicateFuncs.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: readdressed}) {
		t.Fatal("status address change must trigger a reconcile")
	}
}

func TestForeignStatusOnAnnotatedAddressIsLeftUntouched(t *testing.T) {
	service := lbService("web", time.Unix(1000, 0), "uid-web")
	service.Labels = map[string]string{domain.GroupLabel: "nonexistent"}
	service.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "203.0.113.141"}}

	reconciler := newReconciler(t, record.NewFakeRecorder(32), lbNode(), service, readySlice("web"))

	runReconcile(t, reconciler)

	if got := serviceIngress(t, reconciler, "web"); len(got) != 1 || got[0] != "203.0.113.141" {
		t.Fatalf("foreign ingress on an annotated address = %v, want [203.0.113.141] untouched", got)
	}
	if _, bound := serviceObject(t, reconciler, "web").Annotations[domain.BoundAnnotation]; bound {
		t.Fatal("a Service we never bound gained a bound annotation")
	}
}

func TestServiceLeavingLoadBalancerIsReleased(t *testing.T) {
	service := lbService("web", time.Unix(1000, 0), "uid-web")
	service.Spec.Type = corev1.ServiceTypeClusterIP
	service.Annotations = map[string]string{domain.BoundAnnotation: "203.0.113.141/TCP/443"}
	service.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "203.0.113.141"}}

	reconciler := newReconciler(t, record.NewFakeRecorder(32), lbNode(), service, readySlice("web"))

	runReconcile(t, reconciler)

	if got := serviceIngress(t, reconciler, "web"); len(got) != 0 {
		t.Fatalf("released service still advertises %v, want nothing", got)
	}
	if _, bound := serviceObject(t, reconciler, "web").Annotations[domain.BoundAnnotation]; bound {
		t.Fatal("released service kept its bound annotation")
	}
}

func TestForeignLoadBalancerClassIsReleased(t *testing.T) {
	service := lbService("web", time.Unix(1000, 0), "uid-web")
	service.Spec.LoadBalancerClass = ptr.To("other.example/lb")
	service.Annotations = map[string]string{domain.BoundAnnotation: "203.0.113.141/TCP/443"}
	service.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "203.0.113.141"}}

	reconciler := newReconciler(t, record.NewFakeRecorder(32), lbNode(), service, readySlice("web"))

	runReconcile(t, reconciler)

	if got := serviceIngress(t, reconciler, "web"); len(got) != 0 {
		t.Fatalf("service handed to another implementation still advertises %v", got)
	}
	if _, bound := serviceObject(t, reconciler, "web").Annotations[domain.BoundAnnotation]; bound {
		t.Fatal("service handed to another implementation kept its bound annotation")
	}
}

const configuredClass = "node-lb.dvjn.dev/loadbalancer"

func TestConfiguredClassServesOnlyItsOwnServices(t *testing.T) {
	matching := lbService("web-classed", time.Unix(1000, 0), "uid-classed")
	matching.Spec.LoadBalancerClass = ptr.To(configuredClass)
	classless := lbService("web-classless", time.Unix(2000, 0), "uid-classless")

	reconciler := newReconciler(t, record.NewFakeRecorder(32),
		lbNode(), matching, classless, readySlice("web-classed"), readySlice("web-classless"))
	reconciler.LoadBalancerClass = configuredClass

	runReconcile(t, reconciler)

	if got := serviceIngress(t, reconciler, "web-classed"); len(got) != 1 || got[0] != "203.0.113.141" {
		t.Fatalf("service naming the configured class advertises %v, want 203.0.113.141", got)
	}
	if got := serviceIngress(t, reconciler, "web-classless"); len(got) != 0 {
		t.Fatalf("classless service advertises %v under a configured class, want nothing", got)
	}
	if _, bound := serviceObject(t, reconciler, "web-classless").Annotations[domain.BoundAnnotation]; bound {
		t.Fatal("classless service was claimed by a class-mode deployment")
	}
}

func TestServiceLeavingConfiguredClassIsReleased(t *testing.T) {
	leaving := lbService("web", time.Unix(1000, 0), "uid-web")
	leaving.Annotations = map[string]string{domain.BoundAnnotation: "203.0.113.141/TCP/443"}
	leaving.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "203.0.113.141"}}

	waiting := lbService("waiting", time.Unix(2000, 0), "uid-waiting")
	waiting.Spec.LoadBalancerClass = ptr.To(configuredClass)

	reconciler := newReconciler(t, record.NewFakeRecorder(32),
		lbNode(), leaving, waiting, readySlice("web"), readySlice("waiting"))
	reconciler.LoadBalancerClass = configuredClass

	runReconcile(t, reconciler)

	if got := serviceIngress(t, reconciler, "web"); len(got) != 0 {
		t.Fatalf("service outside the configured class still advertises %v", got)
	}
	if _, bound := serviceObject(t, reconciler, "web").Annotations[domain.BoundAnnotation]; bound {
		t.Fatal("service outside the configured class kept its bound annotation")
	}

	runReconcile(t, reconciler)
	if got := serviceIngress(t, reconciler, "waiting"); len(got) != 1 || got[0] != "203.0.113.141" {
		t.Fatalf("waiting service advertises %v, want the released 203.0.113.141", got)
	}
}

func TestReleasedAddressIsClaimedByAnotherService(t *testing.T) {
	leaving := lbService("leaving", time.Unix(1000, 0), "uid-leaving")
	leaving.Spec.Type = corev1.ServiceTypeClusterIP
	leaving.Annotations = map[string]string{domain.BoundAnnotation: "203.0.113.141/TCP/443"}
	leaving.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "203.0.113.141"}}
	waiting := lbService("waiting", time.Unix(2000, 0), "uid-waiting")

	reconciler := newReconciler(t, record.NewFakeRecorder(32), lbNode(),
		leaving, waiting, readySlice("leaving"), readySlice("waiting"))

	runReconcile(t, reconciler)

	if got := serviceIngress(t, reconciler, "waiting"); len(got) != 1 || got[0] != "203.0.113.141" {
		t.Fatalf("waiting service ingress = %v, want the released address", got)
	}
}

func TestServicePredicateCatchesLoadBalancerRemoval(t *testing.T) {
	predicateFuncs := LoadBalancerServicePredicate()

	loadBalancer := lbService("web", time.Unix(1000, 0), "uid-web")
	clusterIP := lbService("web", time.Unix(1000, 0), "uid-web")
	clusterIP.Spec.Type = corev1.ServiceTypeClusterIP

	if !predicateFuncs.Update(event.UpdateEvent{ObjectOld: loadBalancer, ObjectNew: clusterIP}) {
		t.Fatal("LoadBalancer to ClusterIP must trigger a reconcile, or its rules stay programmed")
	}
	if !predicateFuncs.Update(event.UpdateEvent{ObjectOld: clusterIP, ObjectNew: loadBalancer}) {
		t.Fatal("ClusterIP to LoadBalancer must trigger a reconcile")
	}
	if predicateFuncs.Update(event.UpdateEvent{ObjectOld: clusterIP, ObjectNew: clusterIP}) {
		t.Fatal("a Service that was never a LoadBalancer must not trigger a reconcile")
	}
	if !predicateFuncs.Create(event.CreateEvent{Object: loadBalancer}) {
		t.Fatal("creating a LoadBalancer must trigger a reconcile")
	}
	if predicateFuncs.Create(event.CreateEvent{Object: clusterIP}) {
		t.Fatal("creating a ClusterIP must not trigger a reconcile")
	}
}

func readyConditions() []corev1.NodeCondition {
	return []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
}

func TestIngressUsesProxyIPMode(t *testing.T) {
	reconciler := newReconciler(t, record.NewFakeRecorder(32),
		lbNode(),
		lbService("web", time.Unix(1000, 0), "uid-web"),
		readySlice("web"),
	)

	runReconcile(t, reconciler)

	ingress := serviceObject(t, reconciler, "web").Status.LoadBalancer.Ingress
	if len(ingress) != 1 || ingress[0].IPMode == nil || *ingress[0].IPMode != corev1.LoadBalancerIPModeProxy {
		t.Fatalf("ingress = %+v, want one entry with ipMode Proxy", ingress)
	}
}

func TestVIPModeIngressIsRewrittenToProxy(t *testing.T) {
	service := lbService("web", time.Unix(1000, 0), "uid-web")
	service.Annotations = map[string]string{domain.BoundAnnotation: "203.0.113.141/TCP/443"}
	service.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "203.0.113.141"}}
	reconciler := newReconciler(t, record.NewFakeRecorder(32), lbNode(), service, readySlice("web"))

	runReconcile(t, reconciler)

	ingress := serviceObject(t, reconciler, "web").Status.LoadBalancer.Ingress
	if len(ingress) != 1 || ingress[0].IPMode == nil || *ingress[0].IPMode != corev1.LoadBalancerIPModeProxy {
		t.Fatalf("ingress = %+v, want the existing entry upgraded to ipMode Proxy", ingress)
	}
}

func TestTranslatedAddressIsAdvertised(t *testing.T) {
	node := lbNode()
	node.Annotations["node-lb.dvjn.dev/group.default"] = "203.0.113.141@10.0.0.23"
	reconciler := newReconciler(t, record.NewFakeRecorder(32),
		node,
		lbService("web", time.Unix(1000, 0), "uid-web"),
		readySlice("web"),
	)

	runReconcile(t, reconciler)

	if got := serviceIngress(t, reconciler, "web"); len(got) != 1 || got[0] != "203.0.113.141" {
		t.Fatalf("ingress = %v, want the advertised 203.0.113.141", got)
	}
	if bound := serviceObject(t, reconciler, "web").Annotations[domain.BoundAnnotation]; bound != "203.0.113.141/TCP/443" {
		t.Fatalf("bound annotation = %q, want the advertised address", bound)
	}
}

func TestIneligibleNodeAddressesAreWithdrawn(t *testing.T) {
	cases := map[string]func(*corev1.Node){
		"cordoned":  func(n *corev1.Node) { n.Spec.Unschedulable = true },
		"not ready": func(n *corev1.Node) { n.Status.Conditions[0].Status = corev1.ConditionUnknown },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			recorder := record.NewFakeRecorder(32)
			node := lbNode()
			reconciler := newReconciler(t, recorder, node,
				lbService("web", time.Unix(1000, 0), "uid-web"),
				readySlice("web"),
			)
			runReconcile(t, reconciler)
			if got := serviceIngress(t, reconciler, "web"); len(got) != 1 {
				t.Fatalf("ingress before = %v, want one address", got)
			}
			drainEvents(recorder)

			var current corev1.Node
			if err := reconciler.Get(context.Background(), types.NamespacedName{Name: node.Name}, &current); err != nil {
				t.Fatal(err)
			}
			mutate(&current)
			status := current.Status
			if err := reconciler.Update(context.Background(), &current); err != nil {
				t.Fatal(err)
			}
			current.Status = status
			if err := reconciler.Status().Update(context.Background(), &current); err != nil {
				t.Fatal(err)
			}
			runReconcile(t, reconciler)

			if got := serviceIngress(t, reconciler, "web"); len(got) != 0 {
				t.Fatalf("ingress after = %v, want none", got)
			}
			events := drainEvents(recorder)
			found := false
			for _, event := range events {
				found = found || strings.Contains(event, "AddressesWithdrawn")
			}
			if !found {
				t.Fatalf("events = %v, want an AddressesWithdrawn event", events)
			}
			runReconcile(t, reconciler)
			if repeated := drainEvents(recorder); len(repeated) != 0 {
				t.Fatalf("unchanged state repeated events: %v", repeated)
			}
		})
	}
}

func TestNodePredicateTriggersOnEligibilityChanges(t *testing.T) {
	predicateFuncs := NodeChangePredicate()
	before := lbNode()
	changes := map[string]func(*corev1.Node){
		"cordon":    func(n *corev1.Node) { n.Spec.Unschedulable = true },
		"not ready": func(n *corev1.Node) { n.Status.Conditions[0].Status = corev1.ConditionFalse },
	}
	for name, change := range changes {
		after := lbNode()
		change(after)
		if !predicateFuncs.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}) {
			t.Errorf("%s must trigger a reconcile", name)
		}
	}

	heartbeat := lbNode()
	heartbeat.Status.Conditions[0].LastHeartbeatTime = metav1.Now()
	if predicateFuncs.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: heartbeat}) {
		t.Error("a Ready heartbeat without a status change must not trigger a reconcile")
	}
}
