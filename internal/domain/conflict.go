package domain

import (
	"net/netip"
	"sort"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

// PortKey uniquely identifies a frontend binding.
type PortKey struct {
	Addr  netip.Addr
	Proto corev1.Protocol
	Port  int32
}

type Claim struct {
	Key     PortKey
	Service types.NamespacedName
	// CreationTimestamp and UID provide deterministic precedence.
	CreationTimestamp int64
	UID               types.UID
}

type ConflictLoss struct {
	Claim Claim
	Owner types.NamespacedName
}

// Arbitrate preserves live owners, then selects the oldest fresh claim.
func Arbitrate(claims []Claim, existingOwners map[PortKey]types.NamespacedName, liveServices map[types.NamespacedName]bool) (map[PortKey]Claim, []ConflictLoss) {
	byKey := map[PortKey][]Claim{}
	for _, claim := range claims {
		byKey[claim.Key] = append(byKey[claim.Key], claim)
	}

	won := map[PortKey]Claim{}
	var lost []ConflictLoss

	for key, contenders := range byKey {
		sort.Slice(contenders, func(i, j int) bool {
			if contenders[i].CreationTimestamp != contenders[j].CreationTimestamp {
				return contenders[i].CreationTimestamp < contenders[j].CreationTimestamp
			}
			return contenders[i].UID < contenders[j].UID
		})

		owner, held := existingOwners[key]
		winnerIndex := -1
		if held {
			for i, contender := range contenders {
				if contender.Service == owner {
					winnerIndex = i
					break
				}
			}
			if winnerIndex < 0 && liveServices[owner] {
				// A live owner keeps the key during transient unavailability.
				for _, contender := range contenders {
					lost = append(lost, ConflictLoss{Claim: contender, Owner: owner})
				}
				continue
			}
		}
		if winnerIndex < 0 {
			winnerIndex = 0
		}

		winner := contenders[winnerIndex]
		won[key] = winner
		for _, contender := range contenders {
			if contender.Service != winner.Service {
				lost = append(lost, ConflictLoss{Claim: contender, Owner: winner.Service})
			}
		}
	}

	sort.Slice(lost, func(i, j int) bool {
		if lost[i].Claim.Service != lost[j].Claim.Service {
			return lost[i].Claim.Service.String() < lost[j].Claim.Service.String()
		}
		return lost[i].Claim.Key.Less(lost[j].Claim.Key)
	})

	return won, lost
}
