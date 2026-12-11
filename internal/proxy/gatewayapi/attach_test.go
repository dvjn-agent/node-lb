package gatewayapi

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func attachSnapshot(t *testing.T, routes ...gatewayv1.HTTPRoute) Snapshot {
	selector := httpListener("selector", 8081, "")
	selector.AllowedRoutes = &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{
		From:     ptr.To(gatewayv1.NamespacesFromSelector),
		Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"gateway": "yes"}},
	}}
	all := httpListener("all", 8082, "")
	all.AllowedRoutes = &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{From: ptr.To(gatewayv1.NamespacesFromAll)}}
	tcpOnly := httpListener("tcp-only", 8083, "")
	tcpOnly.AllowedRoutes = &gatewayv1.AllowedRoutes{Kinds: []gatewayv1.RouteGroupKind{{Kind: "TCPRoute"}}}

	refused := gateway("infra", "refused", "", 5, httpListener("http", 80, ""))
	refused.Spec.Addresses = []gatewayv1.GatewaySpecAddress{{Value: "192.0.2.1"}}
	foreignClass := gateway("infra", "foreign", "", 6, httpListener("http", 80, ""))
	foreignClass.Spec.GatewayClassName = "other"

	return Snapshot{
		GatewayClasses: []gatewayv1.GatewayClass{ourClass()},
		Gateways: []gatewayv1.Gateway{
			gateway("infra", "shared", "", 0,
				httpListener("same", 80, "*.example"),
				selector, all, tcpOnly,
				httpsListener("no-cert", 443, "", "missing"),
			),
			refused, foreignClass,
		},
		Namespaces: []corev1.Namespace{
			{ObjectMeta: metav1.ObjectMeta{Name: "infra"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "labelled", Labels: map[string]string{"gateway": "yes"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "plain"}},
		},
		HTTPRoutes: routes,
	}
}

func section(ref gatewayv1.ParentReference, name string) gatewayv1.ParentReference {
	ref.SectionName = ptr.To(gatewayv1.SectionName(name))
	return ref
}

func TestRouteAttachment(t *testing.T) {
	withPort := parent("infra", "shared")
	withPort.Port = ptr.To(int32(8082))
	unsupportedHeader := route("infra", "header", nil, []gatewayv1.ParentReference{parent("", "shared")}, gatewayv1.HTTPRouteRule{
		Matches: []gatewayv1.HTTPRouteMatch{{Headers: []gatewayv1.HTTPHeaderMatch{{Name: "x", Value: "y"}}}}})
	unsupportedFilter := route("infra", "filter", nil, []gatewayv1.ParentReference{parent("", "shared")}, gatewayv1.HTTPRouteRule{
		Filters: []gatewayv1.HTTPRouteFilter{{Type: gatewayv1.HTTPRouteFilterURLRewrite}}})
	regex := route("infra", "regex", nil, []gatewayv1.ParentReference{parent("", "shared")},
		pathRule(gatewayv1.PathMatchRegularExpression, "/x.*"))
	prefixRedirect := route("infra", "prefix-redirect", nil, []gatewayv1.ParentReference{parent("", "shared")}, gatewayv1.HTTPRouteRule{
		Filters: []gatewayv1.HTTPRouteFilter{{Type: gatewayv1.HTTPRouteFilterRequestRedirect, RequestRedirect: &gatewayv1.HTTPRequestRedirectFilter{
			Path: &gatewayv1.HTTPPathModifier{Type: gatewayv1.PrefixMatchHTTPPathModifier, ReplacePrefixMatch: ptr.To("/new")}}}}})
	timeouts := route("infra", "timeouts", nil, []gatewayv1.ParentReference{parent("", "shared")}, gatewayv1.HTTPRouteRule{
		Timeouts: &gatewayv1.HTTPRouteTimeouts{Request: ptr.To(gatewayv1.Duration("1s"))}})

	m := Resolve(attachSnapshot(t,
		route("infra", "same-ns", []string{"a.example"}, []gatewayv1.ParentReference{section(parent("", "shared"), "same")}),
		route("infra", "wrong-host", []string{"a.test"}, []gatewayv1.ParentReference{section(parent("", "shared"), "same")}),
		route("plain", "other-ns", nil, []gatewayv1.ParentReference{section(parent("infra", "shared"), "same")}),
		route("labelled", "selected", nil, []gatewayv1.ParentReference{section(parent("infra", "shared"), "selector")}),
		route("plain", "not-selected", nil, []gatewayv1.ParentReference{section(parent("infra", "shared"), "selector")}),
		route("plain", "by-port", nil, []gatewayv1.ParentReference{withPort}),
		route("infra", "no-section", nil, []gatewayv1.ParentReference{section(parent("", "shared"), "absent")}),
		route("infra", "kinds", nil, []gatewayv1.ParentReference{section(parent("", "shared"), "tcp-only")}),
		route("infra", "no-cert", nil, []gatewayv1.ParentReference{section(parent("", "shared"), "no-cert")}),
		route("infra", "to-refused", nil, []gatewayv1.ParentReference{parent("", "refused")}),
		route("infra", "to-foreign", nil, []gatewayv1.ParentReference{parent("", "foreign")}),
		unsupportedHeader, unsupportedFilter, regex, prefixRedirect, timeouts,
	), testOptions)

	tests := []struct {
		route    string
		ns       string
		accepted bool
		reason   string
	}{
		{"same-ns", "infra", true, "Accepted"},
		{"wrong-host", "infra", false, "NoMatchingListenerHostname"},
		{"other-ns", "plain", false, "NotAllowedByListeners"},
		{"selected", "labelled", true, "Accepted"},
		{"not-selected", "plain", false, "NotAllowedByListeners"},
		{"by-port", "plain", true, "Accepted"},
		{"no-section", "infra", false, "NoMatchingParent"},
		{"kinds", "infra", false, "NotAllowedByListeners"},
		{"no-cert", "infra", false, "NoMatchingParent"},
		{"to-refused", "infra", false, "NoMatchingParent"},
		{"header", "infra", false, "UnsupportedValue"},
		{"filter", "infra", false, "UnsupportedValue"},
		{"regex", "infra", false, "UnsupportedValue"},
		{"prefix-redirect", "infra", false, "UnsupportedValue"},
		{"timeouts", "infra", false, "UnsupportedValue"},
	}
	for _, test := range tests {
		r := findRoute(t, m, test.ns, test.route)
		if len(r.Parents) != 1 {
			t.Errorf("route %s: %d parents, want 1", test.route, len(r.Parents))
			continue
		}
		if p := r.Parents[0]; p.Accepted != test.accepted || p.Reason != test.reason {
			t.Errorf("route %s: accepted %v reason %s (%s), want %v %s", test.route, p.Accepted, p.Reason, p.Message, test.accepted, test.reason)
		}
	}
	if r := findRoute(t, m, "infra", "to-foreign"); len(r.Parents) != 0 {
		t.Errorf("a parentRef to another controller's Gateway got a result: %+v", r.Parents[0])
	}

	shared := findGateway(t, m, "infra", "shared")
	if got := findListener(t, shared, "same").Routes; len(got) != 1 || got[0].Route.Key != key("infra", "same-ns") || got[0].Hostnames[0] != "a.example" {
		t.Errorf("listener same routes = %+v", got)
	}
	for _, name := range []string{"selector", "all"} {
		if got := findListener(t, shared, name).Routes; len(got) != 1 {
			t.Errorf("listener %s has %d routes, want 1", name, len(got))
		}
	}
}

