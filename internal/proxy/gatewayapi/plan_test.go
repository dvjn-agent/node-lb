package gatewayapi

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/dvjn/node-lb/internal/proxy"
)

func describeAction(a proxy.Action) string {
	switch {
	case a.Redirect != nil:
		r := a.Redirect
		return fmt.Sprintf("redirect %d scheme=%s host=%s path=%s port=%v", r.StatusCode,
			deref(r.Scheme), deref(r.Hostname), deref(r.ReplaceFullPath), deref(r.Port))
	case a.Proxy != nil:
		var endpoints []string
		for _, u := range a.Proxy.Endpoints {
			endpoints = append(endpoints, fmt.Sprintf("%s*%d", u.Addr, u.Weight))
		}
		return fmt.Sprintf("proxy weighted=%v %s", a.Proxy.Weighted, strings.Join(endpoints, " "))
	}
	return fmt.Sprintf("respond %d", a.Respond)
}

func deref[T any](p *T) any {
	if p == nil {
		return "-"
	}
	return *p
}

func describePlan(p proxy.Plan) []string {
	var lines []string
	for _, g := range p.Groups {
		lines = append(lines, fmt.Sprintf("group %s members=%s", g.Name, strings.Join(g.Members, ",")))
		for _, s := range g.Servers {
			lines = append(lines, fmt.Sprintf("  server %d %s", s.Port, s.Protocol))
			for _, h := range s.Hosts {
				cert := "-"
				if h.Certificate != nil {
					cert = h.Certificate.Tag
				}
				lines = append(lines, fmt.Sprintf("    host %q cert=%s", h.Hostname, cert))
				for _, r := range h.Routes {
					lines = append(lines, fmt.Sprintf("      %q %s %q %s/%s/%s rule=%d match=%d %s", r.Hostname, r.Match.Path.Type, r.Match.Path.Value,
						r.Source.Kind, r.Source.Namespace, r.Source.Name, r.Rule, r.MatchIdx, describeAction(r.Action)))
				}
			}
		}
	}
	return lines
}

