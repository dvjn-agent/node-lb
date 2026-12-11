// Package gatewayapi resolves Gateway API objects into the model that both the
// Caddy config and the status are derived from.
package gatewayapi

import (
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	DefaultControllerName gatewayv1.GatewayController = "node-lb.dvjn.dev/gateway"

	ManagedByLabel = "app.kubernetes.io/managed-by"
	ManagedByValue = "node-lb-proxy"

	// GatewaysAnnotation lists the member Gateways of a group Service.
	GatewaysAnnotation = "node-lb.dvjn.dev/gateways"

	PodLabel      = "app.kubernetes.io/name"
	PodLabelValue = "node-lb-proxy"
)

type Options struct {
	ControllerName gatewayv1.GatewayController
	// Namespace holds the group Services; it is the gateway pods' namespace.
	Namespace         string
	LoadBalancerClass string
}

// Snapshot is every object the gateway reads, listed in one reconcile.
type Snapshot struct {
	GatewayClasses []gatewayv1.GatewayClass
	Gateways       []gatewayv1.Gateway
	HTTPRoutes     []gatewayv1.HTTPRoute
	Services       []corev1.Service
	EndpointSlices []discoveryv1.EndpointSlice
	Secrets        []corev1.Secret
	Namespaces     []corev1.Namespace
}
