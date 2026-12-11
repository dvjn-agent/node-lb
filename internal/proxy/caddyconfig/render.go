package caddyconfig

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/dvjn/node-lb/internal/proxy/gatewayapi"
)

// Render builds the Caddy config for the served listeners of every group.
// Each (group, listener port) pair becomes one Caddy server on its internal
// port, so routes and certificates never cross groups.
func Render(m gatewayapi.Model, ports gatewayapi.PortMap, dataDir string) ([]byte, error) {
	cfg := config{
		Admin:   admin{Disabled: true, Config: adminConfig{Persist: false}},
		Storage: storage{Module: "file_system", Root: dataDir},
		Apps: apps{
			HTTP: httpApp{GracePeriod: "10s", Servers: map[string]*server{}},
			TLS:  tlsApp{DisableOCSPStapling: true, DisableStorageCheck: true, DisableStorageClean: true},
		},
	}

	var pems []pemCertificate
	listening := map[int32]string{}
	for _, group := range m.Groups {
		for _, port := range group.Ports {
			internal, published := ports[group.Name][port]
			if !published {
				continue
			}
			var listeners []*gatewayapi.Listener
			for _, g := range group.Gateways {
				for _, l := range g.Listeners {
					if l.Port == port && l.Served() {
						listeners = append(listeners, l)
					}
				}
			}
			if len(listeners) == 0 {
				continue
			}
			name := fmt.Sprintf("%s:%d", group.Name, port)
			if other, taken := listening[internal]; taken {
				return nil, fmt.Errorf("internal port %d is assigned to both %s and %s", internal, other, name)
			}
			listening[internal] = name
			cfg.Apps.HTTP.Servers[name] = renderServer(listeners, port, internal)
			for _, l := range listeners {
				if l.Certificate != nil {
					pems = append(pems, pemCertificate{
						Certificate: string(l.Certificate.Cert),
						Key:         string(l.Certificate.Key),
						Tags:        []string{l.Certificate.Tag},
					})
				}
			}
		}
	}
	if len(pems) > 0 {
		slices.SortFunc(pems, func(a, b pemCertificate) int { return cmp.Compare(a.Tags[0], b.Tags[0]) })
		cfg.Apps.TLS.Certificates = &certificates{LoadPEM: pems}
	}
	return json.Marshal(cfg)
}

func renderServer(listeners []*gatewayapi.Listener, port, internal int32) *server {
	slices.SortFunc(listeners, func(a, b *gatewayapi.Listener) int {
		return compareHostnames(a.Hostname, b.Hostname)
	})
	srv := &server{
		Listen:         []string{fmt.Sprintf(":%d", internal)},
		Protocols:      []string{"h1"},
		AutomaticHTTPS: autoHTTPS{Disable: true},
	}
	if listeners[0].Protocol == gatewayv1.HTTPSProtocolType {
		srv.Protocols = []string{"h1", "h2"}
		srv.StrictSNIHost = true
		var tags []string
		for _, l := range listeners {
			tags = append(tags, l.Certificate.Tag)
		}
		srv.TLSConnectionPolicies = []tlsPolicy{{CertificateSelection: certificateSelection{AnyTag: tags}}}
	}
	for _, l := range listeners {
		group := route{
			Handle:   []handler{{Handler: "subroute", Routes: append(ruleRoutes(l, port), notFound())}},
			Terminal: true,
		}
		if l.Hostname != "" {
			group.Match = []matcher{hostMatcher(l.Hostname)}
		}
		srv.Routes = append(srv.Routes, group)
	}
	srv.Routes = append(srv.Routes, notFound())
	return srv
}

type entry struct {
	host       string
	path       gatewayapi.PathMatch
	route      *gatewayapi.Route
	rule       *gatewayapi.Rule
	matchIndex int
}

func ruleRoutes(l *gatewayapi.Listener, port int32) []route {
	var entries []entry
	for _, attachment := range l.Routes {
		for _, host := range attachment.Hostnames {
			for _, rule := range attachment.Route.Rules {
				for i, path := range rule.Matches {
					entries = append(entries, entry{host: host, path: path, route: attachment.Route, rule: rule, matchIndex: i})
				}
			}
		}
	}
	slices.SortFunc(entries, compareEntries)

	var routes []route
	for _, e := range entries {
		r := route{Handle: []handler{ruleHandler(e.rule, l, port)}, Terminal: true}
		if m, ok := entryMatcher(e); ok {
			r.Match = []matcher{m}
		}
		routes = append(routes, r)
	}
	return routes
}

