package gatewayapi

import (
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/dvjn/node-lb/internal/proxy"
)

var now = metav1.NewTime(epoch.Add(time.Hour))

func wantCondition(t *testing.T, what string, conditions []metav1.Condition, conditionType string, status metav1.ConditionStatus, reason string, generation int64) {
	t.Helper()
	c := meta.FindStatusCondition(conditions, conditionType)
	if c == nil {
		t.Errorf("%s: no %s condition in %+v", what, conditionType, conditions)
		return
	}
	if c.Status != status || c.Reason != reason || c.ObservedGeneration != generation {
		t.Errorf("%s: %s = %s/%s gen %d, want %s/%s gen %d", what, conditionType, c.Status, c.Reason, c.ObservedGeneration, status, reason, generation)
	}
}

func TestClassConditions(t *testing.T) {
	params := ourClass()
	params.Name = "params"
	params.Spec.ParametersRef = &gatewayv1.ParametersReference{Kind: "ConfigMap", Name: "x"}
	m := Resolve(Snapshot{GatewayClasses: []gatewayv1.GatewayClass{ourClass(), params}}, testOptions)
	wantCondition(t, "node-lb", ClassConditions(m.Classes["node-lb"]), "Accepted", metav1.ConditionTrue, "Accepted", 1)
	wantCondition(t, "params", ClassConditions(m.Classes["params"]), "Accepted", metav1.ConditionFalse, "InvalidParameters", 1)
}

func TestGatewayStatus(t *testing.T) {
	refused := gateway("apps", "refused", "", 3, httpListener("http", 80, ""))
	refused.Spec.Addresses = []gatewayv1.GatewaySpecAddress{{Value: "192.0.2.1"}}
	m := Resolve(Snapshot{
		GatewayClasses: []gatewayv1.GatewayClass{ourClass()},
		Gateways: []gatewayv1.Gateway{
			gateway("apps", "web", "", 0, httpListener("http", 80, ""), httpsListener("https", 443, "", "missing")),
			gateway("apps", "clean", "internal", 1, httpListener("http", 80, "")),
			refused,
		},
		HTTPRoutes: []gatewayv1.HTTPRoute{
			route("apps", "a", nil, []gatewayv1.ParentReference{parent("", "web")}),
			route("apps", "b", []string{"b.example"}, []gatewayv1.ParentReference{parent("", "web")}),
		},
	}, testOptions)

	withIngress := groupService("default", map[int32]int32{80: 10080})
	withIngress.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "192.0.2.10"}, {Hostname: "lb.example"}}

	web := GatewayStatus(findGateway(t, m, "apps", "web"), &withIngress, false)
	wantCondition(t, "web", web.Conditions, "Accepted", metav1.ConditionTrue, "ListenersNotValid", 2)
	wantCondition(t, "web", web.Conditions, "Programmed", metav1.ConditionTrue, "Programmed", 2)
	wantAddresses := []gatewayv1.GatewayStatusAddress{
		{Type: ptr.To(gatewayv1.IPAddressType), Value: "192.0.2.10"},
		{Type: ptr.To(gatewayv1.HostnameAddressType), Value: "lb.example"},
	}
	if len(web.Addresses) != 2 || *web.Addresses[0].Type != *wantAddresses[0].Type || web.Addresses[0].Value != wantAddresses[0].Value ||
		*web.Addresses[1].Type != *wantAddresses[1].Type || web.Addresses[1].Value != wantAddresses[1].Value {
		t.Errorf("addresses = %+v, want %+v", web.Addresses, wantAddresses)
	}
	if len(web.Listeners) != 2 {
		t.Fatalf("listeners = %+v", web.Listeners)
	}
	httpStatus, httpsStatus := web.Listeners[0], web.Listeners[1]
	if httpStatus.AttachedRoutes != 2 || len(httpStatus.SupportedKinds) != 1 || httpStatus.SupportedKinds[0].Kind != "HTTPRoute" {
		t.Errorf("http listener status = %+v", httpStatus)
	}
	wantCondition(t, "http", httpStatus.Conditions, "Accepted", metav1.ConditionTrue, "Accepted", 2)
	wantCondition(t, "http", httpStatus.Conditions, "Programmed", metav1.ConditionTrue, "Programmed", 2)
	wantCondition(t, "http", httpStatus.Conditions, "ResolvedRefs", metav1.ConditionTrue, "ResolvedRefs", 2)
	wantCondition(t, "http", httpStatus.Conditions, "Conflicted", metav1.ConditionFalse, "NoConflicts", 2)
	wantCondition(t, "https", httpsStatus.Conditions, "ResolvedRefs", metav1.ConditionFalse, "InvalidCertificateRef", 2)
	wantCondition(t, "https", httpsStatus.Conditions, "Programmed", metav1.ConditionFalse, "Invalid", 2)
	if httpsStatus.AttachedRoutes != 0 {
		t.Errorf("unserved listener counts %d routes", httpsStatus.AttachedRoutes)
	}

	clean := GatewayStatus(findGateway(t, m, "apps", "clean"), nil, false)
	wantCondition(t, "clean", clean.Conditions, "Accepted", metav1.ConditionTrue, "Accepted", 2)
	wantCondition(t, "clean", clean.Conditions, "Programmed", metav1.ConditionFalse, "AddressNotAssigned", 2)
	if clean.Addresses != nil {
		t.Errorf("addresses without ingress = %+v", clean.Addresses)
	}
	noIngress := groupService("internal", map[int32]int32{80: 10081})
	pending := GatewayStatus(findGateway(t, m, "apps", "clean"), &noIngress, false)
	wantCondition(t, "pending", pending.Conditions, "Programmed", metav1.ConditionFalse, "AddressNotAssigned", 2)

	exhausted := GatewayStatus(findGateway(t, m, "apps", "clean"), nil, true)
	wantCondition(t, "exhausted", exhausted.Conditions, "Programmed", metav1.ConditionFalse, "NoResources", 2)

	refusedStatus := GatewayStatus(findGateway(t, m, "apps", "refused"), &withIngress, false)
	wantCondition(t, "refused", refusedStatus.Conditions, "Accepted", metav1.ConditionFalse, "UnsupportedAddress", 2)
	wantCondition(t, "refused", refusedStatus.Conditions, "Programmed", metav1.ConditionFalse, "Invalid", 2)
	if refusedStatus.Addresses != nil {
		t.Errorf("a refused Gateway got addresses %+v", refusedStatus.Addresses)
	}
}

