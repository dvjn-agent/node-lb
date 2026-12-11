package domain

import "time"

const (
	// ForwarderLeaseLabel marks forwarder Leases so the controller caches
	// only them.
	ForwarderLeaseLabel      = "app.kubernetes.io/managed-by"
	ForwarderLeaseLabelValue = "node-lb-forwarder"

	// ForwarderLeasePrefix names each node's forwarder Lease,
	// forwarder-<node>, in node-lb's namespace.
	ForwarderLeasePrefix = "forwarder-"

	// ForwarderRenewInterval is how often a forwarder whose last nftables
	// sync succeeded renews its Lease.
	ForwarderRenewInterval = 10 * time.Second

	// ForwarderStaleAfter tolerates two missed renewals.
	ForwarderStaleAfter = 30 * time.Second

	// ForwarderGracePeriod covers a forwarder's image pull and first sync on
	// a node, so a controller that starts before its forwarders, as on an
	// upgrade from 0.2.0, withdraws nothing.
	ForwarderGracePeriod = 2 * time.Minute

	// NotReporting is the withdrawal reason for a stale or missing Lease.
	NotReporting = "forwarder not reporting"
)

// ForwarderLeaseName returns the name of a node's forwarder Lease.
func ForwarderLeaseName(node string) string {
	return ForwarderLeasePrefix + node
}

// ForwarderObservation is what the controller last saw of a node's
// forwarder Lease, timed on the controller's own clock so the forwarder's
// clock never matters.
type ForwarderObservation struct {
	// Version changes with every renewal; it is only compared.
	Version string
	// At is when the controller saw the Lease appear, change or go.
	At      time.Time
	Present bool
	// Renewed is set once the controller has seen the Lease change.
	Renewed bool
}

// ForwarderObservations holds the observations by Lease name.
type ForwarderObservations map[string]ForwarderObservation

// Observe records a Lease seen at now with version.
func (o ForwarderObservations) Observe(name, version string, now time.Time) {
	previous, seen := o[name]
	if seen && previous.Present && previous.Version == version {
		return
	}
	o[name] = ForwarderObservation{Version: version, At: now, Present: true, Renewed: seen && previous.Present}
}

// Deleted records a Lease seen to go at now; it is stale once the threshold
// passes from then.
func (o ForwarderObservations) Deleted(name string, now time.Time) {
	if previous, seen := o[name]; seen && previous.Present {
		o[name] = ForwarderObservation{At: now}
	}
}

// Restart treats every present Lease as just seen, so a controller that
// starts or gains leadership waits the threshold before withdrawing a node.
func (o ForwarderObservations) Restart(now time.Time) {
	for name, observation := range o {
		if observation.Present {
			o[name] = ForwarderObservation{Version: observation.Version, At: now, Present: true}
		}
	}
}

// Reporting reports whether the forwarder behind a Lease counts as
// reporting at now, and when that answer changes unless the Lease changes;
// a zero time means it does not. A Lease never seen counts as reporting until
// the grace after started.
func (o ForwarderObservations) Reporting(name string, started, now time.Time) (bool, time.Time) {
	deadline := started.Add(ForwarderGracePeriod)
	if observation, seen := o[name]; seen {
		deadline = observation.At.Add(ForwarderStaleAfter)
	}
	if now.Before(deadline) {
		return true, deadline
	}
	return false, time.Time{}
}

// RenewedAndReporting reports whether the controller has seen the Lease
// renew and it still reports at now.
func (o ForwarderObservations) RenewedAndReporting(name string, now time.Time) bool {
	observation := o[name]
	return observation.Present && observation.Renewed && now.Before(observation.At.Add(ForwarderStaleAfter))
}
