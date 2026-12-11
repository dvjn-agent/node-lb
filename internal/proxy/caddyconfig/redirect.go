package caddyconfig

import (
	"fmt"
	"strings"

	"github.com/dvjn/node-lb/internal/proxy"
)

var wellKnownPorts = map[string]int32{"http": 80, "https": 443}

// redirectLocation builds the Location template for a redirect on a server.
// The port is the listener's, never the internal port Caddy listens on.
func redirectLocation(redirect proxy.Redirect, protocol proxy.Protocol, listenerPort int32) string {
	scheme := "http"
	if protocol == proxy.HTTPS {
		scheme = "https"
	}
	port := listenerPort
	if redirect.Scheme != nil {
		scheme = *redirect.Scheme
		port = wellKnownPorts[scheme]
	}
	if redirect.Port != nil {
		port = *redirect.Port
	}

	host := "{http.request.host}"
	if redirect.Hostname != nil {
		host = *redirect.Hostname
	}
	if port != wellKnownPorts[scheme] {
		host = fmt.Sprintf("%s:%d", host, port)
	}

	path := "{http.request.uri}"
	if redirect.ReplaceFullPath != nil {
		path = escapePlaceholders(*redirect.ReplaceFullPath) + "{http.request.uri.prefixed_query}"
	}
	return scheme + "://" + host + path
}

func escapePlaceholders(s string) string {
	return strings.NewReplacer(`{`, `\{`, `}`, `\}`).Replace(s)
}
