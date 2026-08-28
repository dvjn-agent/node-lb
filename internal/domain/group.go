package domain

import (
	"net/netip"
	"strings"
)

type NodeGroups struct {
	Node   string
	Groups map[string][]netip.Addr
}

type SkippedAddress struct {
	Node   string
	Group  string
	Raw    string
	Reason string
}

// ParseNodeGroups parses valid addresses from group annotations.
func ParseNodeGroups(name string, annotations map[string]string) (NodeGroups, []SkippedAddress) {
	groups := NodeGroups{Node: name, Groups: map[string][]netip.Addr{}}
	var skipped []SkippedAddress
	seen := map[string]map[netip.Addr]bool{}

	for key, value := range annotations {
		group, isGroupKey := strings.CutPrefix(key, GroupAnnotationPrefix)
		if !isGroupKey || group == "" {
			continue
		}
		for _, entry := range strings.Split(value, ",") {
			entry = strings.TrimSpace(entry)
			if entry == "" {
				continue
			}
			addr, err := netip.ParseAddr(entry)
			if err != nil {
				skipped = append(skipped, SkippedAddress{name, group, entry, "not a valid IP address"})
				continue
			}
			addr = addr.Unmap()
			// Avoid duplicate bindings from repeated entries.
			if seen[group] == nil {
				seen[group] = map[netip.Addr]bool{}
			}
			if seen[group][addr] {
				continue
			}
			seen[group][addr] = true
			groups.Groups[group] = append(groups.Groups[group], addr)
		}
	}

	return groups, skipped
}
