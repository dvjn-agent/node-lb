package caddyconfig

import (
	"fmt"
	"strings"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

var wellKnownPorts = map[string]int32{"http": 80, "https": 443}

// redirectLocation builds the Location template for a RequestRedirect
// filter on a listener. The port is the Gateway listener's, never the
// internal port Caddy listens on.
func redirectLocation(filter *gatewayv1.HTTPRequestRedirectFilter, protocol gatewayv1.ProtocolType, listenerPort int32) string {
	scheme := "http"
	if protocol == gatewayv1.HTTPSProtocolType {
		scheme = "https"
	}
	port := listenerPort
	if filter.Scheme != nil {
		scheme = *filter.Scheme
		port = wellKnownPorts[scheme]
	}
	if filter.Port != nil {
		port = *filter.Port
	}

	host := "{http.request.host}"
	if filter.Hostname != nil {
		host = string(*filter.Hostname)
	}
	if port != wellKnownPorts[scheme] {
		host = fmt.Sprintf("%s:%d", host, port)
	}

	path := "{http.request.uri}"
	if filter.Path != nil && filter.Path.ReplaceFullPath != nil {
		path = escapePlaceholders(*filter.Path.ReplaceFullPath) + "{http.request.uri.prefixed_query}"
	}
	return scheme + "://" + host + path
}

func escapePlaceholders(s string) string {
	return strings.NewReplacer(`{`, `\{`, `}`, `\}`).Replace(s)
}
