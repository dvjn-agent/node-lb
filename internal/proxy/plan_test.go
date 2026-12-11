package proxy

import (
	"slices"
	"testing"
	"time"
)

func TestCompareHostnames(t *testing.T) {
	hosts := []string{"", "*.example", "a.example", "*.a.example", "bb.example", "b.example"}
	slices.SortFunc(hosts, CompareHostnames)
	want := []string{"bb.example", "a.example", "b.example", "*.a.example", "*.example", ""}
	if !slices.Equal(hosts, want) {
		t.Errorf("order = %q, want %q", hosts, want)
	}
}

func TestCompareRoutes(t *testing.T) {
	epoch := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	route := func(name, host string, pathType PathType, path string, age, rule, match int) Route {
		return Route{Hostname: host, Match: Match{Path: PathMatch{Type: pathType, Value: path}},
			Source: Source{Kind: "HTTPRoute", Namespace: "apps", Name: name, Created: epoch.Add(time.Duration(age) * time.Second)},
			Rule:   rule, MatchIdx: match}
	}
	ordered := []Route{
		route("exact-host", "a.example", PathPrefix, "/", 9, 0, 0),
		route("wild-host", "*.example", PathPrefix, "/", 9, 0, 0),
		route("exact-path", "", PathExact, "/a", 9, 0, 0),
		route("long-prefix", "", PathPrefix, "/abc", 9, 0, 0),
		route("older", "", PathPrefix, "/ab", 1, 0, 0),
		route("a-name", "", PathPrefix, "/ab", 5, 0, 0),
		route("b-name", "", PathPrefix, "/ab", 5, 0, 0),
		route("b-name", "", PathPrefix, "/ab", 5, 1, 0),
		route("b-name", "", PathPrefix, "/ab", 5, 1, 1),
	}
	shuffled := slices.Clone(ordered)
	slices.Reverse(shuffled)
	slices.SortFunc(shuffled, CompareRoutes)
	for i := range ordered {
		if shuffled[i].Source.Name != ordered[i].Source.Name || shuffled[i].Rule != ordered[i].Rule || shuffled[i].MatchIdx != ordered[i].MatchIdx {
			t.Errorf("position %d = %+v, want %+v", i, shuffled[i], ordered[i])
		}
	}
}

func TestGroupPorts(t *testing.T) {
	g := Group{Servers: []Server{{Port: 80}, {Port: 443}}}
	if got := g.Ports(); !slices.Equal(got, []int32{80, 443}) {
		t.Errorf("ports = %v", got)
	}
}
