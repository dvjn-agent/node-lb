// Package proxy holds what the proxy serves independently of the API it was
// configured through: the serving plan, hostname and backend rules, internal
// ports and the group Services.
package proxy

type Options struct {
	// Namespace holds the group Services; it is the proxy pods' namespace.
	Namespace         string
	LoadBalancerClass string
}

// PortMap maps a group to its listener ports and their internal ports.
type PortMap map[string]map[int32]int32
