package main

import (
	"errors"
	"testing"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/dvjn/node-lb/internal/domain"
	"github.com/dvjn/node-lb/internal/managertest"
)

func capture(t *testing.T, c config, layer7 bool) (*managertest.Manager, error) {
	t.Helper()
	options, err := managerOptions(c, layer7)
	if err != nil {
		t.Fatal(err)
	}
	m := managertest.New(t, options)
	return m, setup(m, c, layer7, func() (bool, error) { return false, nil }, func() {})
}

var gatewayKind = gatewayv1.SchemeGroupVersion.WithKind("Gateway")

func TestGatewayAPIEnabled(t *testing.T) {
	present := func() (bool, error) { return true, nil }
	absent := func() (bool, error) { return false, nil }
	failing := func() (bool, error) { return false, errors.New("discovery failed") }
	tests := []struct {
		flag      string
		installed func() (bool, error)
		want      bool
		wantErr   bool
	}{
		{"auto", present, true, false},
		{"auto", absent, false, false},
		{"auto", failing, false, true},
		{"false", present, false, false},
		{"true", present, false, true},
	}
	for _, test := range tests {
		got, err := gatewayAPIEnabled(test.flag, test.installed)
		if got != test.want || (err != nil) != test.wantErr {
			t.Errorf("-gateway-api=%s: %v, %v; want %v, error %v", test.flag, got, err, test.want, test.wantErr)
		}
	}
}

const namespace = "node-lb-system"

// Invariant: with layer 7 off, the controller is exactly the layer 4
// controller: no Gateway API type, no Secret cache, the service reconciler
// and the agent's retirement.
func TestLayer4AloneIsUnchanged(t *testing.T) {
	scheme, err := newScheme(false)
	if err != nil {
		t.Fatal(err)
	}
	if scheme.Recognizes(gatewayKind) {
		t.Error("the layer 4 scheme registers Gateway API types")
	}
	assertCaches(t, cacheOptions(namespace, false).ByObject, false)
	m, err := capture(t, config{gatewayAPI: gatewayAPIOff, namespace: namespace}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Runnables) != 2 {
		t.Fatalf("setup added %d runnables, want the service reconciler and the agent's retirement", len(m.Runnables))
	}
	for i, r := range m.Runnables {
		if !managertest.NeedsLeader(r) {
			t.Errorf("runnable %d (%T) runs without leadership", i, r)
		}
	}
}

// assertCaches checks that only the forwarder Leases of the namespace are
// cached and, with layer 7, only TLS Secrets.
func assertCaches(t *testing.T, byObject map[client.Object]cache.ByObject, layer7 bool) {
	t.Helper()
	want := 1
	if layer7 {
		want = 2
	}
	if len(byObject) != want {
		t.Errorf("cache settings = %v, want %d", byObject, want)
	}
	for object, settings := range byObject {
		switch object.(type) {
		case *coordinationv1.Lease:
			_, inNamespace := settings.Namespaces[namespace]
			if len(settings.Namespaces) != 1 || !inNamespace || settings.Label == nil ||
				settings.Label.String() != domain.ForwarderLeaseLabel+"="+domain.ForwarderLeaseLabelValue {
				t.Errorf("Leases are cached with %+v, want the forwarder Leases of %s only", settings, namespace)
			}
		case *corev1.Secret:
			if !layer7 || settings.Field == nil {
				t.Errorf("Secrets are cached with %+v, want TLS Secrets with layer 7 only", settings)
			}
		default:
			t.Errorf("unexpected cache settings for %T", object)
		}
	}
}

func TestLayer4WaitsForTheCRDs(t *testing.T) {
	m, err := capture(t, config{gatewayAPI: gatewayAPIAuto, namespace: namespace}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Runnables) != 3 || managertest.NeedsLeader(m.Runnables[2]) {
		t.Errorf("setup added %d runnables, want the service reconciler, the agent's retirement and a watcher that runs on every replica", len(m.Runnables))
	}
}

// Invariant: every Gateway API writer runs only on the leader.
func TestLayer7WritesOnlyAsLeader(t *testing.T) {
	scheme, err := newScheme(true)
	if err != nil {
		t.Fatal(err)
	}
	if !scheme.Recognizes(gatewayKind) {
		t.Error("the layer 7 scheme lacks Gateway API types")
	}
	assertCaches(t, cacheOptions(namespace, true).ByObject, true)

	m, err := capture(t, config{gatewayAPI: gatewayAPIAuto, namespace: namespace}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Runnables) != 4 {
		t.Fatalf("setup added %d runnables, want the service and Gateway API reconcilers and the agent and lease retirers", len(m.Runnables))
	}
	for i, r := range m.Runnables {
		if !managertest.NeedsLeader(r) {
			t.Errorf("runnable %d (%T) runs without leadership; every controller pod would write", i, r)
		}
	}
}

func TestControllerNeedsTheNamespace(t *testing.T) {
	for _, layer7 := range []bool{false, true} {
		if _, err := managerOptions(config{gatewayAPI: gatewayAPIAuto}, layer7); err == nil {
			t.Errorf("layer7=%v: guessed a namespace for the forwarder Leases and the group Services", layer7)
		}
	}
}

func TestControllerReleasesItsLease(t *testing.T) {
	for _, layer7 := range []bool{false, true} {
		options, err := managerOptions(config{namespace: namespace}, layer7)
		if err != nil {
			t.Fatal(err)
		}
		if !options.LeaderElection || !options.LeaderElectionReleaseOnCancel {
			t.Errorf("layer7=%v: a restarted controller would wait out its own lease", layer7)
		}
	}
}
