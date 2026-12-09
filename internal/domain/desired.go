package domain

import (
	"math"
	"net/netip"
	"sort"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

type Backend struct {
	Addr netip.Addr
	Port int32
	// Node identifies the node hosting the backend.
	Node string
	// Masquerade keeps off-node Cluster traffic on its return path.
	Masquerade bool
}

type Binding struct {
	// Key.Addr is the advertised address; Local is the destination address
	// packets carry on the node.
	Key      PortKey
	Local    netip.Addr
	Node     string
	Service  types.NamespacedName
	Backends []Backend
}

type EndpointLookup interface {
	Local(service types.NamespacedName, node string, portName string) []Backend
	Cluster(service types.NamespacedName, portName string) []Backend
}

type DuplicateAddress struct {
	Addr     netip.Addr
	KeptNode string
	Nodes    []string
}

type DesiredState struct {
	Bindings           map[string][]Binding
	Ingress            map[types.NamespacedName][]netip.Addr
	Pending            map[types.NamespacedName]string
	Losses             []ConflictLoss
	DuplicateAddresses []DuplicateAddress
}

// ComputeDesired derives deterministic state for preselected Services.
func ComputeDesired(services []*corev1.Service, nodes []NodeGroups, endpoints EndpointLookup, existingOwners map[PortKey]types.NamespacedName) DesiredState {
	nodes, duplicates := dropDuplicateAddresses(nodes)

	type candidateBinding struct {
		claim   Claim
		binding Binding
	}

	var claims []Claim
	candidates := map[PortKey][]candidateBinding{}
	liveServices := map[types.NamespacedName]bool{}
	claimedAddresses := map[types.NamespacedName]map[netip.Addr]bool{}
	partialServices := map[types.NamespacedName]bool{}

	for _, service := range services {
		name := types.NamespacedName{Namespace: service.Namespace, Name: service.Name}
		liveServices[name] = true
		group := ServiceGroup(service)
		local := service.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyLocal

		// A zero timestamp must not win as the oldest claim.
		created := int64(math.MaxInt64)
		if !service.CreationTimestamp.IsZero() {
			created = service.CreationTimestamp.UnixNano()
		}

		for _, node := range nodes {
			addresses := node.Groups[group]
			if len(addresses) == 0 {
				continue
			}

			// Clone before setting per-node masquerade flags.
			portBackends := make([][]Backend, len(service.Spec.Ports))
			for i, port := range service.Spec.Ports {
				var backends []Backend
				if local {
					backends = endpoints.Local(name, node.Node, port.Name)
				} else {
					backends = endpoints.Cluster(name, port.Name)
				}
				backends = append([]Backend(nil), backends...)
				for j := range backends {
					backends[j].Masquerade = !local && backends[j].Node != node.Node
				}
				portBackends[i] = backends
			}

			for _, address := range addresses {
				// Every port needs a same-family backend.
				matched := make([][]Backend, len(service.Spec.Ports))
				complete := len(service.Spec.Ports) > 0
				anyPortServed := false
				for i := range service.Spec.Ports {
					matched[i] = sameFamilyBackends(portBackends[i], address)
					if len(matched[i]) == 0 {
						complete = false
					} else {
						anyPortServed = true
					}
				}
				if !complete {
					if anyPortServed {
						partialServices[name] = true
					}
					continue
				}

				if claimedAddresses[name] == nil {
					claimedAddresses[name] = map[netip.Addr]bool{}
				}
				claimedAddresses[name][address] = true

				for i, port := range service.Spec.Ports {
					key := PortKey{Addr: address, Proto: normalizeProtocol(port.Protocol), Port: port.Port}
					claim := Claim{Key: key, Service: name, CreationTimestamp: created, UID: service.UID}
					claims = append(claims, claim)
					candidates[key] = append(candidates[key], candidateBinding{
						claim:   claim,
						binding: Binding{Key: key, Local: node.LocalAddress(address), Node: node.Node, Service: name, Backends: matched[i]},
					})
				}
			}
		}
	}

	won, lost := Arbitrate(claims, existingOwners, liveServices)

	// Withhold addresses that lost any port claim.
	lostAddresses := map[types.NamespacedName]map[netip.Addr]bool{}
	for _, loss := range lost {
		if lostAddresses[loss.Claim.Service] == nil {
			lostAddresses[loss.Claim.Service] = map[netip.Addr]bool{}
		}
		lostAddresses[loss.Claim.Service][loss.Claim.Key.Addr] = true
	}

	desired := DesiredState{
		Bindings:           map[string][]Binding{},
		Ingress:            map[types.NamespacedName][]netip.Addr{},
		Pending:            map[types.NamespacedName]string{},
		Losses:             lost,
		DuplicateAddresses: duplicates,
	}

	for key, winner := range won {
		if lostAddresses[winner.Service][key.Addr] {
			continue
		}
		for _, candidate := range candidates[key] {
			if candidate.claim.Service == winner.Service {
				desired.Bindings[candidate.binding.Node] = append(desired.Bindings[candidate.binding.Node], candidate.binding)
			}
		}
	}

	for name, addresses := range claimedAddresses {
		for address := range addresses {
			if !lostAddresses[name][address] {
				desired.Ingress[name] = append(desired.Ingress[name], address)
			}
		}
		sort.Slice(desired.Ingress[name], func(i, j int) bool {
			return desired.Ingress[name][i].Less(desired.Ingress[name][j])
		})
	}

	for _, bindings := range desired.Bindings {
		sort.Slice(bindings, func(i, j int) bool {
			return bindings[i].Key.Less(bindings[j].Key)
		})
	}

	for name := range liveServices {
		if len(desired.Ingress[name]) == 0 {
			desired.Pending[name] = pendingReason(lostAddresses[name] != nil, partialServices[name])
		}
	}

	return desired
}

func (k PortKey) Less(other PortKey) bool {
	if k.Addr != other.Addr {
		return k.Addr.Less(other.Addr)
	}
	if k.Proto != other.Proto {
		return k.Proto < other.Proto
	}
	return k.Port < other.Port
}

func normalizeProtocol(protocol corev1.Protocol) corev1.Protocol {
	if protocol == "" {
		return corev1.ProtocolTCP
	}
	return protocol
}

// dropDuplicateAddresses keeps each address on exactly one node, chosen by
// node-name order for determinism, and reports every duplicate for events.
func dropDuplicateAddresses(nodes []NodeGroups) ([]NodeGroups, []DuplicateAddress) {
	sorted := append([]NodeGroups(nil), nodes...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Node < sorted[j].Node })

	holders := map[netip.Addr][]string{}
	for _, node := range sorted {
		seenOnNode := map[netip.Addr]bool{}
		for _, addresses := range node.Groups {
			for _, address := range addresses {
				if !seenOnNode[address] {
					seenOnNode[address] = true
					holders[address] = append(holders[address], node.Node)
				}
			}
		}
	}

	var duplicates []DuplicateAddress
	keeper := map[netip.Addr]string{}
	for address, nodeNames := range holders {
		keeper[address] = nodeNames[0]
		if len(nodeNames) > 1 {
			duplicates = append(duplicates, DuplicateAddress{Addr: address, KeptNode: nodeNames[0], Nodes: nodeNames})
		}
	}
	sort.Slice(duplicates, func(i, j int) bool { return duplicates[i].Addr.Less(duplicates[j].Addr) })

	pruned := make([]NodeGroups, 0, len(sorted))
	for _, node := range sorted {
		kept := NodeGroups{Node: node.Node, Groups: map[string][]netip.Addr{}, Local: node.Local}
		for group, addresses := range node.Groups {
			for _, address := range addresses {
				if keeper[address] == node.Node {
					kept.Groups[group] = append(kept.Groups[group], address)
				}
			}
		}
		pruned = append(pruned, kept)
	}
	return pruned, duplicates
}

// sameFamilyBackends returns a fresh slice for the address family.
func sameFamilyBackends(backends []Backend, address netip.Addr) []Backend {
	var matched []Backend
	for _, backend := range backends {
		if backend.Addr.Is4() == address.Is4() {
			matched = append(matched, backend)
		}
	}
	return matched
}

func pendingReason(lostAny, partialAny bool) string {
	if lostAny {
		return "claimed addresses are held by other Services"
	}
	if partialAny {
		return "no selected address has ready, same-family endpoints for every Service port"
	}
	return "no address in the selected group has ready endpoints"
}
