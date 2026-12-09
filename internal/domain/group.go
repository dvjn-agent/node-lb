package domain

import (
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strings"
)

// NodeGroups holds the advertised addresses of one node by group. Clients use
// advertised addresses; Local maps the ones whose packets reach the node under
// another destination address, as behind a 1:1 NAT.
type NodeGroups struct {
	Node   string
	Groups map[string][]netip.Addr
	Local  map[netip.Addr]netip.Addr
}

// LocalAddress returns the destination address that packets for an advertised
// address carry when they reach the node.
func (n NodeGroups) LocalAddress(advertised netip.Addr) netip.Addr {
	if local, translated := n.Local[advertised]; translated {
		return local
	}
	return advertised
}

type SkippedAddress struct {
	Node   string
	Group  string
	Raw    string
	Reason string
}

// ParseNodeGroups parses valid entries from group annotations. An entry is an
// address, or "<advertised>@<local>" for a translated address. Groups are read
// in name order so conflicting entries are skipped deterministically.
func ParseNodeGroups(name string, annotations map[string]string) (NodeGroups, []SkippedAddress) {
	groups := NodeGroups{Node: name, Groups: map[string][]netip.Addr{}, Local: map[netip.Addr]netip.Addr{}}
	var skipped []SkippedAddress

	var keys []string
	for key := range annotations {
		if group, isGroupKey := strings.CutPrefix(key, GroupAnnotationPrefix); isGroupKey && group != "" {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)

	seen := map[string]map[netip.Addr]bool{}
	localFor := map[netip.Addr]netip.Addr{}
	advertisedFor := map[netip.Addr]netip.Addr{}

	for _, key := range keys {
		group := strings.TrimPrefix(key, GroupAnnotationPrefix)
		for _, entry := range strings.Split(annotations[key], ",") {
			entry = strings.TrimSpace(entry)
			if entry == "" {
				continue
			}
			advertised, local, err := parseEntry(entry)
			if err != nil {
				skipped = append(skipped, SkippedAddress{name, group, entry, err.Error()})
				continue
			}
			// The rules match the local address, so each side of a mapping
			// must be unique on the node.
			if mapped, used := localFor[advertised]; used && mapped != local {
				skipped = append(skipped, SkippedAddress{name, group, entry,
					fmt.Sprintf("advertised address %s is already mapped to local address %s", advertised, mapped)})
				continue
			}
			if mapped, used := advertisedFor[local]; used && mapped != advertised {
				skipped = append(skipped, SkippedAddress{name, group, entry,
					fmt.Sprintf("local address %s is already used by advertised address %s", local, mapped)})
				continue
			}
			localFor[advertised] = local
			advertisedFor[local] = advertised
			if local != advertised {
				groups.Local[advertised] = local
			}

			// Avoid duplicate bindings from repeated entries.
			if seen[group] == nil {
				seen[group] = map[netip.Addr]bool{}
			}
			if seen[group][advertised] {
				continue
			}
			seen[group][advertised] = true
			groups.Groups[group] = append(groups.Groups[group], advertised)
		}
	}

	return groups, skipped
}

func parseEntry(entry string) (advertised, local netip.Addr, err error) {
	advertisedRaw, localRaw, translated := strings.Cut(entry, "@")
	advertised, err = netip.ParseAddr(advertisedRaw)
	if err != nil {
		return netip.Addr{}, netip.Addr{}, errors.New("not a valid IP address")
	}
	advertised = advertised.Unmap()
	if !translated {
		return advertised, advertised, nil
	}
	local, err = netip.ParseAddr(localRaw)
	if err != nil {
		return netip.Addr{}, netip.Addr{}, errors.New("local address is not a valid IP address")
	}
	local = local.Unmap()
	if advertised.Is4() != local.Is4() {
		return netip.Addr{}, netip.Addr{}, errors.New("advertised and local addresses are from different IP families")
	}
	return advertised, local, nil
}