func TestGatewayWithoutAServedListener(t *testing.T) {
	m := Resolve(Snapshot{GatewayClasses: []gatewayv1.GatewayClass{ourClass()},
		Gateways: []gatewayv1.Gateway{
			gateway("apps", "holder", "", 0, httpListener("http", 80, "")),
			gateway("apps", "shadowed", "", 1, httpListener("http", 80, "a.example")),
		}}, testOptions)
	svc := groupService("default", map[int32]int32{80: 10080})
	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "192.0.2.10"}}

	status := GatewayStatus(findGateway(t, m, "apps", "shadowed"), &svc, false)
	wantCondition(t, "shadowed", status.Conditions, "Accepted", metav1.ConditionTrue, "ListenersNotValid", 2)
	wantCondition(t, "shadowed", status.Conditions, "Programmed", metav1.ConditionFalse, "Invalid", 2)
	if status.Addresses != nil {
		t.Errorf("a Gateway serving nothing got addresses %+v", status.Addresses)
	}
	desired := proxy.DesiredService(m.Plan().Groups[0], map[int32]int32{80: 10080}, testProxyOptions)
	if got := desired.Annotations[proxy.MembersAnnotation]; got != "apps/holder" {
		t.Errorf("members annotation = %q, want only apps/holder", got)
	}
}

