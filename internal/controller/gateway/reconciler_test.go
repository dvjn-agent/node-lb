package gateway

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/dvjn/node-lb/internal/domain"
	"github.com/dvjn/node-lb/internal/endpoints"
	"github.com/dvjn/node-lb/internal/proxy"
	"github.com/dvjn/node-lb/internal/proxy/gatewayapi"
)

var (
	options      = gatewayapi.Options{ControllerName: gatewayapi.DefaultControllerName}
	proxyOptions = proxy.Options{Namespace: "node-lb-system"}
)

func newScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, discoveryv1.AddToScheme, gatewayv1.Install} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return scheme
}

func objects() []client.Object {
	return []client.Object{
		&gatewayv1.GatewayClass{ObjectMeta: metav1.ObjectMeta{Name: "node-lb", Generation: 1},
			Spec: gatewayv1.GatewayClassSpec{ControllerName: gatewayapi.DefaultControllerName}},
		&gatewayv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "web", Generation: 1, CreationTimestamp: metav1.NewTime(time.Unix(1, 0))},
			Spec: gatewayv1.GatewaySpec{GatewayClassName: "node-lb",
				Infrastructure: &gatewayv1.GatewayInfrastructure{Labels: map[gatewayv1.LabelKey]gatewayv1.LabelValue{domain.GroupLabel: "public"}},
				Listeners:      []gatewayv1.Listener{{Name: "http", Port: 80, Protocol: gatewayv1.HTTPProtocolType}}},
		},
		&gatewayv1.HTTPRoute{
			ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "app", Generation: 1},
			Spec: gatewayv1.HTTPRouteSpec{
				CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{Name: "web"}}},
				Hostnames:       []gatewayv1.Hostname{"app.example"},
				Rules: []gatewayv1.HTTPRouteRule{{BackendRefs: []gatewayv1.HTTPBackendRef{{BackendRef: gatewayv1.BackendRef{
					BackendObjectReference: gatewayv1.BackendObjectReference{Name: "app", Port: ptr.To(int32(80))}}}}}},
			},
		},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "app"},
			Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "http", Port: 80}}}},
		&discoveryv1.EndpointSlice{
			ObjectMeta:  metav1.ObjectMeta{Namespace: "apps", Name: "app-1", Labels: map[string]string{endpoints.ServiceNameLabel: "app"}},
			AddressType: discoveryv1.AddressTypeIPv4,
			Ports:       []discoveryv1.EndpointPort{{Name: ptr.To("http"), Port: ptr.To(int32(8080))}},
			Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.1"}}},
		},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "node-lb-system", Name: "unrelated",
			Labels: map[string]string{"app": "x"}}, Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer}},
	}
}

type writes struct {
	count  int
	failOn func(client.ObjectList) bool
}

func newClient(t *testing.T, w *writes, objs ...client.Object) client.Client {
	t.Helper()
	count := func() { w.count++ }
	return fake.NewClientBuilder().
		WithScheme(newScheme(t)).
		WithObjects(objs...).
		WithStatusSubresource(&gatewayv1.GatewayClass{}, &gatewayv1.Gateway{}, &gatewayv1.HTTPRoute{}, &corev1.Service{}).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if w.failOn != nil && w.failOn(list) {
					return errors.New("injected list failure")
				}
				return c.List(ctx, list, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				count()
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				count()
				return c.Update(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				count()
				return c.Patch(ctx, obj, patch, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				count()
				return c.Delete(ctx, obj, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				count()
				return c.SubResource(sub).Update(ctx, obj, opts...)
			},
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				count()
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			},
		}).Build()
}

func reconcile(t *testing.T, r *Reconciler) {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatalf("status reconcile: %v", err)
	}
}

func groupService(t *testing.T, c client.Client) *corev1.Service {
	t.Helper()
	var svc corev1.Service
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: proxyOptions.Namespace, Name: proxy.ServiceName("public")}, &svc); err != nil {
		t.Fatalf("group Service: %v", err)
	}
	return &svc
}

func TestStatusManagesTheGroupService(t *testing.T) {
	w := &writes{}
	c := newClient(t, w, objects()...)
	r := &Reconciler{Client: c, Options: options, Proxy: proxyOptions}
	reconcile(t, r)

	svc := groupService(t, c)
	if svc.Labels[domain.GroupLabel] != "public" || svc.Spec.ExternalTrafficPolicy != corev1.ServiceExternalTrafficPolicyLocal ||
		len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 80 {
		t.Fatalf("group Service = %+v", svc)
	}

	svc.Annotations[domain.BoundAnnotation] = "192.0.2.1/TCP/80"
	svc.Labels["stray"] = "x"
	svc.Spec.Ports[0].TargetPort.IntVal = svc.Spec.Ports[0].TargetPort.IntVal + 1
	published := svc.Spec.Ports[0].TargetPort.IntVal
	if err := c.Update(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
	var g gatewayv1.Gateway
	c.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "web"}, &g)
	g.Spec.Listeners = append(g.Spec.Listeners, gatewayv1.Listener{Name: "alt", Port: 8080, Protocol: gatewayv1.HTTPProtocolType})
	if err := c.Update(context.Background(), &g); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r)

	svc = groupService(t, c)
	if svc.Annotations[domain.BoundAnnotation] != "192.0.2.1/TCP/80" {
		t.Errorf("node-lb's bound annotation was dropped: %v", svc.Annotations)
	}
	if svc.Labels["stray"] != "" || len(svc.Spec.Ports) != 2 || svc.Spec.Ports[0].TargetPort.IntVal != published {
		t.Errorf("labels %v ports %+v, want stray label removed, 8080 added and the published port kept", svc.Labels, svc.Spec.Ports)
	}

	if err := c.Delete(context.Background(), &g); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r)
	var gone corev1.Service
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: proxyOptions.Namespace, Name: proxy.ServiceName("public")}, &gone); err == nil {
		t.Error("the group Service survived its last Gateway")
	}
	var unrelated corev1.Service
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: proxyOptions.Namespace, Name: "unrelated"}, &unrelated); err != nil {
		t.Errorf("an unmanaged Service was touched: %v", err)
	}
}

