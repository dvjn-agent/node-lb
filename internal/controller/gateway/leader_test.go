package gateway

import (
	"testing"

	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

type capturingManager struct {
	manager.Manager
	runnables []manager.Runnable
}

func (m *capturingManager) Add(r manager.Runnable) error {
	m.runnables = append(m.runnables, r)
	return nil
}

func needsLeader(t *testing.T, setup func(ctrl.Manager) error) bool {
	t.Helper()
	base, err := ctrl.NewManager(&rest.Config{Host: "https://127.0.0.1:1"}, ctrl.Options{
		Scheme:  newScheme(t),
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	m := &capturingManager{Manager: base}
	if err := setup(m); err != nil {
		t.Fatal(err)
	}
	if len(m.runnables) != 1 {
		t.Fatalf("setup added %d runnables, want 1", len(m.runnables))
	}
	runnable, ok := m.runnables[0].(manager.LeaderElectionRunnable)
	return !ok || runnable.NeedLeaderElection()
}

// Invariant: only the elected leader writes.
func TestTheReconcilerNeedsLeadership(t *testing.T) {
	if !needsLeader(t, (&Reconciler{Options: options}).SetupWithManager) {
		t.Error("the Gateway API reconciler runs without leadership; every controller pod would write")
	}
}