func TestRouteCountsOncePerListener(t *testing.T) {
	m := Resolve(attachSnapshot(t,
		route("infra", "twice", []string{"a.example"}, []gatewayv1.ParentReference{parent("", "shared"), section(parent("", "shared"), "same")}),
	), testOptions)
	l := findListener(t, findGateway(t, m, "infra", "shared"), "same")
	if len(l.Routes) != 1 {
		t.Errorf("a route named twice is attached %d times, want once", len(l.Routes))
	}
	if r := findRoute(t, m, "infra", "twice"); len(r.Parents) != 2 || !r.Parents[0].Accepted || !r.Parents[1].Accepted {
		t.Errorf("parents = %+v, want both accepted", r.Parents)
	}
}

// Invariant: a route is accepted on a parent exactly when it is attached to
// one of that parent's served listeners, so status and serving agree.
func TestAcceptedRoutesAreExactlyTheAttachedRoutes(t *testing.T) {
	m := Resolve(attachSnapshot(t,
		route("infra", "a", []string{"a.example"}, []gatewayv1.ParentReference{parent("", "shared")}),
		route("infra", "b", []string{"b.test"}, []gatewayv1.ParentReference{parent("", "shared")}),
		route("plain", "c", nil, []gatewayv1.ParentReference{parent("infra", "shared")}),
		route("infra", "d", nil, []gatewayv1.ParentReference{section(parent("", "shared"), "no-cert")}),
	), testOptions)

	attached := map[string]bool{}
	for _, g := range m.Gateways {
		for _, l := range g.Listeners {
			for _, a := range l.Routes {
				if !l.Served() {
					t.Errorf("route %s attached to unserved listener %s", a.Route.Key, l.Name)
				}
				attached[g.Key.String()+"|"+a.Route.Key.String()] = true
			}
		}
	}
	for _, r := range m.Routes {
		for _, p := range r.Parents {
			if p.Accepted != attached[p.Gateway.String()+"|"+r.Key.String()] {
				t.Errorf("route %s on %s: accepted %v but attached %v", r.Key, p.Gateway, p.Accepted, !p.Accepted)
			}
		}
	}
}
