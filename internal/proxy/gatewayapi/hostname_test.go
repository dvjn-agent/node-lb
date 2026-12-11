package gatewayapi

import (
	"slices"
	"testing"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestIntersectHostnames(t *testing.T) {
	tests := []struct {
		name     string
		listener string
		route    []string
		want     []string
	}{
		{"both empty match every host", "", nil, []string{""}},
		{"empty listener takes route hosts", "", []string{"b.example", "a.example"}, []string{"a.example", "b.example"}},
		{"empty route takes listener host", "a.example", nil, []string{"a.example"}},
		{"equal", "a.example", []string{"a.example"}, []string{"a.example"}},
		{"different", "a.example", []string{"b.example"}, nil},
		{"listener wildcard covers route host", "*.example", []string{"a.example"}, []string{"a.example"}},
		{"listener wildcard covers several labels", "*.example", []string{"a.b.example"}, []string{"a.b.example"}},
		{"wildcard does not cover its apex", "*.example", []string{"example"}, nil},
		{"route wildcard covers listener host", "a.example", []string{"*.example"}, []string{"a.example"}},
		{"both wildcards keep the narrower", "*.example", []string{"*.a.example"}, []string{"*.a.example"}},
		{"both wildcards keep the narrower listener", "*.a.example", []string{"*.example"}, []string{"*.a.example"}},
		{"equal wildcards", "*.example", []string{"*.example"}, []string{"*.example"}},
		{"mixed keeps only intersecting", "*.example", []string{"a.example", "other.test"}, []string{"a.example"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var route []gatewayv1.Hostname
			for _, host := range test.route {
				route = append(route, gatewayv1.Hostname(host))
			}
			if got := intersectHostnames(test.listener, route); !slices.Equal(got, test.want) {
				t.Errorf("intersectHostnames(%q, %v) = %q, want %q", test.listener, test.route, got, test.want)
			}
		})
	}
}
