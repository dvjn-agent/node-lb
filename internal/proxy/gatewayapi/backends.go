package gatewayapi

import (
	"fmt"
	"net/netip"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/dvjn/node-lb/internal/endpoints"
)

// weightCap bounds per-endpoint weights so a weighted pool stays small.
const weightCap = 10000

func resolveRules(route *gatewayv1.HTTPRoute, services map[types.NamespacedName]*corev1.Service, lookup *endpoints.Lookup, resolved *Route) []*Rule {
	var rules []*Rule
	for i, spec := range route.Spec.Rules {
		rule := &Rule{Index: i}
		for _, match := range spec.Matches {
			path := PathMatch{Type: gatewayv1.PathMatchPathPrefix, Value: "/"}
			if match.Path != nil {
				if match.Path.Type != nil {
					path.Type = *match.Path.Type
				}
				if match.Path.Value != nil {
					path.Value = *match.Path.Value
				}
			}
			rule.Matches = append(rule.Matches, path)
		}
		if len(rule.Matches) == 0 {
			rule.Matches = []PathMatch{{Type: gatewayv1.PathMatchPathPrefix, Value: "/"}}
		}
		for _, filter := range spec.Filters {
			if filter.Type == gatewayv1.HTTPRouteFilterRequestRedirect {
				rule.Redirect = filter.RequestRedirect
			}
		}

		var pools []pool
		for _, ref := range spec.BackendRefs {
			endpoints, reason, message := resolveBackend(route.Namespace, ref.BackendObjectReference, services, lookup)
			if reason != "" && resolved.RefsReason == "" {
				resolved.RefsReason, resolved.RefsMessage = reason, message
			}
			weight := int32(1)
			if ref.Weight != nil {
				weight = *ref.Weight
			}
			if weight > 0 && len(endpoints) > 0 {
				pools = append(pools, pool{weight: int(weight), endpoints: endpoints})
			}
		}
		rule.Upstreams, rule.Weighted = balance(pools)
		rules = append(rules, rule)
	}
	return rules
}

func resolveBackend(namespace string, ref gatewayv1.BackendObjectReference, services map[types.NamespacedName]*corev1.Service, lookup *endpoints.Lookup) ([]netip.AddrPort, string, string) {
	if (ref.Group != nil && *ref.Group != "") || (ref.Kind != nil && *ref.Kind != "Service") {
		return nil, string(gatewayv1.RouteReasonInvalidKind), "backendRefs must be core Services"
	}
	if ref.Namespace != nil && string(*ref.Namespace) != namespace {
		return nil, string(gatewayv1.RouteReasonRefNotPermitted),
			fmt.Sprintf("Service %s/%s is in another namespace; ReferenceGrant is not supported", *ref.Namespace, ref.Name)
	}
	name := types.NamespacedName{Namespace: namespace, Name: string(ref.Name)}
	service := services[name]
	if service == nil {
		return nil, string(gatewayv1.RouteReasonBackendNotFound), fmt.Sprintf("Service %s not found", name)
	}
	if service.Spec.Type == corev1.ServiceTypeExternalName {
		return nil, string(gatewayv1.RouteReasonInvalidKind), fmt.Sprintf("Service %s is an ExternalName Service", name)
	}
	if ref.Port == nil {
		return nil, string(gatewayv1.RouteReasonBackendNotFound), fmt.Sprintf("backendRef to Service %s has no port", name)
	}
	for _, port := range service.Spec.Ports {
		if port.Port != *ref.Port {
			continue
		}
		var addrs []netip.AddrPort
		for _, backend := range lookup.Cluster(name, port.Name) {
			addrs = append(addrs, netip.AddrPortFrom(backend.Addr, uint16(backend.Port)))
		}
		return addrs, "", ""
	}
	return nil, string(gatewayv1.RouteReasonBackendNotFound), fmt.Sprintf("Service %s has no port %d", name, *ref.Port)
}

type pool struct {
	weight    int
	endpoints []netip.AddrPort
}

// balance spreads requests per endpoint so that each backendRef receives
// weight/(sum of weights) of them, whatever its endpoint count.
func balance(pools []pool) ([]Upstream, bool) {
	if len(pools) == 0 {
		return nil, false
	}
	uniform := true
	for _, p := range pools {
		uniform = uniform && p.weight == pools[0].weight && len(p.endpoints) == len(pools[0].endpoints)
	}
	if uniform {
		var addrs []netip.AddrPort
		for _, p := range pools {
			addrs = append(addrs, p.endpoints...)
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
		multiple = lcm(multiple, len(p.endpoints))
		if multiple > weightCap {
			break
		}
	}
	exact := multiple <= weightCap
	for _, p := range pools {
		exact = exact && p.weight*multiple/len(p.endpoints) <= weightCap
	}
	var upstreams []Upstream
	for _, p := range pools {
		weight := max(1, p.weight/len(p.endpoints))
		if exact {
			weight = p.weight * multiple / len(p.endpoints)
		}
		for _, addr := range p.endpoints {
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
