package cluster

import (
	"context"
	"errors"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func newClient(t *testing.T, failOn client.ObjectList, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, discoveryv1.AddToScheme, AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if failOn != nil && reflect.TypeOf(list) == reflect.TypeOf(failOn) {
					return errors.New("injected list failure")
				}
				return c.List(ctx, list, opts...)
			},
		}).Build()
}

func TestReadListsEveryKind(t *testing.T) {
	meta := func(namespace, name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: namespace, Name: name}
	}
	c := newClient(t, nil,
		&gatewayv1.GatewayClass{ObjectMeta: meta("", "node-lb")},
		&gatewayv1.Gateway{ObjectMeta: meta("apps", "web")},
		&gatewayv1.HTTPRoute{ObjectMeta: meta("apps", "app")},
		&corev1.Service{ObjectMeta: meta("apps", "app")},
		&discoveryv1.EndpointSlice{ObjectMeta: meta("apps", "app-1")},
		&corev1.Secret{ObjectMeta: meta("apps", "cert"), Type: corev1.SecretTypeTLS},
		&corev1.Namespace{ObjectMeta: meta("", "apps")},
	)
	s, err := Read(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	counts := []int{len(s.GatewayClasses), len(s.Gateways), len(s.HTTPRoutes), len(s.Services), len(s.EndpointSlices), len(s.Secrets), len(s.Namespaces)}
	for i, n := range counts {
		if n != 1 {
			t.Errorf("snapshot list %d holds %d objects, want 1: %v", i, n, counts)
		}
	}
}

// Invariant: a failed List fails the whole read, so neither the proxy nor
// the controller derives anything from a partial view.
func TestReadFailsOnAnyFailedList(t *testing.T) {
	for _, failing := range []client.ObjectList{
		&gatewayv1.GatewayClassList{}, &gatewayv1.GatewayList{}, &gatewayv1.HTTPRouteList{},
		&corev1.ServiceList{}, &discoveryv1.EndpointSliceList{}, &corev1.SecretList{}, &corev1.NamespaceList{},
	} {
		if _, err := Read(context.Background(), newClient(t, failing)); err == nil {
			t.Errorf("%T failure: Read reported success", failing)
		}
	}
}

func TestSecretCacheKeepsOnlyTLSSecrets(t *testing.T) {
	c := SecretCache()
	if c.Field == nil || c.Field.String() != "type=kubernetes.io/tls" || c.Transform == nil {
		t.Errorf("secret cache = %+v, want a type=kubernetes.io/tls selector and a transform", c)
	}
}
