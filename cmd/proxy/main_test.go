package main

import "testing"

// Invariant: the proxy never elects a leader, so no pod holds a lease or
// differs from another.
func TestProxyNeverElectsALeader(t *testing.T) {
	for _, layer7 := range []bool{false, true} {
		options, err := managerOptions(layer7)
		if err != nil {
			t.Fatal(err)
		}
		if options.LeaderElection || options.LeaderElectionID != "" {
			t.Errorf("layer7=%v: leader election %v with lease %q", layer7, options.LeaderElection, options.LeaderElectionID)
		}
	}
}
