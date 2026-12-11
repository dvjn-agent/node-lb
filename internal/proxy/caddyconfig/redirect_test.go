package caddyconfig

import (
	"testing"

	"k8s.io/utils/ptr"

	"github.com/dvjn/node-lb/internal/proxy"
)

func TestRedirectLocation(t *testing.T) {
	tests := []struct {
		name     string
		redirect proxy.Redirect
		protocol proxy.Protocol
		port     int32
		want     string
	}{
		{"scheme https drops the well-known port", proxy.Redirect{Scheme: ptr.To("https")},
			proxy.HTTP, 80, "https://{http.request.host}{http.request.uri}"},
		{"scheme https from a non-standard listener uses 443", proxy.Redirect{Scheme: ptr.To("https")},
			proxy.HTTP, 8080, "https://{http.request.host}{http.request.uri}"},
		{"no scheme keeps the listener port", proxy.Redirect{Hostname: ptr.To("new.example")},
			proxy.HTTP, 8080, "http://new.example:8080{http.request.uri}"},
		{"no scheme on 80 omits the port", proxy.Redirect{},
			proxy.HTTP, 80, "http://{http.request.host}{http.request.uri}"},
		{"https listener on 443", proxy.Redirect{},
			proxy.HTTPS, 443, "https://{http.request.host}{http.request.uri}"},
		{"explicit port wins", proxy.Redirect{Scheme: ptr.To("https"), Port: ptr.To(int32(8443))},
			proxy.HTTP, 80, "https://{http.request.host}:8443{http.request.uri}"},
		{"explicit well-known port is omitted", proxy.Redirect{Scheme: ptr.To("http"), Port: ptr.To(int32(80))},
			proxy.HTTPS, 443, "http://{http.request.host}{http.request.uri}"},
		{"full path replacement keeps the query", proxy.Redirect{ReplaceFullPath: ptr.To("/new/{x}")},
			proxy.HTTP, 80, `http://{http.request.host}/new/\{x\}{http.request.uri.prefixed_query}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := redirectLocation(test.redirect, test.protocol, test.port); got != test.want {
				t.Errorf("redirectLocation = %q, want %q", got, test.want)
			}
		})
	}
}
