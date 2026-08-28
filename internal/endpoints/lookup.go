// Package endpoints indexes ready EndpointSlice backends.
package endpoints

import (
	"net/netip"
	"sort"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/dvjn/node-lb/internal/domain"
)

const ServiceNameLabel = "kubernetes.io/service-name"

type Lookup struct {
	backends map[types.NamespacedName]map[string][]domain.Backend
}

var _ domain.EndpointLookup = &Lookup{}

func NewLookup(services []*corev1.Service, slices []discoveryv1.EndpointSlice) *Lookup {
	servicePortNames := map[types.NamespacedName][]string{}
	for _, service := range services {
		name := types.NamespacedName{Namespace: service.Namespace, Name: service.Name}
		for _, port := range service.Spec.Ports {
			servicePortNames[name] = append(servicePortNames[name], port.Name)
		}
	}

	lookup := &Lookup{backends: map[types.NamespacedName]map[string][]domain.Backend{}}
	type portedBackend struct {
		portName string
		backend  domain.Backend
	}
	seen := map[types.NamespacedName]map[portedBackend]bool{}

	for _, slice := range slices {
		serviceName := slice.Labels[ServiceNameLabel]
		if serviceName == "" {
			continue
		}
		name := types.NamespacedName{Namespace: slice.Namespace, Name: serviceName}
		for _, portName := range servicePortNames[name] {
			port, hasPort := targetPort(slice.Ports, portName)
			if !hasPort {
				continue
			}

			for _, endpoint := range slice.Endpoints {
				if !isReady(endpoint) {
					continue
				}
				node := ""
				if endpoint.NodeName != nil {
					node = *endpoint.NodeName
				}
				for _, raw := range endpoint.Addresses {
					addr, err := netip.ParseAddr(raw)
					if err != nil {
						continue
					}
					backend := domain.Backend{Addr: addr.Unmap(), Port: port, Node: node}
					// Deduplicate overlapping slices during rollouts.
					if seen[name] == nil {
						seen[name] = map[portedBackend]bool{}
					}
					if seen[name][portedBackend{portName, backend}] {
						continue
					}
					seen[name][portedBackend{portName, backend}] = true
					if lookup.backends[name] == nil {
						lookup.backends[name] = map[string][]domain.Backend{}
					}
					lookup.backends[name][portName] = append(lookup.backends[name][portName], backend)
				}
			}
		}
	}

	for _, ports := range lookup.backends {
		for portName := range ports {
			sort.Slice(ports[portName], func(i, j int) bool {
				return lessBackend(ports[portName][i], ports[portName][j])
			})
		}
	}

	return lookup
}

func (l *Lookup) Cluster(service types.NamespacedName, portName string) []domain.Backend {
	return l.backends[service][portName]
}

func (l *Lookup) Local(service types.NamespacedName, node string, portName string) []domain.Backend {
	var local []domain.Backend
	for _, backend := range l.backends[service][portName] {
		if backend.Node == node {
			local = append(local, backend)
		}
	}
	return local
}

// isReady follows the EndpointSlice API convention that a nil Ready
// condition counts as ready.
func isReady(endpoint discoveryv1.Endpoint) bool {
	return endpoint.Conditions.Ready == nil || *endpoint.Conditions.Ready
}

func targetPort(ports []discoveryv1.EndpointPort, portName string) (int32, bool) {
	for _, port := range ports {
		name := ""
		if port.Name != nil {
			name = *port.Name
		}
		if name == portName && port.Port != nil {
			return *port.Port, true
		}
	}
	return 0, false
}

func lessBackend(a, b domain.Backend) bool {
	if a.Addr != b.Addr {
		return a.Addr.Less(b.Addr)
	}
	if a.Port != b.Port {
		return a.Port < b.Port
	}
	return a.Node < b.Node
}
