package proxy

import (
	"fmt"
	"net/netip"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/dvjn/node-lb/internal/endpoints"
)

// weightCap bounds per-endpoint weights so a weighted pool stays small.
const weightCap = 10000

// Problem is why a Service cannot serve as a backend.
type Problem int

const (
	NoProblem Problem = iota
	NotFound
	ExternalName
	NoPort
)

// ServiceEndpoints returns the ready endpoints behind port of the Service
// name. On a problem, the message says what is wrong.
func ServiceEndpoints(services map[types.NamespacedName]*corev1.Service, lookup *endpoints.Lookup, name types.NamespacedName, port int32) ([]netip.AddrPort, Problem, string) {
	service := services[name]
	if service == nil {
		return nil, NotFound, fmt.Sprintf("Service %s not found", name)
	}
	if service.Spec.Type == corev1.ServiceTypeExternalName {
		return nil, ExternalName, fmt.Sprintf("Service %s is an ExternalName Service", name)
	}
	for _, servicePort := range service.Spec.Ports {
		if servicePort.Port != port {
			continue
		}
		var addrs []netip.AddrPort
		for _, backend := range lookup.Cluster(name, servicePort.Name) {
			addrs = append(addrs, netip.AddrPortFrom(backend.Addr, uint16(backend.Port)))
		}
		return addrs, NoProblem, ""
	}
	return nil, NoPort, fmt.Sprintf("Service %s has no port %d", name, port)
}

// Pool is one weighted backend and its endpoints.
type Pool struct {
	Weight    int
	Endpoints []netip.AddrPort
}

type Upstream struct {
	Addr   netip.AddrPort
	Weight int
}

// Balance spreads requests per endpoint so that each pool receives
// weight/(sum of weights) of them, whatever its endpoint count.
func Balance(pools []Pool) ([]Upstream, bool) {
	if len(pools) == 0 {
		return nil, false
	}
	uniform := true
	for _, p := range pools {
		uniform = uniform && p.Weight == pools[0].Weight && len(p.Endpoints) == len(pools[0].Endpoints)
	}
	if uniform {
		var addrs []netip.AddrPort
		for _, p := range pools {
			addrs = append(addrs, p.Endpoints...)
		}
		slices.SortFunc(addrs, netip.AddrPort.Compare)
		addrs = slices.Compact(addrs)
		upstreams := make([]Upstream, len(addrs))
		for i, addr := range addrs {
			upstreams[i] = Upstream{Addr: addr, Weight: 1}
		}
		return upstreams, false
	}

	multiple := 1
	for _, p := range pools {
		multiple = lcm(multiple, len(p.Endpoints))
		if multiple > weightCap {
			break
		}
	}
	exact := multiple <= weightCap
	for _, p := range pools {
		exact = exact && p.Weight*multiple/len(p.Endpoints) <= weightCap
	}
	var upstreams []Upstream
	for _, p := range pools {
		weight := max(1, p.Weight/len(p.Endpoints))
		if exact {
			weight = p.Weight * multiple / len(p.Endpoints)
		}
		for _, addr := range p.Endpoints {
			upstreams = append(upstreams, Upstream{Addr: addr, Weight: weight})
		}
	}
	return upstreams, true
}

func lcm(a, b int) int {
	x, y := a, b
	for y != 0 {
		x, y = y, x%y
	}
	return a / x * b
}
