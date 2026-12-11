// Package reconciler runs the gateway's serve and status loops.
package reconciler

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/dvjn/node-lb/internal/proxy/gatewayapi"
)

// ReadSnapshot lists every object the gateway reads. Any failed List fails
// the whole read, so nothing is ever derived from a partial view.
func ReadSnapshot(ctx context.Context, c client.Reader) (gatewayapi.Snapshot, error) {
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