func TestRouteParentsAndForeignEntries(t *testing.T) {
	ref := section(parent("", "web"), "http")
	r := route("apps", "r", nil, []gatewayv1.ParentReference{ref, parent("", "absent")}, backendRule(backend("absent", 80)))
	m := Resolve(Snapshot{
		GatewayClasses: []gatewayv1.GatewayClass{ourClass()},
		Gateways:       []gatewayv1.Gateway{gateway("apps", "web", "", 0, httpListener("http", 80, ""))},
		HTTPRoutes:     []gatewayv1.HTTPRoute{r},
	}, testOptions)

	parents := RouteParents(findRoute(t, m, "apps", "r"), DefaultControllerName)
	if len(parents) != 1 {
		t.Fatalf("parents = %+v, want only the one naming our Gateway", parents)
	}
	if !equalRefs(parents[0].ParentRef, ref) || parents[0].ControllerName != DefaultControllerName {
		t.Errorf("parent = %+v, want the spec ref verbatim and our controller", parents[0])
	}
	wantCondition(t, "parent", parents[0].Conditions, "Accepted", metav1.ConditionTrue, "Accepted", 3)
	wantCondition(t, "parent", parents[0].Conditions, "ResolvedRefs", metav1.ConditionFalse, "BackendNotFound", 3)

	foreign := gatewayv1.RouteParentStatus{ParentRef: parent("", "theirs"), ControllerName: "example.com/other",
		Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted"}}}
	stale := gatewayv1.RouteParentStatus{ParentRef: parent("", "gone"), ControllerName: DefaultControllerName}
	live := r.DeepCopy()
	live.Status.Parents = []gatewayv1.RouteParentStatus{stale, foreign}

	if !ApplyRouteStatus(live, parents, DefaultControllerName, now) {
		t.Fatal("first apply reported no change")
	}
	if len(live.Status.Parents) != 2 || live.Status.Parents[0].ControllerName != "example.com/other" ||
		!equalRefs(live.Status.Parents[1].ParentRef, ref) {
		t.Errorf("parents after apply = %+v, want the foreign entry kept and the stale one replaced", live.Status.Parents)
	}
	if ApplyRouteStatus(live, RouteParents(findRoute(t, m, "apps", "r"), DefaultControllerName), DefaultControllerName, metav1.NewTime(now.Add(time.Hour))) {
		t.Error("an unchanged status reported a change")
	}
	if got := live.Status.Parents[1].Conditions[0].LastTransitionTime; !got.Equal(&now) {
		t.Errorf("transition time moved without a status change: %v", got)
	}
}

func TestApplyGatewayAndClassStatusAreNoOpsWhenUnchanged(t *testing.T) {
	g := gateway("apps", "web", "", 0, httpListener("http", 80, ""))
	class := ourClass()
	m := Resolve(Snapshot{GatewayClasses: []gatewayv1.GatewayClass{class}, Gateways: []gatewayv1.Gateway{g}}, testOptions)
	want := GatewayStatus(m.Gateways[0], nil, false)

	if !ApplyGatewayStatus(&g, want, now) {
		t.Fatal("first apply reported no change")
	}
	if ApplyGatewayStatus(&g, GatewayStatus(m.Gateways[0], nil, false), metav1.NewTime(now.Add(time.Hour))) {
		t.Error("second apply reported a change")
	}
	svc := groupService("default", map[int32]int32{80: 10080})
	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "192.0.2.10"}}
	if !ApplyGatewayStatus(&g, GatewayStatus(m.Gateways[0], &svc, false), now) {
		t.Error("a new address reported no change")
	}

	if !ApplyClassStatus(&class, ClassConditions(m.Classes["node-lb"]), now) {
		t.Error("first class apply reported no change")
	}
	if ApplyClassStatus(&class, ClassConditions(m.Classes["node-lb"]), metav1.NewTime(now.Add(time.Hour))) {
		t.Error("second class apply reported a change")
	}
}

func equalRefs(a, b gatewayv1.ParentReference) bool {
	return a.Name == b.Name && ptr.Equal(a.Namespace, b.Namespace) && ptr.Equal(a.SectionName, b.SectionName) &&
		ptr.Equal(a.Port, b.Port) && ptr.Equal(a.Group, b.Group) && ptr.Equal(a.Kind, b.Kind)
}

type record struct{ hostname, target string }

// externalDNSView re-implements how external-dns's gateway-httproute source
// reads status: an Accepted parent whose ref is in the spec, a listener that
// matches section, port, allowedRoutes and hostname, and the Gateway's
// status addresses as targets.
func externalDNSView(gateways []gatewayv1.Gateway, routes []gatewayv1.HTTPRoute, namespaces map[string]map[string]string) []record {
	var records []record
	for _, r := range routes {
		for _, status := range r.Status.Parents {
			if !meta.IsStatusConditionTrue(status.Conditions, "Accepted") {
				continue
			}
			inSpec := false
			for _, ref := range r.Spec.ParentRefs {
				inSpec = inSpec || equalRefs(ref, status.ParentRef)
			}
			if !inSpec {
				continue
			}
			namespace := r.Namespace
			if status.ParentRef.Namespace != nil {
				namespace = string(*status.ParentRef.Namespace)
			}
			for _, g := range gateways {
				if g.Namespace != namespace || string(g.Name) != string(status.ParentRef.Name) {
					continue
				}
				for _, l := range g.Spec.Listeners {
					if status.ParentRef.SectionName != nil && *status.ParentRef.SectionName != l.Name {
						continue
					}
					if status.ParentRef.Port != nil && *status.ParentRef.Port != l.Port {
						continue
					}
					if !externalDNSAllowed(l, r.Namespace, g.Namespace, namespaces) {
						continue
					}
					listenerHost := ""
					if l.Hostname != nil {
						listenerHost = string(*l.Hostname)
					}
					for _, host := range externalDNSHostnames(listenerHost, r.Spec.Hostnames) {
						if host == "" {
							continue
						}
						for _, address := range g.Status.Addresses {
							records = append(records, record{host, address.Value})
						}
					}
				}
			}
		}
	}
	slices.SortFunc(records, func(a, b record) int {
		if a.hostname != b.hostname {
			return compareStrings(a.hostname, b.hostname)
		}
		return compareStrings(a.target, b.target)
	})
	return slices.Compact(records)
}

