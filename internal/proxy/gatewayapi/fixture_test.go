package gatewayapi

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// richSnapshot covers merged groups, cross-Gateway conflicts, a bad
// certificate, wrong kinds, refused routes, partial backends and a second
// group in one cluster.
func richSnapshot(t *testing.T) Snapshot {
	t.Helper()
	params := ourClass()
	params.Name = "params"
	params.Spec.ParametersRef = &gatewayv1.ParametersReference{Kind: "ConfigMap", Name: "x"}
	foreignClass := ourClass()
	foreignClass.Name = "other"
	foreignClass.Spec.ControllerName = "example.com/other"

	wild := httpListener("wild", 80, "*.example")
	wild.AllowedRoutes = &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{From: ptr.To(gatewayv1.NamespacesFromAll)}}
	kinds := httpListener("kinds", 8080, "")
	kinds.AllowedRoutes = &gatewayv1.AllowedRoutes{Kinds: []gatewayv1.RouteGroupKind{{Kind: "TCPRoute"}}}
	raw := gatewayv1.Listener{Name: "raw", Port: 9000, Protocol: gatewayv1.TCPProtocolType}
	public := gateway("infra", "public", "", 0,
		wild,
		httpsListener("secure", 443, "secure.example", "secure-cert"),
		httpsListener("bad", 8443, "bad.example", "bad-cert"),
		kinds,
		raw,
	)

	tls80 := httpsListener("tls80", 80, "tls.example", "secure-cert")
	publicToo := gateway("infra", "public-too", "", 1,
		httpListener("shop", 80, "shop.example"),
		httpListener("other", 80, "other.test"),
		httpsListener("api", 443, "api.example", "api-cert"),
	)
	shadowed := gateway("infra", "shadowed", "", 2, httpListener("any", 80, ""))
	late := gateway("infra", "late", "", 6, tls80)

	selected := httpListener("http", 80, "")
	selected.AllowedRoutes = &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{
		From:     ptr.To(gatewayv1.NamespacesFromSelector),
		Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}},
	}}
	internal := gateway("infra", "internal", "internal", 3, selected,
		httpsListener("https", 443, "", "internal-cert"))

	refused := gateway("infra", "refused", "", 4, httpListener("http", 80, ""))
	refused.Spec.Addresses = []gatewayv1.GatewaySpecAddress{{Value: "192.0.2.1"}}
	foreign := gateway("infra", "foreign", "", 5, httpListener("http", 80, ""))
	foreign.Spec.GatewayClassName = "other"

	bad := tlsSecret(t, "infra", "bad-cert", "bad.example")
	bad.Data[corev1.TLSCertKey] = []byte("not a certificate")

	weighted := backend("web", 80)
	weighted.Weight = ptr.To(int32(1))
	heavier := backend("api", 80)
	heavier.Weight = ptr.To(int32(3))
	wrongKind := backend("bucket", 80)
	wrongKind.Group = ptr.To(gatewayv1.Group("example.com"))
	wrongKind.Kind = ptr.To(gatewayv1.Kind("Bucket"))
	redirect := gatewayv1.HTTPRouteRule{Filters: []gatewayv1.HTTPRouteFilter{{Type: gatewayv1.HTTPRouteFilterRequestRedirect,
		RequestRedirect: &gatewayv1.HTTPRequestRedirectFilter{Scheme: ptr.To("https"), StatusCode: ptr.To(301)}}}}
	headers := backendRule(backend("web", 80))
	headers.Matches = []gatewayv1.HTTPRouteMatch{{Headers: []gatewayv1.HTTPHeaderMatch{{Name: "X-Env", Value: "prod"}}}}

	newer := route("infra", "secure-newer", []string{"secure.example"}, []gatewayv1.ParentReference{section(parent("", "public"), "secure")},
		pathRule(gatewayv1.PathMatchPathPrefix, "/api", backend("web", 80)))
	newer.CreationTimestamp = metav1.NewTime(epoch.Add(10 * time.Second))

	var services []corev1.Service
	var slices []discoveryv1.EndpointSlice
	for _, namespace := range []string{"apps", "infra"} {
		services = append(services,
			service(namespace, "web", 80, "http"), service(namespace, "api", 80, "http"), service(namespace, "empty", 80, "http"))
		slices = append(slices,
			slice(namespace, "web", "web-1", "http", 8080, "10.0.0.2", "10.0.0.1"),
			slice(namespace, "api", "api-1", "http", 8080, "10.0.1.1"),
			slice(namespace, "empty", "empty-1", "http", 8080))
	}

	return Snapshot{
		GatewayClasses: []gatewayv1.GatewayClass{ourClass(), params, foreignClass},
		Gateways:       []gatewayv1.Gateway{public, publicToo, shadowed, internal, refused, foreign, late},
		HTTPRoutes: []gatewayv1.HTTPRoute{
			route("apps", "shop", []string{"shop.example", "www.example"}, []gatewayv1.ParentReference{parent("infra", "public")},
				gatewayv1.HTTPRouteRule{BackendRefs: []gatewayv1.HTTPBackendRef{weighted, heavier, backend("absent", 80)}}),
			route("apps", "secure", []string{"secure.example"}, []gatewayv1.ParentReference{section(parent("infra", "public"), "secure")},
				backendRule(backend("web", 80))),
			route("infra", "secure", []string{"secure.example"}, []gatewayv1.ParentReference{section(parent("", "public"), "secure")},
				pathRule(gatewayv1.PathMatchExact, "/login", backend("api", 80)),
				pathRule(gatewayv1.PathMatchPathPrefix, "/api", backend("api", 80)),
				backendRule(backend("empty", 80))),
			newer,
			route("infra", "other", []string{"other.test"}, []gatewayv1.ParentReference{parent("", "public-too")}, redirect),
			route("infra", "api", nil, []gatewayv1.ParentReference{section(parent("", "public-too"), "api")}, backendRule(backend("api", 80))),
			route("infra", "nomatch", []string{"nomatch.test"}, []gatewayv1.ParentReference{section(parent("", "public-too"), "other")},
				backendRule(backend("web", 80))),
			route("apps", "wiki", []string{"wiki.internal"}, []gatewayv1.ParentReference{parent("infra", "internal")},
				backendRule(wrongKind), backendRule(backend("api", 80))),
			route("infra", "wiki", []string{"wiki.internal"}, []gatewayv1.ParentReference{section(parent("", "internal"), "https")},
				backendRule(backend("web", 80))),
			route("apps", "unsupported", []string{"shop.example"}, []gatewayv1.ParentReference{parent("infra", "public")}, headers),
			route("infra", "bad", nil, []gatewayv1.ParentReference{section(parent("", "public"), "bad")}, backendRule(backend("web", 80))),
			route("infra", "kinds", nil, []gatewayv1.ParentReference{section(parent("", "public"), "kinds")}, backendRule(backend("web", 80))),
			route("infra", "to-refused", nil, []gatewayv1.ParentReference{parent("", "refused")}, backendRule(backend("web", 80))),
			route("infra", "to-shadowed", nil, []gatewayv1.ParentReference{parent("", "shadowed")}, backendRule(backend("web", 80))),
			route("infra", "to-foreign", nil, []gatewayv1.ParentReference{parent("", "foreign")}, backendRule(backend("web", 80))),
		},
		Services:       services,
		EndpointSlices: slices,
		Secrets: []corev1.Secret{
			tlsSecret(t, "infra", "secure-cert", "secure.example", "tls.example"),
			tlsSecret(t, "infra", "api-cert", "api.example"),
			tlsSecret(t, "infra", "internal-cert", "wiki.internal"),
			bad,
		},
		Namespaces: []corev1.Namespace{
			{ObjectMeta: metav1.ObjectMeta{Name: "apps", Labels: map[string]string{"env": "prod"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "infra"}},
		},
	}
}
