package gatewayapi

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/dvjn/node-lb/internal/proxy"
)

func TestClassAcceptance(t *testing.T) {
	foreign := ourClass()
	foreign.Name = "other"
	foreign.Spec.ControllerName = "example.com/other"
	withParams := ourClass()
	withParams.Name = "params"
	withParams.Spec.ParametersRef = &gatewayv1.ParametersReference{Kind: "ConfigMap", Name: "x"}

	m := Resolve(Snapshot{GatewayClasses: []gatewayv1.GatewayClass{ourClass(), foreign, withParams},
		Gateways: []gatewayv1.Gateway{func() gatewayv1.Gateway {
			g := gateway("apps", "under-params", "", 0, httpListener("http", 80, ""))
			g.Spec.GatewayClassName = "params"
			return g
		}()}}, testOptions)

	if len(m.Classes) != 2 || m.Classes["other"] != nil {
		t.Fatalf("classes = %v, want only node-lb and params", m.Classes)
	}
	if c := m.Classes["node-lb"]; !c.Accepted {
		t.Errorf("node-lb class not accepted: %+v", c)
	}
	if c := m.Classes["params"]; c.Accepted || c.Reason != "InvalidParameters" {
		t.Errorf("params class = %+v, want InvalidParameters", c)
	}
	if len(m.Gateways) != 0 {
		t.Errorf("a Gateway of a refused class was resolved: %v", m.Gateways[0].Key)
	}
}

func TestGatewayAcceptance(t *testing.T) {
	withAddress := gateway("apps", "address", "", 0, httpListener("http", 80, ""))
	withAddress.Spec.Addresses = []gatewayv1.GatewaySpecAddress{{Value: "192.0.2.1"}}
	withParams := gateway("apps", "params", "", 1, httpListener("http", 81, ""))
	withParams.Spec.Infrastructure = &gatewayv1.GatewayInfrastructure{ParametersRef: &gatewayv1.LocalParametersReference{Kind: "ConfigMap", Name: "x"}}

	m := Resolve(Snapshot{GatewayClasses: []gatewayv1.GatewayClass{ourClass()},
		Gateways: []gatewayv1.Gateway{withAddress, withParams}}, testOptions)

	if g := findGateway(t, m, "apps", "address"); g.Accepted || g.Reason != "UnsupportedAddress" {
		t.Errorf("gateway with addresses = %v %s, want UnsupportedAddress", g.Accepted, g.Reason)
	}
	if g := findGateway(t, m, "apps", "params"); g.Accepted || g.Reason != "InvalidParameters" {
		t.Errorf("gateway with parametersRef = %v %s, want InvalidParameters", g.Accepted, g.Reason)
	}
	if len(m.Groups) != 0 {
		t.Errorf("refused Gateways formed groups: %v", m.Groups)
	}
}

func TestListenerProtocols(t *testing.T) {
	passthrough := httpsListener("passthrough", 8443, "", "cert")
	passthrough.TLS.Mode = ptr.To(gatewayv1.TLSModePassthrough)
	tcp := gatewayv1.Listener{Name: "tcp", Port: 9000, Protocol: gatewayv1.TCPProtocolType}

	m := Resolve(Snapshot{GatewayClasses: []gatewayv1.GatewayClass{ourClass()},
		Gateways: []gatewayv1.Gateway{gateway("apps", "web", "", 0, httpListener("http", 80, ""), passthrough, tcp)}}, testOptions)
	g := findGateway(t, m, "apps", "web")

	if l := findListener(t, g, "http"); !l.Served() {
		t.Errorf("HTTP listener not served: %+v", l)
	}
	for _, name := range []string{"passthrough", "tcp"} {
		if l := findListener(t, g, name); l.Supported || l.Served() || l.HoldsPort() {
			t.Errorf("listener %s should be unsupported: %+v", name, l)
		}
	}
	if got := m.Groups[0].Ports; len(got) != 1 || got[0] != 80 {
		t.Errorf("group ports = %v, want only 80", got)
	}
}

