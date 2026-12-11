package gatewayapi

import (
	"fmt"
	"net/netip"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/dvjn/node-lb/internal/endpoints"
	"github.com/dvjn/node-lb/internal/proxy"
)

func resolveRules(route *gatewayv1.HTTPRoute, services map[types.NamespacedName]*corev1.Service, lookup *endpoints.Lookup, resolved *Route) []*Rule {
	var rules []*Rule
	for i, spec := range route.Spec.Rules {
		rule := &Rule{Index: i}
		for _, match := range spec.Matches {
			path := proxy.PathMatch{Type: proxy.PathPrefix, Value: "/"}
			if match.Path != nil {
				if match.Path.Type != nil {
					path.Type = proxy.PathType(*match.Path.Type)
				}
				if match.Path.Value != nil {
					path.Value = *match.Path.Value
				}
			}
			rule.Matches = append(rule.Matches, path)
		}
		if len(rule.Matches) == 0 {
			rule.Matches = []proxy.PathMatch{{Type: proxy.PathPrefix, Value: "/"}}
		}
		for _, filter := range spec.Filters {
			if filter.Type == gatewayv1.HTTPRouteFilterRequestRedirect {
				rule.Redirect = filter.RequestRedirect
			}
		}

		var pools []proxy.Pool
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
				pools = append(pools, proxy.Pool{Weight: int(weight), Endpoints: endpoints})
			}
		}
		rule.Upstreams, rule.Weighted = proxy.Balance(pools)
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
	var port int32
	if ref.Port != nil {
		port = *ref.Port
	}
	addrs, problem, message := proxy.ServiceEndpoints(services, lookup, name, port)
	switch {
	case problem == proxy.NotFound:
		return nil, string(gatewayv1.RouteReasonBackendNotFound), message
	case problem == proxy.ExternalName:
		return nil, string(gatewayv1.RouteReasonInvalidKind), message
	case ref.Port == nil:
		return nil, string(gatewayv1.RouteReasonBackendNotFound), fmt.Sprintf("backendRef to Service %s has no port", name)
	case problem == proxy.NoPort:
		return nil, string(gatewayv1.RouteReasonBackendNotFound), message
	}
	return addrs, "", ""
}
