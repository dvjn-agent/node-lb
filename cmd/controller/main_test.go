package main

import (
	"errors"
	"net/http"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

type capturingManager struct {
	manager.Manager
	runnables []manager.Runnable
}

func (m *capturingManager) Add(r manager.Runnable) error {
	m.runnables = append(m.runnables, r)
	return nil
}

func capture(t *testing.T, c config, layer7 bool) (*capturingManager, error) {
	t.Helper()
	options, err := managerOptions(c, layer7)
	if err != nil {
		t.Fatal(err)
	}
	options.Metrics = metricsserver.Options{BindAddress: "0"}
	options.HealthProbeBindAddress = "0"
	options.Controller.SkipNameValidation = ptr.To(true)
	options.MapperProvider = func(*rest.Config, *http.Client) (meta.RESTMapper, error) {
		mapper := meta.NewDefaultRESTMapper(nil)
		for gvk := range options.Scheme.AllKnownTypes() {
			mapper.Add(gvk, meta.RESTScopeNamespace)
		}
		return mapper, nil
	}
	base, err := ctrl.NewManager(&rest.Config{Host: "https://127.0.0.1:1"}, options)
	if err != nil {
		t.Fatal(err)
	}
	m := &capturingManager{Manager: base}
	return m, setup(m, c, layer7, func() (bool, error) { return false, nil }, func() {})
}

func needsLeader(r manager.Runnable) bool {
	runnable, ok := r.(manager.LeaderElectionRunnable)
	return !ok || runnable.NeedLeaderElection()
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

// Invariant: with layer 7 off, the controller is exactly the layer 4
// controller: no Gateway API type, no Secret cache, one reconciler.
func TestLayer4AloneIsUnchanged(t *testing.T) {
	scheme, err := newScheme(false)
	if err != nil {
		t.Fatal(err)
	}
	if scheme.Recognizes(gatewayKind) {
		t.Error("the layer 4 scheme registers Gateway API types")
	}
	if len(cacheOptions(false).ByObject) != 0 {
		t.Error("the layer 4 cache has per-object settings")
	}
	m, err := capture(t, config{gatewayAPI: gatewayAPIOff}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.runnables) != 1 || !needsLeader(m.runnables[0]) {
		t.Errorf("setup added %d runnables, want only the leader-elected service reconciler", len(m.runnables))
	}
}

func TestLayer4WaitsForTheCRDs(t *testing.T) {
	m, err := capture(t, config{gatewayAPI: gatewayAPIAuto}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.runnables) != 2 || needsLeader(m.runnables[1]) {
		t.Errorf("setup added %d runnables, want the service reconciler and a watcher that runs on every replica", len(m.runnables))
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
	byObject := cacheOptions(true).ByObject
	if len(byObject) != 1 {
		t.Errorf("layer 7 cache settings = %v, want only Secrets", byObject)
	}
	for object, settings := range byObject {
		if _, ok := object.(*corev1.Secret); !ok || settings.Field == nil {
			t.Errorf("layer 7 caches %T with %+v, want TLS Secrets only", object, settings)
		}
	}

	m, err := capture(t, config{gatewayAPI: gatewayAPIAuto, namespace: "node-lb-system"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.runnables) != 3 {
		t.Fatalf("setup added %d runnables, want the service and Gateway API reconcilers and the lease retirer", len(m.runnables))
	}
	for i, r := range m.runnables {
		if !needsLeader(r) {
			t.Errorf("runnable %d (%T) runs without leadership; every controller pod would write", i, r)
		}
	}
}

func TestLayer7NeedsTheNamespace(t *testing.T) {
	if _, err := capture(t, config{gatewayAPI: gatewayAPIAuto}, true); err == nil {
		t.Error("setup guessed a namespace for the group Services")
	}
}