func TestListenerCertificates(t *testing.T) {
	good := tlsSecret(t, "apps", "good", "a.example")
	opaque := tlsSecret(t, "apps", "opaque", "a.example")
	opaque.Type = corev1.SecretTypeOpaque
	broken := tlsSecret(t, "apps", "broken", "a.example")
	broken.Data[corev1.TLSPrivateKeyKey] = []byte("not a key")
	elsewhere := tlsSecret(t, "other", "good", "a.example")

	crossNamespace := httpsListener("cross", 443, "c.example", "good")
	crossNamespace.TLS.CertificateRefs[0].Namespace = ptr.To(gatewayv1.Namespace("other"))
	wrongKind := httpsListener("kind", 443, "d.example", "good")
	wrongKind.TLS.CertificateRefs[0].Kind = ptr.To(gatewayv1.Kind("ConfigMap"))
	noRefs := httpsListener("norefs", 443, "e.example", "good")
	noRefs.TLS.CertificateRefs = nil
	fallback := httpsListener("fallback", 443, "f.example", "missing")
	fallback.TLS.CertificateRefs = append(fallback.TLS.CertificateRefs, gatewayv1.SecretObjectReference{Name: "good"})

	m := Resolve(Snapshot{
		GatewayClasses: []gatewayv1.GatewayClass{ourClass()},
		Secrets:        []corev1.Secret{good, opaque, broken, elsewhere},
		Gateways: []gatewayv1.Gateway{gateway("apps", "web", "", 0,
			httpsListener("good", 443, "a.example", "good"),
			httpsListener("missing", 443, "b.example", "missing"),
			httpsListener("opaque", 443, "g.example", "opaque"),
			httpsListener("broken", 443, "h.example", "broken"),
			crossNamespace, wrongKind, noRefs, fallback,
		)},
	}, testOptions)
	g := findGateway(t, m, "apps", "web")

	tests := map[string]string{
		"good": "", "fallback": "",
		"missing": "InvalidCertificateRef", "opaque": "InvalidCertificateRef", "broken": "InvalidCertificateRef",
		"kind": "InvalidCertificateRef", "norefs": "InvalidCertificateRef", "cross": "RefNotPermitted",
	}
	for name, want := range tests {
		l := findListener(t, g, name)
		if l.CertReason != want {
			t.Errorf("listener %s cert reason = %q (%s), want %q", name, l.CertReason, l.CertMessage, want)
		}
		if want == "" && (l.Certificate == nil || l.Certificate.Tag != "apps/web/"+name || !l.Served()) {
			t.Errorf("listener %s should be served with tag apps/web/%s: %+v", name, name, l.Certificate)
		}
		if want != "" && (l.Certificate != nil || l.Served() || !l.HoldsPort()) {
			t.Errorf("listener %s with an unusable certificate must hold its port but not be served", name)
		}
	}
}

func TestListenerRouteKinds(t *testing.T) {
	mixed := httpListener("mixed", 80, "a.example")
	mixed.AllowedRoutes = &gatewayv1.AllowedRoutes{Kinds: []gatewayv1.RouteGroupKind{{Kind: "HTTPRoute"}, {Kind: "TCPRoute"}}}
	foreign := httpListener("foreign", 80, "b.example")
	foreign.AllowedRoutes = &gatewayv1.AllowedRoutes{Kinds: []gatewayv1.RouteGroupKind{{Kind: "GRPCRoute"}}}

	m := Resolve(Snapshot{GatewayClasses: []gatewayv1.GatewayClass{ourClass()},
		Gateways: []gatewayv1.Gateway{gateway("apps", "web", "", 0, mixed, foreign)}}, testOptions)
	g := findGateway(t, m, "apps", "web")

	if l := findListener(t, g, "mixed"); !l.InvalidKinds || !l.HTTPRouteAllowed || !l.Served() {
		t.Errorf("mixed kinds: %+v, want InvalidKinds and still serving HTTPRoute", l)
	}
	if l := findListener(t, g, "foreign"); !l.InvalidKinds || l.HTTPRouteAllowed || l.Served() {
		t.Errorf("foreign kinds: %+v, want InvalidKinds and not served", l)
	}
}

func TestListenerConflictsInsideAGateway(t *testing.T) {
	m := Resolve(Snapshot{GatewayClasses: []gatewayv1.GatewayClass{ourClass()},
		Gateways: []gatewayv1.Gateway{gateway("apps", "web", "", 0,
			httpListener("http", 8000, ""),
			httpsListener("https", 8000, "", "cert"),
			httpListener("other", 80, ""),
		)}}, testOptions)
	g := findGateway(t, m, "apps", "web")
	for _, name := range []string{"http", "https"} {
		if l := findListener(t, g, name); l.Conflict != "ProtocolConflict" || l.HoldsPort() || !strings.Contains(l.ConflictMessage, "of this Gateway") {
			t.Errorf("listener %s conflict = %q (%s), want ProtocolConflict inside this Gateway", name, l.Conflict, l.ConflictMessage)
		}
	}
	if l := findListener(t, g, "other"); l.Conflict != "" {
		t.Errorf("unrelated listener conflicted: %q", l.Conflict)
	}
}

