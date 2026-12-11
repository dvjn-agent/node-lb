package gatewayapi

import (
	"fmt"
	"hash/fnv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/dvjn/node-lb/internal/proxy"
)

// Internal ports are where Caddy listens inside the pod; each (group,
// listener port) pair gets its own, so groups never share a Caddy server.
const (
	InternalPortMin  = 10000
	InternalPortSize = 10000
)

// PortMap maps a group to its listener ports and their internal ports.
type PortMap map[string]map[int32]int32

// AllocatePorts keeps every internal port already published on a group's
// Service, then places new ones at a hash-preferred free port. The second
// result names groups for which the range ran out.
func AllocatePorts(m Model, services []corev1.Service, o proxy.Options) (PortMap, map[string]bool) {
	allocated := PortMap{}
	used := map[int32]bool{}
	for _, group := range m.Groups {
		if len(group.Ports) == 0 {
			continue
		}
		allocated[group.Name] = map[int32]int32{}
		published := publishedPorts(GroupService(services, group.Name, o))
		for _, port := range group.Ports {
			if target, ok := published[port]; ok && !used[target] {
				allocated[group.Name][port] = target
				used[target] = true
			}
		}
	}

	exhausted := map[string]bool{}
	for _, group := range m.Groups {
		for _, port := range group.Ports {
			if _, ok := allocated[group.Name][port]; ok {
				continue
			}
			target, ok := freePort(fmt.Sprintf("%s/%d", group.Name, port), used)
			if !ok {
				exhausted[group.Name] = true
				continue
			}
			allocated[group.Name][port] = target
			used[target] = true
		}
	}
	return allocated, exhausted
}

func freePort(key string, used map[int32]bool) (int32, bool) {
	hash := fnv.New32a()
	hash.Write([]byte(key))
	preferred := hash.Sum32() % InternalPortSize
	for offset := uint32(0); offset < InternalPortSize; offset++ {
		port := int32(InternalPortMin + (preferred+offset)%InternalPortSize)
		if !used[port] {
			return port, true
		}
	}
	return 0, false
}

// ServedPorts reads the internal ports the leader has published. A pod
// serves a listener port only once its group's Service maps it, and never
// serves one internal port for two groups.
func ServedPorts(m Model, services []corev1.Service, o proxy.Options) PortMap {
	served := PortMap{}
	used := map[int32]bool{}
	for _, group := range m.Groups {
		published := publishedPorts(GroupService(services, group.Name, o))
		for _, port := range group.Ports {
			target, ok := published[port]
			if !ok || used[target] {
				continue
			}
			if served[group.Name] == nil {
				served[group.Name] = map[int32]int32{}
			}
			served[group.Name][port] = target
			used[target] = true
		}
	}
	return served
}

// GroupService returns the managed Service of a group, or nil.
func GroupService(services []corev1.Service, group string, o proxy.Options) *corev1.Service {
	name := ServiceName(group)
	for i := range services {
		service := &services[i]
		if service.Namespace == o.Namespace && service.Name == name &&
			service.Labels[ManagedByLabel] == ManagedByValue {
			return service
		}
	}
	return nil
}

func publishedPorts(service *corev1.Service) map[int32]int32 {
	published := map[int32]int32{}
	if service == nil {
		return published
	}
	for _, port := range service.Spec.Ports {
		if port.Protocol != "" && port.Protocol != corev1.ProtocolTCP {
			continue
		}
		if port.TargetPort.Type != intstr.Int {
			continue
		}
		target := port.TargetPort.IntVal
		if target >= InternalPortMin && target < InternalPortMin+InternalPortSize {
			published[port.Port] = target
		}
	}
	return published
}