// externalDNSHostnames intersects route hostnames with a listener hostname
// independently of the production code: a wildcard matches any name that
// ends with its suffix after at least one more label.
func externalDNSHostnames(listener string, route []gatewayv1.Hostname) []string {
	matches := func(pattern, name string) bool {
		if !strings.HasPrefix(pattern, "*.") {
			return false
		}
		return strings.HasSuffix(name, pattern[1:]) && len(name) > len(pattern)-1
	}
	if len(route) == 0 {
		return []string{listener}
	}
	var out []string
	for _, raw := range route {
		host := string(raw)
		switch {
		case listener == "", host == listener, matches(listener, host):
			out = append(out, host)
		case matches(host, listener):
			out = append(out, listener)
		}
	}
	return out
}

func compareStrings(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func externalDNSAllowed(l gatewayv1.Listener, routeNamespace, gatewayNamespace string, namespaces map[string]map[string]string) bool {
	from := gatewayv1.NamespacesFromSame
	if l.AllowedRoutes != nil && l.AllowedRoutes.Namespaces != nil && l.AllowedRoutes.Namespaces.From != nil {
		from = *l.AllowedRoutes.Namespaces.From
	}
	switch from {
	case gatewayv1.NamespacesFromAll:
		return true
	case gatewayv1.NamespacesFromSelector:
		selector, err := metav1.LabelSelectorAsSelector(l.AllowedRoutes.Namespaces.Selector)
		return err == nil && selector.Matches(labels.Set(namespaces[routeNamespace]))
	}
	return routeNamespace == gatewayNamespace
}

// Invariant: external-dns publishes exactly the hostnames that are served,
// on the address of the Gateway's own group.
func TestExternalDNSPublishesWhatIsServed(t *testing.T) {
	all := httpListener("http", 80, "*.example")
	all.AllowedRoutes = &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{From: ptr.To(gatewayv1.NamespacesFromAll)}}
	s := Snapshot{
		GatewayClasses: []gatewayv1.GatewayClass{ourClass()},
		Gateways: []gatewayv1.Gateway{
			gateway("infra", "public", "", 0, all, httpsListener("https", 443, "secure.example", "cert")),
			gateway("infra", "public-too", "", 1, httpListener("http", 80, "other.test")),
			gateway("infra", "internal", "internal", 2, httpListener("http", 80, "")),
		},
		Secrets: []corev1.Secret{tlsSecret(t, "infra", "cert", "secure.example")},
		HTTPRoutes: []gatewayv1.HTTPRoute{
			route("apps", "shop", []string{"shop.example", "shop.test"}, []gatewayv1.ParentReference{parent("infra", "public")}),
			route("infra", "secure", []string{"secure.example"}, []gatewayv1.ParentReference{section(parent("", "public"), "https")}),
			route("infra", "other", []string{"other.test"}, []gatewayv1.ParentReference{parent("", "public-too")}),
			route("infra", "wiki", []string{"wiki.internal"}, []gatewayv1.ParentReference{parent("", "internal")}),
			route("apps", "refused", []string{"refused.example"}, []gatewayv1.ParentReference{parent("infra", "internal")}),
		},
	}
	m := Resolve(s, testOptions)
	plan := m.Plan()
	ports, exhausted := proxy.AllocatePorts(plan, nil, testProxyOptions)
	var services []corev1.Service
	ips := map[string]string{"default": "192.0.2.1", "internal": "198.51.100.1"}
	for _, group := range plan.Groups {
		svc := proxy.DesiredService(group, ports[group.Name], testProxyOptions)
		svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: ips[group.Name]}}
		services = append(services, *svc)
	}

	gateways := slices.Clone(s.Gateways)
	for i := range gateways {
		for _, g := range m.Gateways {
			if g.Key == (types.NamespacedName{Namespace: gateways[i].Namespace, Name: gateways[i].Name}) {
				ApplyGatewayStatus(&gateways[i], GatewayStatus(g, proxy.GroupService(services, g.Group, testProxyOptions), exhausted[g.Group]), now)
			}
		}
	}
	routes := slices.Clone(s.HTTPRoutes)
	for i := range routes {
		ApplyRouteStatus(&routes[i], RouteParents(findRoute(t, m, routes[i].Namespace, routes[i].Name), DefaultControllerName), DefaultControllerName, now)
	}

	got := externalDNSView(gateways, routes, nil)
	want := []record{
		{"other.test", "192.0.2.1"},
		{"secure.example", "192.0.2.1"},
		{"shop.example", "192.0.2.1"},
		{"wiki.internal", "198.51.100.1"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("external-dns would publish %v, want %v", got, want)
	}

	served := map[string]bool{}
	for _, g := range m.Gateways {
		for _, l := range g.Listeners {
			for _, a := range l.Routes {
				for _, host := range a.Hostnames {
					served[host+"|"+ips[g.Group]] = true
				}
			}
		}
	}
	for _, r := range got {
		if !served[r.hostname+"|"+r.target] {
			t.Errorf("external-dns publishes %s on %s, which is not served there", r.hostname, r.target)
		}
	}
}
