package domain

import (
	"net/netip"
	"testing"
)

func TestParseNodeGroupsMixedFamilies(t *testing.T) {
	groups, skipped := ParseNodeGroups("node-d",
		map[string]string{
			"node-lb.dvjn.dev/group.internal": " 100.64.0.2 , fd00::2 ",
			"unrelated.example/key":           "ignored",
		},
	)
	if len(skipped) != 0 {
		t.Fatalf("unexpected skips: %v", skipped)
	}
	want := []netip.Addr{netip.MustParseAddr("100.64.0.2"), netip.MustParseAddr("fd00::2")}
	got := groups.Groups["internal"]
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestParseNodeGroupsSkipsMalformedEntryAlone(t *testing.T) {
	groups, skipped := ParseNodeGroups("node-a",
		map[string]string{"node-lb.dvjn.dev/group.public": "not-an-ip,203.0.113.141"},
	)
	if len(groups.Groups["public"]) != 1 {
		t.Fatalf("valid entry lost: %v", groups.Groups)
	}
	if len(skipped) != 1 || skipped[0].Raw != "not-an-ip" || skipped[0].Reason != "not a valid IP address" {
		t.Fatalf("unexpected skips: %v", skipped)
	}
}

func TestParseNodeGroupsAcceptsAddressOutsideNodeStatus(t *testing.T) {
	groups, skipped := ParseNodeGroups("node-b",
		map[string]string{"node-lb.dvjn.dev/group.public": "198.51.100.9"},
	)
	if len(skipped) != 0 || len(groups.Groups["public"]) != 1 {
		t.Fatalf("got groups %v skips %v", groups.Groups, skipped)
	}
}

func TestParseNodeGroupsEmptyEntriesIgnored(t *testing.T) {
	groups, skipped := ParseNodeGroups("node-c",
		map[string]string{"node-lb.dvjn.dev/group.public": "203.0.113.1,,"},
	)
	if len(skipped) != 0 || len(groups.Groups["public"]) != 1 {
		t.Fatalf("got groups %v skips %v", groups.Groups, skipped)
	}
}

func TestParseNodeGroupsDeduplicatesRepeatedAddresses(t *testing.T) {
	groups, skipped := ParseNodeGroups("node-a",
		map[string]string{"node-lb.dvjn.dev/group.public": "203.0.113.141,203.0.113.141"},
	)
	if len(skipped) != 0 || len(groups.Groups["public"]) != 1 {
		t.Fatalf("repeated address must appear once: groups=%v skips=%v", groups.Groups, skipped)
	}
}
