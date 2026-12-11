package domain

import (
	"testing"
	"time"
)

// leaseStep observes version at the offset; "-" deletes and "" restarts.
type leaseStep struct {
	at      time.Duration
	version string
}

func TestForwarderObservations(t *testing.T) {
	const lease = "forwarder-node-a"
	type check struct {
		at   time.Duration
		want bool
	}
	cases := map[string]struct {
		steps  []leaseStep
		checks []check
	}{
		"never seen counts only after the grace": {
			checks: []check{{0, true}, {ForwarderGracePeriod - time.Second, true}, {ForwarderGracePeriod, false}},
		},
		"renewals keep it reporting": {
			steps:  []leaseStep{{0, "a"}, {10 * time.Second, "b"}, {20 * time.Second, "c"}},
			checks: []check{{20*time.Second + ForwarderStaleAfter - time.Second, true}, {20*time.Second + ForwarderStaleAfter, false}},
		},
		"an unchanged Lease goes stale on the controller's clock": {
			steps:  []leaseStep{{0, "a"}, {10 * time.Second, "a"}, {20 * time.Second, "a"}},
			checks: []check{{ForwarderStaleAfter - time.Second, true}, {ForwarderStaleAfter, false}},
		},
		"a Lease first seen stale, as after a restart, gets the full threshold": {
			steps:  []leaseStep{{time.Hour, "renewed-an-hour-ago"}},
			checks: []check{{time.Hour + ForwarderStaleAfter - time.Second, true}, {time.Hour + ForwarderStaleAfter, false}},
		},
		"a restart resets every present Lease": {
			steps:  []leaseStep{{0, "a"}, {time.Minute, ""}},
			checks: []check{{time.Minute + ForwarderStaleAfter - time.Second, true}, {time.Minute + ForwarderStaleAfter, false}},
		},
		"a deleted Lease is stale the threshold after the deletion": {
			steps:  []leaseStep{{0, "a"}, {ForwarderGracePeriod * 2, "-"}},
			checks: []check{{ForwarderGracePeriod*2 + ForwarderStaleAfter - time.Second, true}, {ForwarderGracePeriod*2 + ForwarderStaleAfter, false}},
		},
		"a recreated Lease reports again": {
			steps:  []leaseStep{{0, "a"}, {time.Second, "-"}, {time.Hour, "b"}},
			checks: []check{{time.Hour + time.Second, true}},
		},
	}
	for name, c := range cases {
		started := time.Unix(1000, 0)
		observations := ForwarderObservations{}
		for _, step := range c.steps {
			now := started.Add(step.at)
			switch step.version {
			case "-":
				observations.Deleted(lease, now)
			case "":
				observations.Restart(now)
			default:
				observations.Observe(lease, step.version, now)
			}
		}
		for _, check := range c.checks {
			now := started.Add(check.at)
			got, changesAt := observations.Reporting(lease, started, now)
			if got != check.want {
				t.Errorf("%s: at +%s reporting = %v, want %v", name, check.at, got, check.want)
			}
			if got && !changesAt.After(now) {
				t.Errorf("%s: at +%s reporting until %v, which is not later", name, check.at, changesAt)
			}
		}
	}
}

func TestForwarderObservationsIgnoreTheForwardersClock(t *testing.T) {
	started := time.Unix(1000, 0)
	behind, ahead := ForwarderObservations{}, ForwarderObservations{}
	for i := range 4 {
		now := started.Add(time.Duration(i) * 10 * time.Second)
		behind.Observe("lease", now.Add(-time.Hour).String(), now)
		ahead.Observe("lease", now.Add(time.Hour).String(), now)
	}
	now := started.Add(40 * time.Second)
	for name, observations := range map[string]ForwarderObservations{"behind": behind, "ahead": ahead} {
		if reporting, _ := observations.Reporting("lease", started, now); !reporting {
			t.Errorf("a forwarder an hour %s is withdrawn while renewing", name)
		}
		if reporting, _ := observations.Reporting("lease", started, now.Add(ForwarderStaleAfter)); reporting {
			t.Errorf("a forwarder an hour %s still reports after it stopped", name)
		}
	}
}

func TestRenewedAndReporting(t *testing.T) {
	started := time.Unix(1000, 0)
	o := ForwarderObservations{}
	o.Observe("lease", "a", started)
	if o.RenewedAndReporting("lease", started) {
		t.Error("a Lease seen once counts as renewed")
	}
	o.Observe("lease", "b", started.Add(10*time.Second))
	if !o.RenewedAndReporting("lease", started.Add(11*time.Second)) {
		t.Error("a Lease seen renewing does not count")
	}
	if o.RenewedAndReporting("lease", started.Add(10*time.Second+ForwarderStaleAfter)) {
		t.Error("a stale Lease counts as renewed and reporting")
	}
	o.Restart(started.Add(time.Minute))
	if o.RenewedAndReporting("lease", started.Add(time.Minute)) {
		t.Error("a restart kept a renewal it has not seen since")
	}
	if o.RenewedAndReporting("missing", started) {
		t.Error("a missing Lease counts")
	}
}

func TestForwarderLeaseName(t *testing.T) {
	if got := ForwarderLeaseName("node-a"); got != "forwarder-node-a" {
		t.Errorf("lease name = %q", got)
	}
}
