package domain

import (
	"net/netip"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

type OwnershipConflict struct {
	Key     PortKey
	Kept    types.NamespacedName
	Dropped types.NamespacedName
}

// BoundAddresses returns recorded addresses and whether ownership exists.
func BoundAddresses(service *corev1.Service) (map[netip.Addr]bool, bool) {
	value, present := service.Annotations[BoundAnnotation]
	if !present {
		return nil, false
	}
	addresses := map[netip.Addr]bool{}
	for _, key := range ParseBoundKeys(value) {
		addresses[key.Addr] = true
	}
	return addresses, true
}

// ExistingOwners restores deterministic ownership from bound annotations.
func ExistingOwners(services []*corev1.Service) (map[PortKey]types.NamespacedName, []OwnershipConflict) {
	sorted := append([]*corev1.Service(nil), services...)
	sort.Slice(sorted, func(i, j int) bool {
		if !sorted[i].CreationTimestamp.Equal(&sorted[j].CreationTimestamp) {
			return sorted[i].CreationTimestamp.Before(&sorted[j].CreationTimestamp)
		}
		return sorted[i].UID < sorted[j].UID
	})

	owners := map[PortKey]types.NamespacedName{}
	var conflicts []OwnershipConflict
	for _, service := range sorted {
		name := types.NamespacedName{Namespace: service.Namespace, Name: service.Name}
		for _, key := range ParseBoundKeys(service.Annotations[BoundAnnotation]) {
			if owner, held := owners[key]; held {
				conflicts = append(conflicts, OwnershipConflict{Key: key, Kept: owner, Dropped: name})
				continue
			}
			owners[key] = name
		}
	}
	return owners, conflicts
}

// ParseBoundKeys drops malformed annotation entries.
func ParseBoundKeys(value string) []PortKey {
	var keys []PortKey
	for _, entry := range strings.Split(value, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		parts := strings.Split(entry, "/")
		if len(parts) != 3 {
			continue
		}
		addr, err := netip.ParseAddr(parts[0])
		if err != nil {
			continue
		}
		port, err := strconv.ParseInt(parts[2], 10, 32)
		if err != nil {
			continue
		}
		keys = append(keys, PortKey{Addr: addr.Unmap(), Proto: corev1.Protocol(parts[1]), Port: int32(port)})
	}
	return keys
}