func TestListenerConflictsAcrossAGroup(t *testing.T) {
	m := Resolve(Snapshot{GatewayClasses: []gatewayv1.GatewayClass{ourClass()},
		Gateways: []gatewayv1.Gateway{
			gateway("apps", "younger", "", 10,
				httpListener("same-host", 80, "a.example"),
				httpListener("other-host", 80, "b.example"),
				httpsListener("protocol", 8080, "", "cert")),
			gateway("apps", "older", "", 1,
				httpListener("http", 80, "a.example"),
				httpListener("alt", 8080, "")),
			gateway("apps", "elsewhere", "internal", 20,
				httpListener("http", 80, "a.example")),
		}}, testOptions)

	older := findGateway(t, m, "apps", "older")
	for _, l := range older.Listeners {
		if l.Conflict != "" {
			t.Errorf("older Gateway's listener %s lost: %s", l.Name, l.Conflict)
		}
	}
	younger := findGateway(t, m, "apps", "younger")
	if l := findListener(t, younger, "same-host"); l.Conflict != "HostnameConflict" {
		t.Errorf("same hostname on a shared port: %q, want HostnameConflict", l.Conflict)
	}
	if l := findListener(t, younger, "other-host"); l.Conflict != "" {
		t.Errorf("distinct hostname on a shared port conflicted: %q", l.Conflict)
	}
	if l := findListener(t, younger, "protocol"); l.Conflict != "ProtocolConflict" {
		t.Errorf("other protocol on a shared port: %q, want ProtocolConflict", l.Conflict)
	}
	if l := findListener(t, findGateway(t, m, "apps", "elsewhere"), "http"); l.Conflict != "" {
		t.Errorf("a Gateway in another group conflicted: %q", l.Conflict)
	}

	if len(m.Groups) != 2 || m.Groups[0].Name != "default" || m.Groups[1].Name != "internal" {
		t.Fatalf("groups = %+v, want default then internal", m.Groups)
	}
	if got := m.Groups[0].Ports; len(got) != 2 || got[0] != 80 || got[1] != 8080 {
		t.Errorf("default group ports = %v, want [80 8080]", got)
	}
}

func TestListenerHostnameOverlapAcrossAGroup(t *testing.T) {
	tests := []struct {
		name, older, newer string
		conflict           bool
	}{
		{"catch-all then specific", "", "a.example", true},
		{"specific then catch-all", "a.example", "", true},
		{"wildcard then specific", "*.example", "a.example", true},
		{"specific then wildcard", "a.b.example", "*.example", true},
		{"wildcard then narrower wildcard", "*.example", "*.a.example", true},
		{"disjoint wildcards", "*.a.example", "*.b.example", false},
		{"disjoint hostnames", "a.example", "b.example", false},
		{"wildcard and its apex", "*.example", "example", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			m := Resolve(Snapshot{GatewayClasses: []gatewayv1.GatewayClass{ourClass()},
				Gateways: []gatewayv1.Gateway{
					gateway("apps", "newer", "", 5, httpListener("http", 80, test.newer)),
					gateway("apps", "older", "", 1, httpListener("http", 80, test.older)),
				}}, testOptions)
			if l := findListener(t, findGateway(t, m, "apps", "older"), "http"); l.Conflict != "" {
				t.Errorf("the older Gateway lost: %s", l.Conflict)
			}
			l := findListener(t, findGateway(t, m, "apps", "newer"), "http")
			if got := l.Conflict == "HostnameConflict"; got != test.conflict {
				t.Errorf("newer listener conflict = %q (%s), want conflicted %v", l.Conflict, l.ConflictMessage, test.conflict)
			}
			if test.conflict && (l.Served() || !strings.Contains(l.ConflictMessage, "older Gateway apps/older")) {
				t.Errorf("conflicted listener served %v, message %q", l.Served(), l.ConflictMessage)
			}
		})
	}
}

