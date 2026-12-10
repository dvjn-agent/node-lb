//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

const (
	clusterName = "node-lb-e2e"

	manifestImage = "ghcr.io/dvjn/node-lb:edge"
	e2eImage      = "ghcr.io/dvjn/node-lb:e2e"

	rolloutTimeout = "180s"

	gatewayAPIVersion = "v1.6.3"
)

const repoRoot = "../.."

func TestMain(m *testing.M) {
	os.Exit(runSuite(m))
}

// runSuite owns setup and teardown because os.Exit skips TestMain defers.
func runSuite(m *testing.M) int {
	// Arm teardown before partial cluster creation can fail.
	var created atomic.Bool
	defer func() { deleteCluster(created.Load()) }()
	defer deleteClusterOnSignal(&created)()

	if err := createCluster(&created); err != nil {
		fmt.Fprintf(os.Stderr, "e2e setup: %v\n", err)
		return 1
	}

	if err := deployLoadBalancer(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e setup: %v\n", err)
		return 1
	}
	return m.Run()
}

func deleteClusterOnSignal(created *atomic.Bool) func() {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	disarmed := make(chan struct{})
	go func() {
		select {
		case received := <-signals:
			fmt.Fprintf(os.Stderr, "\ne2e: %s received, tearing down\n", received)
			deleteCluster(created.Load())
			os.Exit(1)
		case <-disarmed:
		}
	}()
	return func() {
		signal.Stop(signals)
		close(disarmed)
	}
}

// createCluster isolates kubectl from the caller's current context.
func createCluster(created *atomic.Bool) error {
	kubeconfig, err := filepath.Abs(filepath.Join(repoRoot, "bin", "e2e-kubeconfig"))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(kubeconfig), 0o755); err != nil {
		return err
	}

	running, err := clusterExists()
	if err != nil {
		return err
	}
	if running {
		if err := stream("kind", "export", "kubeconfig",
			"--name", clusterName, "--kubeconfig", kubeconfig); err != nil {
			return err
		}
	} else {
		config, err := kindConfig()
		if err != nil {
			return err
		}
		defer os.Remove(config)
		created.Store(true)
		if err := stream("kind", "create", "cluster",
			"--name", clusterName,
			"--config", config,
			"--kubeconfig", kubeconfig); err != nil {
			return err
		}
	}
	return os.Setenv("KUBECONFIG", kubeconfig)
}

// kindConfig applies E2E_KUBE_PROXY_MODE (iptables, nftables or ipvs) to the
// checked-in cluster config.
func kindConfig() (string, error) {
	source, err := os.ReadFile(filepath.Join(repoRoot, "test", "e2e", "kind-config.yaml"))
	if err != nil {
		return "", err
	}
	config := string(source)
	if mode := os.Getenv("E2E_KUBE_PROXY_MODE"); mode != "" {
		config += fmt.Sprintf("networking:\n  kubeProxyMode: %s\n", mode)
	}

	file, err := os.CreateTemp("", "e2e-kind-*.yaml")
	if err != nil {
		return "", err
	}
	if _, err := file.WriteString(config); err != nil {
		file.Close()
		os.Remove(file.Name())
		return "", err
	}
	return file.Name(), file.Close()
}

func clusterExists() (bool, error) {
	out, err := output("kind", "get", "clusters")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Fields(out) {
		if line == clusterName {
			return true, nil
		}
	}
	return false, nil
}

func deleteCluster(created bool) {
	if !created {
		return
	}
	if os.Getenv("E2E_KEEP") == "1" {
		fmt.Fprintf(os.Stderr, "E2E_KEEP=1: leaving cluster %s up; delete it with 'mise run e2e-down'\n", clusterName)
		return
	}
	if err := stream("kind", "delete", "cluster", "--name", clusterName); err != nil {
		fmt.Fprintf(os.Stderr, "deleting cluster %s: %v\n", clusterName, err)
	}
}

func deployLoadBalancer() error {
	// Transfer the Podman build into Docker-backed kind through an archive.
	if err := stream("podman", "build", "-t", e2eImage, repoRoot); err != nil {
		return err
	}
	if err := loadImageArchive(e2eImage, func(archive string) error {
		return stream("podman", "save", "--format", "docker-archive", e2eImage, "-o", archive)
	}); err != nil {
		return err
	}
	if err := preloadAgnhost(); err != nil {
		return err
	}

	if err := installGatewayAPI(); err != nil {
		return err
	}
	for _, path := range []string{"node-lb.yaml", "gateway.yaml"} {
		manifest, err := renderManifest(path)
		if err != nil {
			return err
		}
		err = stream("kubectl", "apply", "-f", manifest)
		os.Remove(manifest)
		if err != nil {
			return err
		}
	}
	for _, workload := range []string{"deployment/node-lb-controller", "daemonset/node-lb-agent", "daemonset/node-lb-gateway"} {
		if err := stream("kubectl", "-n", "node-lb-system", "rollout", "status",
			workload, "--timeout="+rolloutTimeout); err != nil {
			return err
		}
	}
	return nil
}

func installGatewayAPI() error {
	url := "https://github.com/kubernetes-sigs/gateway-api/releases/download/" + gatewayAPIVersion + "/standard-install.yaml"
	if err := stream("kubectl", "apply", "--server-side", "-f", url); err != nil {
		return err
	}
	return stream("kubectl", "wait", "--for", "condition=Established", "--timeout=60s",
		"crd/gatewayclasses.gateway.networking.k8s.io",
		"crd/gateways.gateway.networking.k8s.io",
		"crd/httproutes.gateway.networking.k8s.io")
}

func preloadAgnhost() error {
	if err := stream("docker", "pull", "--platform", "linux/amd64", agnhostImage); err != nil {
		return err
	}
	return loadImageArchive(agnhostImage, func(archive string) error {
		return stream("docker", "save", "--platform", "linux/amd64", agnhostImage, "-o", archive)
	})
}

// loadImageArchive works across Podman and Docker image stores.
func loadImageArchive(image string, save func(archive string) error) error {
	archive, err := os.CreateTemp("", "e2e-image-*.tar")
	if err != nil {
		return err
	}
	archive.Close()
	defer os.Remove(archive.Name())

	if err := save(archive.Name()); err != nil {
		return err
	}
	return stream("kind", "load", "image-archive", archive.Name(), "--name", clusterName)
}

func renderManifest(name string) (string, error) {
	source, err := os.ReadFile(filepath.Join(repoRoot, "deploy", name))
	if err != nil {
		return "", err
	}
	// Fail if tag drift would test a registry image.
	rendered := strings.ReplaceAll(string(source), manifestImage, e2eImage)
	if !strings.Contains(rendered, e2eImage) || strings.Contains(rendered, manifestImage) {
		return "", fmt.Errorf("deploy/%s does not reference %s exclusively: "+
			"update manifestImage to the tag the manifest carries", name, manifestImage)
	}

	file, err := os.CreateTemp("", "e2e-"+strings.TrimSuffix(name, ".yaml")+"-*.yaml")
	if err != nil {
		return "", err
	}
	if _, err := file.WriteString(rendered); err != nil {
		file.Close()
		os.Remove(file.Name())
		return "", err
	}
	return file.Name(), file.Close()
}

func output(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

func stream(name string, args ...string) error {
	fmt.Fprintf(os.Stderr, "+ %s %s\n", name, strings.Join(args, " "))
	cmd := exec.Command(name, args...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}
