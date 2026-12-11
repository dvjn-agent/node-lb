// Package cluster reads the Gateway API snapshot from the cluster. The
// controller and the proxy share it, so both resolve the same objects.
package cluster

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/dvjn/node-lb/internal/proxy/gatewayapi"
)

// AddToScheme registers the Gateway API types the snapshot reads.
func AddToScheme(scheme *runtime.Scheme) error {
	return gatewayv1.Install(scheme)
}

// SecretCache caches only kubernetes.io/tls Secrets, without managedFields.
func SecretCache() cache.ByObject {
	return cache.ByObject{
		Field:     fields.OneTermEqualSelector("type", string(corev1.SecretTypeTLS)),
		Transform: cache.TransformStripManagedFields(),
	}
}

// Read lists every object the snapshot holds. Any failed List fails the
// whole read, so nothing is ever derived from a partial view.
func Read(ctx context.Context, c client.Reader) (gatewayapi.Snapshot, error) {
	var (
		classes    gatewayv1.GatewayClassList
		gateways   gatewayv1.GatewayList
		routes     gatewayv1.HTTPRouteList
		services   corev1.ServiceList
		slices     discoveryv1.EndpointSliceList
		secrets    corev1.SecretList
		namespaces corev1.NamespaceList
	)
	for _, list := range []client.ObjectList{&classes, &gateways, &routes, &services, &slices, &secrets, &namespaces} {
		if err := c.List(ctx, list); err != nil {
			return gatewayapi.Snapshot{}, fmt.Errorf("listing %T: %w", list, err)
		}
	}
	return gatewayapi.Snapshot{
		GatewayClasses: classes.Items,
		Gateways:       gateways.Items,
		HTTPRoutes:     routes.Items,
		Services:       services.Items,
		EndpointSlices: slices.Items,
		Secrets:        secrets.Items,
		Namespaces:     namespaces.Items,
	}, nil
}

// Watch maps every event on the snapshot's kinds to the one key: each
// reconcile recomputes the complete state.
func Watch(b *builder.Builder, key string) *builder.Builder {
	enqueue := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: key}}}
	})
	for _, object := range []client.Object{
		&gatewayv1.GatewayClass{}, &gatewayv1.Gateway{}, &gatewayv1.HTTPRoute{},
		&corev1.Service{}, &discoveryv1.EndpointSlice{}, &corev1.Secret{}, &corev1.Namespace{},
	} {
		b = b.Watches(object, enqueue)
	}
	return b
}