// compareEntries orders rule routes by Gateway API precedence: the most
// specific hostname, then Exact before PathPrefix and longer prefixes first,
// then the oldest route, then namespace/name, then rule and match order.
func compareEntries(a, b entry) int {
	if c := compareHostnames(a.host, b.host); c != 0 {
		return c
	}
	if a.path.Type != b.path.Type {
		if a.path.Type == gatewayv1.PathMatchExact {
			return -1
		}
		return 1
	}
	if c := cmp.Compare(len(b.path.Value), len(a.path.Value)); c != 0 {
		return c
	}
	ta, tb := a.route.Route.CreationTimestamp, b.route.Route.CreationTimestamp
	if !ta.Equal(&tb) {
		if ta.Before(&tb) {
			return -1
		}
		return 1
	}
	return cmp.Or(
		cmp.Compare(a.route.Key.Namespace, b.route.Key.Namespace),
		cmp.Compare(a.route.Key.Name, b.route.Key.Name),
		cmp.Compare(a.rule.Index, b.rule.Index),
		cmp.Compare(a.matchIndex, b.matchIndex),
		cmp.Compare(a.path.Value, b.path.Value),
	)
}

// compareHostnames puts exact hostnames first, then wildcards, longer
// first, then the empty hostname that matches everything.
func compareHostnames(a, b string) int {
	rank := func(host string) int {
		switch {
		case host == "":
			return 2
		case strings.HasPrefix(host, "*."):
			return 1
		}
		return 0
	}
	return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(len(b), len(a)), cmp.Compare(a, b))
}

func hostMatcher(host string) matcher {
	if suffix, wildcard := strings.CutPrefix(host, "*"); wildcard {
		pattern := `(?i)^[^.:]+(\.[^.:]+)*` + regexp.QuoteMeta(suffix) + `(:\d+)?$`
		return matcher{HeaderRegexp: map[string]regexpMatcher{"Host": {Pattern: pattern}}}
	}
	return matcher{Host: []string{host}}
}

func entryMatcher(e entry) (matcher, bool) {
	var m matcher
	if e.host != "" {
		m = hostMatcher(e.host)
	}
	switch e.path.Type {
	case gatewayv1.PathMatchExact:
		m.PathRegexp = &regexpMatcher{Pattern: "^" + regexp.QuoteMeta(e.path.Value) + "$"}
	case gatewayv1.PathMatchPathPrefix:
		if prefix := strings.TrimSuffix(e.path.Value, "/"); prefix != "" {
			m.PathRegexp = &regexpMatcher{Pattern: "^" + regexp.QuoteMeta(prefix) + "(/.*)?$"}
		}
	}
	return m, m.Host != nil || m.HeaderRegexp != nil || m.PathRegexp != nil
}

func ruleHandler(rule *gatewayapi.Rule, l *gatewayapi.Listener, port int32) handler {
	if rule.Redirect != nil {
		code := http.StatusFound
		if rule.Redirect.StatusCode != nil {
			code = *rule.Redirect.StatusCode
		}
		return handler{Handler: "static_response", StatusCode: code,
			Headers: map[string][]string{"Location": {redirectLocation(rule.Redirect, l.Protocol, port)}}}
	}
	if len(rule.Upstreams) == 0 {
		return handler{Handler: "static_response", StatusCode: http.StatusInternalServerError}
	}
	h := handler{
		Handler:       "reverse_proxy",
		LoadBalancing: &loadBalancing{SelectionPolicy: selectionPolicy{Policy: "round_robin"}, Retries: 2},
		HealthChecks:  &healthChecks{Passive: passiveHealthChecks{FailDuration: "10s", MaxFails: 1}},
		Transport:     &transport{Protocol: "http", KeepAlive: keepAlive{IdleTimeout: "5s"}},
	}
	for _, u := range rule.Upstreams {
		h.Upstreams = append(h.Upstreams, upstream{Dial: u.Addr.String()})
		if rule.Weighted {
			h.LoadBalancing.SelectionPolicy.Weights = append(h.LoadBalancing.SelectionPolicy.Weights, u.Weight)
		}
	}
	if rule.Weighted {
		h.LoadBalancing.SelectionPolicy.Policy = "weighted_round_robin"
	}
	return h
}

func notFound() route {
	return route{Handle: []handler{{Handler: "static_response", StatusCode: http.StatusNotFound}}}
}
