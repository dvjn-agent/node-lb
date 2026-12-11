// Command controller binds LoadBalancer Services to grouped node addresses
// and, when the Gateway API is installed, runs the proxy's control plane.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/dvjn/node-lb/internal/controller/gateway"
	"github.com/dvjn/node-lb/internal/controller/service"
	"github.com/dvjn/node-lb/internal/domain"
	"github.com/dvjn/node-lb/internal/proxy"
	"github.com/dvjn/node-lb/internal/proxy/gatewayapi"
	"github.com/dvjn/node-lb/internal/proxy/gatewayapi/cluster"
)

const (
	gatewayAPIAuto = "auto"
	gatewayAPIOff  = "false"
)

type config struct {
	loadBalancerClass string
	gatewayAPI        string
	controllerName    string
	// namespace is the controller's own; it holds the leases, the forwarder
	// Leases and the group Services.
	namespace string
}

func main() {
	var c config
	flag.StringVar(&c.loadBalancerClass, "loadbalancer-class", "", "manage Services whose spec.loadBalancerClass matches this value; empty manages classless LoadBalancer Services. Configure the same value on the controller and all forwarders; the group Services get it too")
	flag.StringVar(&c.gatewayAPI, "gateway-api", gatewayAPIAuto, "auto runs the Gateway API part once its CRDs are installed; false never runs it")
	flag.StringVar(&c.controllerName, "controller-name", string(gatewayapi.DefaultControllerName), "manage GatewayClasses whose spec.controllerName matches this value; set the same value on the proxy")
	flag.Parse()
	c.namespace = os.Getenv("POD_NAMESPACE")

	ctrl.SetLogger(zap.New(zap.UseDevMode(false)))
	logger := ctrl.Log.WithName("setup")

	restConfig := ctrl.GetConfigOrDie()
	discoveryClient, err := discovery.NewDiscoveryClientForConfig(restConfig)
	if err != nil {
		logger.Error(err, "unable to create discovery client")
		os.Exit(1)
	}
	installed := func() (bool, error) { return cluster.Installed(discoveryClient) }
	layer7, err := gatewayAPIEnabled(c.gatewayAPI, installed)
	if err != nil {
		logger.Error(err, "unable to decide whether to run the Gateway API part")
		os.Exit(1)
	}

	options, err := managerOptions(c, layer7)
	if err != nil {
		logger.Error(err, "unable to build manager options")
		os.Exit(1)
	}
	manager, err := ctrl.NewManager(restConfig, options)
	if err != nil {
		logger.Error(err, "unable to create manager")
		os.Exit(1)
	}

	ctx, restart := context.WithCancel(ctrl.SetupSignalHandler())
	defer restart()
	if err := setup(manager, c, layer7, installed, restart); err != nil {
		logger.Error(err, "unable to set up controller")
		os.Exit(1)
	}

	if err := manager.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		logger.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := manager.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		logger.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	// Status and rules persist across controller restarts.
	logger.Info("starting controller", "loadBalancerClass", c.loadBalancerClass, "gatewayAPI", layer7)
	if err := manager.Start(ctx); err != nil {
		logger.Error(err, "controller exited with error")
		os.Exit(1)
	}
}

// gatewayAPIEnabled decides from the -gateway-api flag and the cluster
// whether this run includes the Gateway API part.
func gatewayAPIEnabled(flagValue string, installed func() (bool, error)) (bool, error) {
	switch flagValue {
	case gatewayAPIOff:
		return false, nil
	case gatewayAPIAuto:
		return installed()
	}
	return false, fmt.Errorf("-gateway-api is %q; use %s or %s", flagValue, gatewayAPIAuto, gatewayAPIOff)
}

func newScheme(layer7 bool) (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if layer7 {
		if err := cluster.AddToScheme(scheme); err != nil {
			return nil, err
		}
	}
	return scheme, nil
}

// cacheOptions holds only the forwarder Leases in the namespace and, with
// layer 7, filters and strips Secrets.
func cacheOptions(namespace string, layer7 bool) cache.Options {
	byObject := map[client.Object]cache.ByObject{&coordinationv1.Lease{}: {
		Namespaces: map[string]cache.Config{namespace: {}},
		Label:      labels.SelectorFromSet(labels.Set{domain.ForwarderLeaseLabel: domain.ForwarderLeaseLabelValue}),
	}}
	if layer7 {
		byObject[&corev1.Secret{}] = cluster.SecretCache()
	}
	return cache.Options{ByObject: byObject}
}

func managerOptions(c config, layer7 bool) (ctrl.Options, error) {
	if c.namespace == "" {
		// Never guess where the forwarder Leases live.
		return ctrl.Options{}, errors.New("POD_NAMESPACE environment variable is not set")
	}
	scheme, err := newScheme(layer7)
	if err != nil {
		return ctrl.Options{}, err
	}
	return ctrl.Options{
		Scheme:                  scheme,
		Cache:                   cacheOptions(c.namespace, layer7),
		LeaderElection:          true,
		LeaderElectionID:        "node-lb.dvjn.dev",
		LeaderElectionNamespace: c.namespace,
		// main exits as soon as the manager stops, so a successor, such as
		// the restart into layer 7, need not wait out the lease.
		LeaderElectionReleaseOnCancel: true,
		HealthProbeBindAddress:        ":8081",
		Metrics:                       metricsserver.Options{BindAddress: ":8080"},
	}, nil
}

// setup registers layer 4 and the 0.2.0 agent's retirement always, and
// either the Gateway API part or a watcher that restarts the controller once
// the CRDs appear.
func setup(mgr ctrl.Manager, c config, layer7 bool, installed func() (bool, error), restart func()) error {
	logger := ctrl.Log.WithName("setup")
	leases := &service.ForwarderLeases{Namespace: c.namespace}
	services := &service.Reconciler{
		Client:            mgr.GetClient(),
		Recorder:          mgr.GetEventRecorderFor("node-lb-controller"),
		LoadBalancerClass: c.loadBalancerClass,
		Leases:            leases,
	}
	if err := services.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setting up the service reconciler: %w", err)
	}
	retire := &service.RetireAgent{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Namespace: c.namespace, Leases: leases}
	if err := mgr.Add(retire); err != nil {
		return fmt.Errorf("setting up the 0.2.0 agent's retirement: %w", err)
	}

	if !layer7 {
		if c.gatewayAPI == gatewayAPIOff {
			logger.Info("layer 7 is off: -gateway-api is false")
			return nil
		}
		logger.Info("layer 7 is off: the Gateway API CRDs are not installed; restarting once they are",
			"group", gatewayv1.GroupVersion.String(), "kinds", strings.Join(cluster.RequiredKinds, ","))
		return mgr.Add(&cluster.Watcher{Installed: installed, Interval: cluster.RecheckInterval, OnInstalled: func() {
			logger.Info("the Gateway API CRDs are installed; restarting to turn layer 7 on")
			restart()
		}})
	}

	gatewayAPI := &gateway.Reconciler{
		Client:    mgr.GetClient(),
		Options:   gatewayapi.Options{ControllerName: gatewayv1.GatewayController(c.controllerName)},
		Proxy:     proxy.Options{Namespace: c.namespace, LoadBalancerClass: c.loadBalancerClass},
		ClassName: gatewayapi.DefaultClassName,
	}
	if err := gatewayAPI.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("setting up the Gateway API reconciler: %w", err)
	}
	logger.Info("layer 7 is on", "controllerName", c.controllerName, "namespace", c.namespace)
	return mgr.Add(&gateway.RetireProxyLeader{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Namespace: c.namespace})
}
