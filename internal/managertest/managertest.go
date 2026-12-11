// Package managertest records what a setup function registers with a
// controller-runtime manager, without a cluster.
package managertest

import (
	"net/http"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// Manager keeps the runnables added to it instead of running them.
type Manager struct {
	manager.Manager
	Runnables []manager.Runnable
}

func (m *Manager) Add(r manager.Runnable) error {
	m.Runnables = append(m.Runnables, r)
	return nil
}

// New builds a Manager from options. It never contacts an API server: every
// kind of the options' scheme maps as namespaced.
func New(t testing.TB, options ctrl.Options) *Manager {
	t.Helper()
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
	return &Manager{Manager: base}
}

// NeedsLeader reports whether the manager runs r only while it leads.
func NeedsLeader(r manager.Runnable) bool {
	runnable, ok := r.(manager.LeaderElectionRunnable)
	return !ok || runnable.NeedLeaderElection()
}