func TestPlanShape(t *testing.T) {
	got := describePlan(Resolve(richSnapshot(t), testOptions).Plan())
	want := []string{
		"group default members=infra/public,infra/public-too",
		"  server 80 HTTP",
		`    host "other.test" cert=-`,
		`      "other.test" PathPrefix "/" HTTPRoute/infra/other rule=0 match=0 redirect 301 scheme=https host=- path=- port=-`,
		`    host "*.example" cert=-`,
		`      "shop.example" PathPrefix "/" HTTPRoute/apps/shop rule=0 match=0 proxy weighted=true 10.0.0.1:8080*1 10.0.0.2:8080*1 10.0.1.1:8080*6`,
		`      "www.example" PathPrefix "/" HTTPRoute/apps/shop rule=0 match=0 proxy weighted=true 10.0.0.1:8080*1 10.0.0.2:8080*1 10.0.1.1:8080*6`,
		"  server 443 HTTPS",
		`    host "secure.example" cert=infra/public/secure`,
		`      "secure.example" Exact "/login" HTTPRoute/infra/secure rule=0 match=0 proxy weighted=false 10.0.1.1:8080*1`,
		`      "secure.example" PathPrefix "/api" HTTPRoute/infra/secure rule=1 match=0 proxy weighted=false 10.0.1.1:8080*1`,
		`      "secure.example" PathPrefix "/api" HTTPRoute/infra/secure-newer rule=0 match=0 proxy weighted=false 10.0.0.1:8080*1 10.0.0.2:8080*1`,
		`      "secure.example" PathPrefix "/" HTTPRoute/infra/secure rule=2 match=0 respond 500`,
		`    host "api.example" cert=infra/public-too/api`,
		`      "api.example" PathPrefix "/" HTTPRoute/infra/api rule=0 match=0 proxy weighted=false 10.0.1.1:8080*1`,
		"  server 8080 HTTP",
		"  server 8443 HTTPS",
		"group internal members=infra/internal",
		"  server 80 HTTP",
		`    host "" cert=-`,
		`      "wiki.internal" PathPrefix "/" HTTPRoute/apps/wiki rule=0 match=0 respond 500`,
		`      "wiki.internal" PathPrefix "/" HTTPRoute/apps/wiki rule=1 match=0 proxy weighted=false 10.0.1.1:8080*1`,
		"  server 443 HTTPS",
		`    host "" cert=infra/internal/https`,
		`      "wiki.internal" PathPrefix "/" HTTPRoute/infra/wiki rule=0 match=0 proxy weighted=false 10.0.0.1:8080*1 10.0.0.2:8080*1`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("plan:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestPlanRedirectDefaults(t *testing.T) {
	path := gatewayv1.HTTPRouteRule{Filters: []gatewayv1.HTTPRouteFilter{{Type: gatewayv1.HTTPRouteFilterRequestRedirect,
		RequestRedirect: &gatewayv1.HTTPRequestRedirectFilter{
			Hostname: ptr.To(gatewayv1.PreciseHostname("new.example")),
			Port:     ptr.To(int32(8443)),
			Path:     &gatewayv1.HTTPPathModifier{Type: gatewayv1.FullPathHTTPPathModifier, ReplaceFullPath: ptr.To("/moved")},
		}}}}
	m := Resolve(Snapshot{
		GatewayClasses: []gatewayv1.GatewayClass{ourClass()},
		Gateways:       []gatewayv1.Gateway{gateway("apps", "web", "", 0, httpListener("http", 80, ""))},
		HTTPRoutes:     []gatewayv1.HTTPRoute{route("apps", "moved", []string{"old.example"}, []gatewayv1.ParentReference{parent("", "web")}, path)},
	}, testOptions)
	routes := m.Plan().Groups[0].Servers[0].Hosts[0].Routes
	if got := describeAction(routes[0].Action); got != "redirect 302 scheme=- host=new.example path=/moved port=8443" {
		t.Errorf("redirect = %s", got)
	}
}

func TestPlanGroupsFollowTheModel(t *testing.T) {
	m := Resolve(richSnapshot(t), testOptions)
	plan := m.Plan()
	if len(plan.Groups) != len(m.Groups) {
		t.Fatalf("plan has %d groups, model %d", len(plan.Groups), len(m.Groups))
	}
	for i, group := range m.Groups {
		if plan.Groups[i].Name != group.Name || !slices.Equal(plan.Groups[i].Ports(), group.Ports) {
			t.Errorf("group %d = %s %v, want %s %v", i, plan.Groups[i].Name, plan.Groups[i].Ports(), group.Name, group.Ports)
		}
	}
}

type served struct {
	group    string
	port     int32
	hostname string
}

type attached struct {
	served
	route    types.NamespacedName
	hostname string
}

// Invariant: the plan serves exactly the listeners whose status says
// Programmed and exactly the routes whose status says Accepted on them, so
// serving and status cannot disagree.
func TestPlanServesExactlyTheAcceptedRoutes(t *testing.T) {
	for name, s := range map[string]Snapshot{"rich": richSnapshot(t), "attach": attachSnapshot(t,
		route("infra", "same", nil, []gatewayv1.ParentReference{parent("", "shared")}, backendRule(backend("web", 80))),
		route("labelled", "selected", []string{"a.example"}, []gatewayv1.ParentReference{parent("infra", "shared")}, backendRule(backend("web", 80))),
		route("plain", "everywhere", []string{"b.example", "c.test"}, []gatewayv1.ParentReference{parent("infra", "shared")}, backendRule(backend("web", 80))),
	)} {
		t.Run(name, func(t *testing.T) {
			m := Resolve(s, testOptions)
			accepted := map[types.NamespacedName]map[types.NamespacedName]bool{}
			for _, r := range m.Routes {
				for i, status := range RouteParents(r, DefaultControllerName) {
					if meta.IsStatusConditionTrue(status.Conditions, string(gatewayv1.RouteConditionAccepted)) {
						if accepted[r.Key] == nil {
							accepted[r.Key] = map[types.NamespacedName]bool{}
						}
						accepted[r.Key][r.Parents[i].Gateway] = true
					}
				}
			}

			wantServed, wantAttached := map[served]bool{}, map[attached]bool{}
			for _, g := range m.Gateways {
				status := GatewayStatus(g, nil, false)
				for i, l := range g.Listeners {
					if !meta.IsStatusConditionTrue(status.Listeners[i].Conditions, string(gatewayv1.ListenerConditionProgrammed)) {
						continue
					}
					key := served{g.Group, l.Port, l.Hostname}
					wantServed[key] = true
					for _, a := range l.Routes {
						if !accepted[a.Route.Key][g.Key] {
							t.Errorf("route %s is attached to %s/%s without an Accepted parent", a.Route.Key, g.Key, l.Name)
						}
						for _, host := range a.Hostnames {
							wantAttached[attached{key, a.Route.Key, host}] = true
						}
					}
				}
			}
			for route, parents := range accepted {
				for gateway := range parents {
					found := false
					for a := range wantAttached {
						found = found || (a.route == route && a.group == findGatewayGroup(m, gateway))
					}
					if !found {
						t.Errorf("route %s is Accepted on %s but attached to no programmed listener", route, gateway)
					}
				}
			}

			gotServed, gotAttached := map[served]bool{}, map[attached]bool{}
			for _, g := range m.Plan().Groups {
				for _, s := range g.Servers {
					for _, h := range s.Hosts {
						key := served{g.Name, s.Port, h.Hostname}
						gotServed[key] = true
						for _, r := range h.Routes {
							gotAttached[attached{key, types.NamespacedName{Namespace: r.Source.Namespace, Name: r.Source.Name}, r.Hostname}] = true
						}
					}
				}
			}
			if !maps.Equal(gotServed, wantServed) {
				t.Errorf("plan serves %v, status programs %v", gotServed, wantServed)
			}
			if !maps.Equal(gotAttached, wantAttached) {
				t.Errorf("plan routes %v, status accepts %v", gotAttached, wantAttached)
			}
		})
	}
}

func findGatewayGroup(m Model, key types.NamespacedName) string {
	for _, g := range m.Gateways {
		if g.Key == key {
			return g.Group
		}
	}
	return ""
}