// Invariant: unchanged desired state makes no API write, so the leader never
// re-triggers itself.
func TestSecondStatusReconcileMakesNoWrites(t *testing.T) {
	w := &writes{}
	c := newClient(t, w, objects()...)
	r := &Reconciler{Client: c, Options: options, Proxy: proxyOptions}
	reconcile(t, r)
	if w.count == 0 {
		t.Fatal("the first reconcile wrote nothing")
	}

	svc := groupService(t, c)
	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "192.0.2.1"}}
	if err := c.Status().Update(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r)

	w.count = 0
	reconcile(t, r)
	if w.count != 0 {
		t.Errorf("an unchanged state made %d writes", w.count)
	}
}

func TestStatusFollowsTheGroupServiceIngress(t *testing.T) {
	w := &writes{}
	c := newClient(t, w, objects()...)
	r := &Reconciler{Client: c, Options: options, Proxy: proxyOptions}
	reconcile(t, r)

	var g gatewayv1.Gateway
	c.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "web"}, &g)
	if cond := meta.FindStatusCondition(g.Status.Conditions, "Programmed"); cond == nil || cond.Reason != "AddressNotAssigned" {
		t.Errorf("Programmed before an address = %+v", cond)
	}

	svc := groupService(t, c)
	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "192.0.2.1", IPMode: ptr.To(corev1.LoadBalancerIPModeProxy)}}
	if err := c.Status().Update(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
	reconcile(t, r)

	c.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "web"}, &g)
	if len(g.Status.Addresses) != 1 || g.Status.Addresses[0].Value != "192.0.2.1" || *g.Status.Addresses[0].Type != gatewayv1.IPAddressType {
		t.Errorf("addresses = %+v", g.Status.Addresses)
	}
	if !meta.IsStatusConditionTrue(g.Status.Conditions, "Programmed") || !meta.IsStatusConditionTrue(g.Status.Conditions, "Accepted") {
		t.Errorf("conditions = %+v", g.Status.Conditions)
	}

	var route gatewayv1.HTTPRoute
	c.Get(context.Background(), types.NamespacedName{Namespace: "apps", Name: "app"}, &route)
	if len(route.Status.Parents) != 1 || route.Status.Parents[0].ControllerName != gatewayapi.DefaultControllerName ||
		!meta.IsStatusConditionTrue(route.Status.Parents[0].Conditions, "Accepted") {
		t.Errorf("route parents = %+v", route.Status.Parents)
	}
	var class gatewayv1.GatewayClass
	c.Get(context.Background(), types.NamespacedName{Name: "node-lb"}, &class)
	if !meta.IsStatusConditionTrue(class.Status.Conditions, "Accepted") {
		t.Errorf("class conditions = %+v", class.Status.Conditions)
	}
}

// Invariant: a failed List aborts the reconcile before any write.
func TestFailedListMakesNoWrites(t *testing.T) {
	w := &writes{failOn: func(list client.ObjectList) bool { _, ok := list.(*corev1.SecretList); return ok }}
	r := &Reconciler{Client: newClient(t, w, objects()...), Options: options, Proxy: proxyOptions}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err == nil {
		t.Error("reconcile reported success after a failed List")
	}
	if w.count != 0 {
		t.Errorf("a partial view made %d writes", w.count)
	}
}

func TestReconcileCreatesAMissingClass(t *testing.T) {
	w := &writes{}
	c := newClient(t, w, objects()[1:]...)
	r := &Reconciler{Client: c, Options: options, Proxy: proxyOptions, ClassName: gatewayapi.DefaultClassName}
	reconcile(t, r)
	var class gatewayv1.GatewayClass
	if err := c.Get(context.Background(), types.NamespacedName{Name: "node-lb"}, &class); err != nil {
		t.Fatalf("GatewayClass node-lb: %v", err)
	}
	if class.Spec.ControllerName != gatewayapi.DefaultControllerName || w.count != 1 {
		t.Errorf("class controller %q after %d writes, want ours after exactly the create", class.Spec.ControllerName, w.count)
	}

	reconcile(t, r)
	groupService(t, c)
}

// Invariant: the controller never takes over a class another controller
// owns, even under the name it would create.
func TestReconcileLeavesAForeignClassAlone(t *testing.T) {
	foreign := &gatewayv1.GatewayClass{ObjectMeta: metav1.ObjectMeta{Name: "node-lb", Generation: 1},
		Spec: gatewayv1.GatewayClassSpec{ControllerName: "example.com/other"}}
	w := &writes{}
	c := newClient(t, w, append([]client.Object{foreign}, objects()[1:]...)...)
	r := &Reconciler{Client: c, Options: options, Proxy: proxyOptions, ClassName: gatewayapi.DefaultClassName}
	reconcile(t, r)

	var class gatewayv1.GatewayClass
	c.Get(context.Background(), types.NamespacedName{Name: "node-lb"}, &class)
	if class.Spec.ControllerName != "example.com/other" || len(class.Status.Conditions) != 0 {
		t.Errorf("foreign class = %+v", class)
	}
	var svc corev1.Service
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: proxyOptions.Namespace, Name: proxy.ServiceName("public")}, &svc); err == nil {
		t.Error("a Gateway of a foreign class got a group Service")
	}
}
