// Package proxy holds what the proxy serves independently of the API it was
// configured through: the serving plan, hostname and backend rules, internal
// ports and the group Services.
package proxy

import "time"

const (
	ManagedByLabel = "app.kubernetes.io/managed-by"
	ManagedByValue = "node-lb-proxy"

	// MembersAnnotation lists the objects a group Service serves. Its name
	// predates other inputs than Gateways and is kept for adoption.
	MembersAnnotation = "node-lb.dvjn.dev/gateways"

	PodLabel      = "app.kubernetes.io/name"
	PodLabelValue = "node-lb-proxy"
)

// DrainDelay keeps Caddy serving after shutdown starts, until node-lb and
// the EndpointSlice controller have moved traffic off the pod.
const DrainDelay = 5 * time.Second

type Options struct {
	// Namespace holds the group Services; it is the proxy pods' namespace.
	Namespace         string
	LoadBalancerClass string
}

// PortMap maps a group to its listener ports and their internal ports.
type PortMap map[string]map[int32]int32
