package caddyconfig

import (
	"testing"

	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestRedirectLocation(t *testing.T) {
	tests := []struct {
		name     string
		filter   gatewayv1.HTTPRequestRedirectFilter
		protocol gatewayv1.ProtocolType
		port     int32
		want     string
	}{
		{"scheme https drops the well-known port", gatewayv1.HTTPRequestRedirectFilter{Scheme: ptr.To("https")},
			gatewayv1.HTTPProtocolType, 80, "https://{http.request.host}{http.request.uri}"},
		{"scheme https from a non-standard listener uses 443", gatewayv1.HTTPRequestRedirectFilter{Scheme: ptr.To("https")},
			gatewayv1.HTTPProtocolType, 8080, "https://{http.request.host}{http.request.uri}"},
		{"no scheme keeps the listener port", gatewayv1.HTTPRequestRedirectFilter{Hostname: ptr.To(gatewayv1.PreciseHostname("new.example"))},
			gatewayv1.HTTPProtocolType, 8080, "http://new.example:8080{http.request.uri}"},
		{"no scheme on 80 omits the port", gatewayv1.HTTPRequestRedirectFilter{},
			gatewayv1.HTTPProtocolType, 80, "http://{http.request.host}{http.request.uri}"},
		{"https listener on 443", gatewayv1.HTTPRequestRedirectFilter{},
			gatewayv1.HTTPSProtocolType, 443, "https://{http.request.host}{http.request.uri}"},
		{"explicit port wins", gatewayv1.HTTPRequestRedirectFilter{Scheme: ptr.To("https"), Port: ptr.To(int32(8443))},
			gatewayv1.HTTPProtocolType, 80, "https://{http.request.host}:8443{http.request.uri}"},
		{"explicit well-known port is omitted", gatewayv1.HTTPRequestRedirectFilter{Scheme: ptr.To("http"), Port: ptr.To(int32(80))},
			gatewayv1.HTTPSProtocolType, 443, "http://{http.request.host}{http.request.uri}"},
		{"full path replacement keeps the query", gatewayv1.HTTPRequestRedirectFilter{Path: &gatewayv1.HTTPPathModifier{
			Type: gatewayv1.FullPathHTTPPathModifier, ReplaceFullPath: ptr.To("/new/{x}")}},
			gatewayv1.HTTPProtocolType, 80, `http://{http.request.host}/new/\{x\}{http.request.uri.prefixed_query}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := redirectLocation(&test.filter, test.protocol, test.port); got != test.want {
				t.Errorf("redirectLocation = %q, want %q", got, test.want)
			}
		})
	}
}
