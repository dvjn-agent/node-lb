// Command proxy serves Gateway API routes through an embedded Caddy.
package main

import (
	"errors"
	"flag"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/dvjn/node-lb/internal/controller/gateway"
	"github.com/dvjn/node-lb/internal/proxy"
	"github.com/dvjn/node-lb/internal/proxy/caddy"
	"github.com/dvjn/node-lb/internal/proxy/gatewayapi"
	"github.com/dvjn/node-lb/internal/proxy/gatewayapi/cluster"
	"github.com/dvjn/node-lb/internal/proxy/serve"
)

// drainDelay keeps Caddy serving after shutdown starts, until node-lb and
// the EndpointSlice controller have moved traffic off this pod.
const drainDelay = 5 * time.Second

func main() {
	controllerName := flag.String("controller-name", string(gatewayapi.DefaultControllerName), "manage GatewayClasses whose spec.controllerName matches this value")
	loadBalancerClass := flag.String("loadbalancer-class", "", "loadBalancerClass for the group Services; set the same value as on the node-lb controller and agents")
	dataDir := flag.String("data-dir", "/var/lib/node-lb-proxy", "directory for Caddy's storage")
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseDevMode(false)))
	logger := ctrl.Log.WithName("setup")

	namespace := os.Getenv("POD_NAMESPACE")
	if namespace == "" {
		// Never guess where the group Services live.
		logger.Error(errors.New("POD_NAMESPACE environment variable is not set"), "unable to start proxy")
		os.Exit(1)
	}
	options := gatewayapi.Options{ControllerName: gatewayv1.GatewayController(*controllerName)}
	proxyOptions := proxy.Options{Namespace: namespace, LoadBalancerClass: *loadBalancerClass}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		logger.Error(err, "unable to build scheme")
		os.Exit(1)
	}
	if err := cluster.AddToScheme(scheme); err != nil {
		logger.Error(err, "unable to build scheme")
		os.Exit(1)
	}

	manager, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		Cache: cache.Options{
			DefaultTransform: cache.TransformStripManagedFields(),
			ByObject:         map[client.Object]cache.ByObject{&corev1.Secret{}: cluster.SecretCache()},
		},
		LeaderElection:                true,
		LeaderElectionID:              "proxy.node-lb.dvjn.dev",
		LeaderElectionNamespace:       namespace,
		LeaderElectionReleaseOnCancel: true,
		HealthProbeBindAddress:        ":8081",
		Metrics:                       metricsserver.Options{BindAddress: ":8080"},
	})
	if err != nil {
		logger.Error(err, "unable to create manager")
		os.Exit(1)
	}

	caddyRuntime := &caddy.Runtime{}
	server := &serve.Reconciler{Client: manager.GetClient(), Loader: caddyRuntime, Options: options, Proxy: proxyOptions, DataDir: *dataDir}
	if err := server.SetupWithManager(manager); err != nil {
		logger.Error(err, "unable to set up serve reconciler")
		os.Exit(1)
	}
	status := &gateway.Reconciler{Client: manager.GetClient(), Options: options, Proxy: proxyOptions}
	if err := status.SetupWithManager(manager); err != nil {
		logger.Error(err, "unable to set up status reconciler")
		os.Exit(1)
	}

	if err := manager.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		logger.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := manager.AddReadyzCheck("caddy", caddyRuntime.Ready); err != nil {
		logger.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	logger.Info("starting proxy", "controllerName", options.ControllerName, "namespace", namespace,
		"loadBalancerClass", proxyOptions.LoadBalancerClass)
	if err := manager.Start(ctrl.SetupSignalHandler()); err != nil {
		logger.Error(err, "proxy exited with error")
		os.Exit(1)
	}
	time.Sleep(drainDelay)
	if err := caddyRuntime.Stop(); err != nil {
		logger.Error(err, "stopping Caddy")
	}
}
