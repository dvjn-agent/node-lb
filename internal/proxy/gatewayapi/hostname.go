package gatewayapi

import (
	"slices"
	"strings"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// intersectHostnames returns the hostnames a route serves on a listener. An
// empty string stands for every hostname. No result means the route does not
// attach to the listener.
func intersectHostnames(listener string, route []gatewayv1.Hostname) []string {
	if len(route) == 0 {
		return []string{listener}
	}
	var hosts []string
	for _, raw := range route {
		host := string(raw)
		switch {
		case listener == "" || host == listener:
			hosts = append(hosts, host)
		case covers(listener, host):
			hosts = append(hosts, host)
		case covers(host, listener):
			hosts = append(hosts, listener)
		}
	}
	slices.Sort(hosts)
	return slices.Compact(hosts)
}

// hostnamesOverlap reports whether some request hostname matches both
// listener hostnames. An empty hostname matches every request.
func hostnamesOverlap(a, b string) bool {
	return a == "" || b == "" || a == b || covers(a, b) || covers(b, a)
}

// covers reports whether wildcard matches host, which may itself be a
// wildcard. A wildcard stands for one or more labels.
func covers(wildcard, host string) bool {
	suffix, ok := strings.CutPrefix(wildcard, "*")
	if !ok {
		return false
	}
	prefix, under := strings.CutSuffix(host, suffix)
	return under && prefix != "" && prefix != "*"
}
