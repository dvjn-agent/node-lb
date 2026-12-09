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

func TestParseNodeGroupsTranslatedAddress(t *testing.T) {
	groups, skipped := ParseNodeGroups("node-a",
		map[string]string{"node-lb.dvjn.dev/group.public": "203.0.113.141@10.0.0.23, 198.51.100.9"},
	)
	if len(skipped) != 0 {
		t.Fatalf("unexpected skips: %v", skipped)
	}
	advertised := netip.MustParseAddr("203.0.113.141")
	plain := netip.MustParseAddr("198.51.100.9")
	got := groups.Groups["public"]
	if len(got) != 2 || got[0] != advertised || got[1] != plain {
		t.Fatalf("groups list advertised addresses: got %v", got)
	}
	if local := groups.LocalAddress(advertised); local != netip.MustParseAddr("10.0.0.23") {
		t.Fatalf("local address of %s = %s, want 10.0.0.23", advertised, local)
	}
	if local := groups.LocalAddress(plain); local != plain {
		t.Fatalf("plain address must be its own local address, got %s", local)
	}
}

func TestParseNodeGroupsRejectsInvalidTranslations(t *testing.T) {
	cases := map[string]string{
		"203.0.113.141@not-an-ip": "local address is not a valid IP address",
		"203.0.113.141@fd00::1":   "advertised and local addresses are from different IP families",
	}
	for entry, reason := range cases {
		groups, skipped := ParseNodeGroups("node-a", map[string]string{"node-lb.dvjn.dev/group.public": entry})
		if len(groups.Groups["public"]) != 0 || len(skipped) != 1 || skipped[0].Reason != reason {
			t.Fatalf("%s: groups=%v skips=%v, want one skip with %q", entry, groups.Groups, skipped, reason)
		}
	}
}

func TestParseNodeGroupsSkipsConflictingMappingsDeterministically(t *testing.T) {
	annotations := map[string]string{
		"node-lb.dvjn.dev/group.a": "203.0.113.1@10.0.0.23",
		"node-lb.dvjn.dev/group.b": "203.0.113.2@10.0.0.23",
		"node-lb.dvjn.dev/group.c": "203.0.113.1@10.0.0.99",
		"node-lb.dvjn.dev/group.d": "203.0.113.1@10.0.0.23",
	}
	for range 20 {
		groups, skipped := ParseNodeGroups("node-a", annotations)
		if len(skipped) != 2 || skipped[0].Group != "b" || skipped[1].Group != "c" {
			t.Fatalf("skips = %v, want groups b and c skipped", skipped)
		}
		if len(groups.Groups["a"]) != 1 || len(groups.Groups["d"]) != 1 {
			t.Fatalf("an identical mapping in another group must be kept: %v", groups.Groups)
		}
	}
}
