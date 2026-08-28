package domain

import (
	"net/netip"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestArbitrateUIDTiebreakIsDeterministic(t *testing.T) {
	key := PortKey{Addr: netip.MustParseAddr("203.0.113.1"), Proto: corev1.ProtocolTCP, Port: 443}
	first := Claim{Key: key, Service: types.NamespacedName{Name: "aa"}, CreationTimestamp: 5, UID: "aa"}
	second := Claim{Key: key, Service: types.NamespacedName{Name: "bb"}, CreationTimestamp: 5, UID: "bb"}

	forwardWon, _ := Arbitrate([]Claim{first, second}, nil, nil)
	reverseWon, _ := Arbitrate([]Claim{second, first}, nil, nil)
	if forwardWon[key].Service != reverseWon[key].Service {
		t.Fatalf("tiebreak depends on order: %v vs %v", forwardWon[key], reverseWon[key])
	}
	if forwardWon[key].UID != "aa" {
		t.Fatalf("lowest UID must win the tie, got %v", forwardWon[key])
	}
}

func TestArbitrateAbandonedOwnerFallsThrough(t *testing.T) {
	key := PortKey{Addr: netip.MustParseAddr("203.0.113.1"), Proto: corev1.ProtocolTCP, Port: 443}
	claim := Claim{Key: key, Service: types.NamespacedName{Name: "live"}, CreationTimestamp: 9, UID: "live"}
	owners := map[PortKey]types.NamespacedName{key: {Name: "deleted"}}

	won, lost := Arbitrate([]Claim{claim}, owners, nil)
	if won[key].Service.Name != "live" || len(lost) != 0 {
		t.Fatalf("abandoned key must pass to the live claimant: won=%v lost=%v", won, lost)
	}
}