func TestListenerOverlapInsideAGatewayIsAllowed(t *testing.T) {
	m := Resolve(Snapshot{GatewayClasses: []gatewayv1.GatewayClass{ourClass()},
		Gateways: []gatewayv1.Gateway{gateway("apps", "web", "", 0,
			httpListener("any", 80, ""), httpListener("wild", 80, "*.example"), httpListener("exact", 80, "a.example"))}}, testOptions)
	for _, l := range findGateway(t, m, "apps", "web").Listeners {
		if l.Conflict != "" {
			t.Errorf("listener %s conflicted inside one Gateway: %s", l.Name, l.Conflict)
		}
	}
}

func TestListenerConflictTieBreaksByName(t *testing.T) {
	m := Resolve(Snapshot{GatewayClasses: []gatewayv1.GatewayClass{ourClass()},
		Gateways: []gatewayv1.Gateway{
			gateway("apps", "b", "", 0, httpListener("http", 80, "")),
			gateway("apps", "a", "", 0, httpListener("http", 80, "")),
		}}, testOptions)
	if l := findListener(t, findGateway(t, m, "apps", "a"), "http"); l.Conflict != "" {
		t.Errorf("apps/a lost a tie it should win: %q", l.Conflict)
	}
	if l := findListener(t, findGateway(t, m, "apps", "b"), "http"); l.Conflict != "HostnameConflict" {
		t.Errorf("apps/b = %q, want HostnameConflict", l.Conflict)
	}
}

// A Gateway or listener that asks for TLS behaviour this gateway does not
// implement is refused rather than served with weaker client verification.
func TestTLSOptionsAreRefused(t *testing.T) {
	withTLS := gateway("apps", "mtls", "", 0, httpsListener("https", 443, "a.example", "good"))
	withTLS.Spec.TLS = &gatewayv1.GatewayTLSConfig{Frontend: &gatewayv1.FrontendTLSConfig{
		Default: gatewayv1.TLSConfig{Validation: &gatewayv1.FrontendTLSValidation{
			CACertificateRefs: []gatewayv1.ObjectReference{{Kind: "ConfigMap", Name: "ca"}}}}}}
	options := httpsListener("options", 443, "b.example", "good")
	options.TLS.Options = map[gatewayv1.AnnotationKey]gatewayv1.AnnotationValue{"example.com/min-version": "1.0"}

	s := Snapshot{
		GatewayClasses: []gatewayv1.GatewayClass{ourClass()},
		Secrets:        []corev1.Secret{tlsSecret(t, "apps", "good", "a.example", "b.example")},
		Gateways:       []gatewayv1.Gateway{withTLS, gateway("apps", "web", "", 1, options, httpListener("http", 80, ""))},
		HTTPRoutes:     []gatewayv1.HTTPRoute{route("apps", "r", nil, []gatewayv1.ParentReference{parent("", "mtls")})},
	}
	m := Resolve(s, testOptions)

	g := findGateway(t, m, "apps", "mtls")
	if g.Accepted || g.Reason != "ListenersNotValid" || g.Message != "spec.tls is not supported" {
		t.Errorf("gateway with spec.tls = %v %s %q, want refused naming spec.tls", g.Accepted, g.Reason, g.Message)
	}
	status := GatewayStatus(g, nil, false)
	if c := meta.FindStatusCondition(status.Conditions, "Programmed"); c == nil || c.Status != metav1.ConditionFalse {
		t.Errorf("Programmed = %+v, want False", c)
	}
	if p := findRoute(t, m, "apps", "r").Parents[0]; p.Accepted {
		t.Error("a route attached to a refused Gateway was accepted")
	}

	l := findListener(t, findGateway(t, m, "apps", "web"), "options")
	if l.Supported || l.HoldsPort() || l.Served() {
		t.Errorf("listener with tls.options should be refused: %+v", l)
	}
	ls := listenerStatus(l, true, 2)
	if c := meta.FindStatusCondition(ls.Conditions, "Accepted"); c == nil || c.Reason != "UnsupportedValue" {
		t.Errorf("listener Accepted = %+v, want UnsupportedValue", c)
	}

	ports, _ := proxy.AllocatePorts(m.Plan(), nil, testProxyOptions)
	if len(m.Groups) != 1 || len(m.Groups[0].Gateways) != 1 || len(ports["default"]) != 1 || ports["default"][443] != 0 {
		t.Errorf("refused Gateway or listener contributed to the group: groups %+v ports %v", m.Groups, ports)
	}
}
