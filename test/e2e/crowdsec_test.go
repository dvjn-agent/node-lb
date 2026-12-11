//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

const (
	crowdSecImage = "crowdsecurity/crowdsec:v1.8.2"
	crowdSecKey   = "e2e-bouncer-key-0123456789"

	// crowdSecPull bounds how long a new decision takes to reach the
	// bouncer: its default 60s pull interval, plus slack.
	crowdSecPull = 90 * time.Second
)

// crowdSecManifest runs a CrowdSec local API alone, offline, with the
// proxy's bouncer key registered. Nothing listens on the AppSec port, so the
// proxy's AppSec checks fail.
func crowdSecManifest() string {
	return fmt.Sprintf(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: crowdsec
spec:
  replicas: 1
  selector:
    matchLabels:
      app: crowdsec
  template:
    metadata:
      labels:
        app: crowdsec
    spec:
      containers:
        - name: crowdsec
          image: %s
          env:
            - name: DISABLE_AGENT
              value: "true"
            - name: DISABLE_ONLINE_API
              value: "true"
            - name: CROWDSEC_BYPASS_DB_VOLUME_CHECK
              value: "true"
            - name: BOUNCER_KEY_node_lb
              value: %s
          ports:
            - containerPort: 8080
          readinessProbe:
            tcpSocket:
              port: 8080
            periodSeconds: 2
---
apiVersion: v1
kind: Service
metadata:
  name: crowdsec
spec:
  selector:
    app: crowdsec
  ports:
    - name: lapi
      port: 8080
    - name: appsec
      port: 7422
`, crowdSecImage, crowdSecKey)
}

const crowdSecSecret = `apiVersion: v1
kind: Secret
metadata:
  name: node-lb-crowdsec
  namespace: node-lb-system
stringData:
  api-key: ` + crowdSecKey + "\n"

type proxyContainer struct {
	Args []string        `json:"args,omitempty"`
	Env  json.RawMessage `json:"env"`
}

func proxyContainerSpec(t *testing.T) proxyContainer {
	t.Helper()
	var c proxyContainer
	raw := kubectl(t, "-n", gatewayNamespace, "get", "daemonset/node-lb-proxy", "-o", "jsonpath={.spec.template.spec.containers[0]}")
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func setProxyContainer(t *testing.T, args []string, env json.RawMessage) {
	t.Helper()
	ops := []map[string]any{{"op": "add", "path": "/spec/template/spec/containers/0/env", "value": env}}
	if args == nil {
		ops = append(ops, map[string]any{"op": "remove", "path": "/spec/template/spec/containers/0/args"})
	} else {
		ops = append(ops, map[string]any{"op": "add", "path": "/spec/template/spec/containers/0/args", "value": args})
	}
	patch, err := json.Marshal(ops)
	if err != nil {
		t.Fatal(err)
	}
	kubectl(t, "-n", gatewayNamespace, "patch", "daemonset/node-lb-proxy", "--type=json", "-p", string(patch))
	if err := rollout("daemonset/node-lb-proxy"); err != nil {
		t.Fatal(err)
	}
}

// proxyAccessLog finds the access log line of the request for uri in the
// proxy pods' logs.
func proxyAccessLog(uri string) (map[string]any, string, error) {
	logs, err := kubectlOut("-n", gatewayNamespace, "logs", "-l", proxyPods, "--all-containers", "--tail=-1")
	if err != nil {
		return nil, "", err
	}
	for _, line := range strings.Split(logs, "\n") {
		if !strings.Contains(line, uri) {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			return nil, line, fmt.Errorf("access log line is not JSON: %v", err)
		}
		if request, _ := entry["request"].(map[string]any); request != nil && request["uri"] == uri {
			return entry, line, nil
		}
	}
	return nil, "", fmt.Errorf("no access log line for %s", uri)
}

// TestCrowdSecBouncer protects the default group with a real CrowdSec LAPI
// and leaves the internal group unprotected.
func TestCrowdSecBouncer(t *testing.T) {
	e := setupEnv(t)
	defer cleanup(t, e, []string{"cs-web", "crowdsec"}, []string{"cs-web", "crowdsec"})
	defer deleteGatewayObjects(t, []string{"cs-public", "cs-tailnet"}, []string{"cs-public", "cs-tailnet"}, nil)

	if err := stream("docker", "pull", "--platform", "linux/amd64", crowdSecImage); err != nil {
		t.Fatal(err)
	}
	if err := loadImageArchive(crowdSecImage, func(archive string) error {
		return stream("docker", "save", "--platform", "linux/amd64", crowdSecImage, "-o", archive)
	}); err != nil {
		t.Fatal(err)
	}
	kubectlApply(t, crowdSecManifest())
	waitForRollout(t, "crowdsec")

	original := proxyContainerSpec(t)
	kubectlApply(t, crowdSecSecret)
	defer kubectl(t, "-n", gatewayNamespace, "delete", "secret", "node-lb-crowdsec", "--ignore-not-found")
	defer setProxyContainer(t, original.Args, original.Env)
	var env []any
	if err := json.Unmarshal(original.Env, &env); err != nil {
		t.Fatal(err)
	}
	env = append(env, map[string]any{"name": "CROWDSEC_API_KEY", "valueFrom": map[string]any{
		"secretKeyRef": map[string]any{"name": "node-lb-crowdsec", "key": "api-key"}}})
	withKey, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	setProxyContainer(t, append(append([]string(nil), original.Args...),
		"-crowdsec-lapi-url", "http://crowdsec.default.svc:8080",
		"-crowdsec-appsec-url", "http://crowdsec.default.svc:7422",
		"-crowdsec-groups", "default"), withKey)

	backend(t, "cs-web", 1)
	kubectlApply(t, gatewayManifest("cs-public", "default", listenerSpec{name: "http", protocol: "HTTP", port: 80}))
	kubectlApply(t, gatewayManifest("cs-tailnet", "internal", listenerSpec{name: "http", protocol: "HTTP", port: 80}))
	kubectlApply(t, routeManifest("cs-public", "cs-public", "cs.e2e.test", backendRule("cs-web")))
	kubectlApply(t, routeManifest("cs-tailnet", "cs-tailnet", "cs.e2e.test", backendRule("cs-web")))
	waitForGatewayAddress(t, "cs-public", e.defaultIP)
	waitForGatewayAddress(t, "cs-tailnet", e.internalIP)
	waitForGatewayResponse(t, e.defaultIP, "cs.e2e.test", 200, "cs-web-")
	waitForGatewayResponse(t, e.internalIP, "cs.e2e.test", 200, "cs-web-")

	client := newGatewayClient()
	probe := fmt.Sprintf("/hostname?probe=%d", time.Now().UnixNano())
	if got, err := gatewayGet(client, "http://"+e.defaultIP+probe, "cs.e2e.test"); err != nil || got.code != 200 {
		t.Fatalf("probe request = %v %v", got, err)
	}
	var clientIP string
	waitFor(t, 30*time.Second, "the probe's access log line in the proxy pod logs", func() (bool, string) {
		entry, line, err := proxyAccessLog(probe)
		if err != nil {
			return false, fmt.Sprintf("%v %s", err, line)
		}
		request := entry["request"].(map[string]any)
		clientIP, _ = request["client_ip"].(string)
		logger, _ := entry["logger"].(string)
		return clientIP != "" && request["host"] == "cs.e2e.test" && entry["status"] == float64(200) &&
			strings.HasPrefix(logger, "http.log.access.default:"), line
	})
	t.Logf("the proxy sees the test client as %s", clientIP)

	kubectl(t, "exec", "deploy/crowdsec", "--", "cscli", "decisions", "add", "--ip", clientIP, "--duration", "1h", "--reason", "e2e")
	waitFor(t, crowdSecPull, "the protected group to refuse the banned client", func() (bool, string) {
		got, err := gatewayGet(client, "http://"+e.defaultIP+"/hostname", "cs.e2e.test")
		if err != nil {
			return false, err.Error()
		}
		return got.code == 403, fmt.Sprintf("%d %q", got.code, got.body)
	})
	if got, err := gatewayGet(client, "http://"+e.internalIP+"/hostname", "cs.e2e.test"); err != nil || got.code != 200 {
		t.Errorf("the unprotected group answered the banned client with %v %v, want 200", got, err)
	}

	kubectl(t, "scale", "deployment/crowdsec", "--replicas=0")
	waitFor(t, gcTimeout, "the LAPI pod to stop", func() (bool, string) {
		out, err := kubectlOut("get", "pods", "-l", "app=crowdsec", "-o", "name")
		return err == nil && out == "", fmt.Sprintf("%s %v", out, err)
	})
	time.Sleep(settleDuration)
	for _, check := range []struct {
		ip   string
		code int
	}{{e.defaultIP, 403}, {e.internalIP, 200}} {
		if got, err := gatewayGet(client, "http://"+check.ip+"/hostname", "cs.e2e.test"); err != nil || got.code != check.code {
			t.Errorf("via %s with the LAPI stopped = %v %v, want %d", check.ip, got, err, check.code)
		}
	}

	assertKeyNotLogged(t)
	kubectl(t, "-n", gatewayNamespace, "rollout", "restart", "daemonset/node-lb-proxy")
	if err := rollout("daemonset/node-lb-proxy"); err != nil {
		t.Fatalf("the proxy did not become ready with the LAPI stopped: %v", err)
	}
	waitForGatewayResponse(t, e.defaultIP, "cs.e2e.test", 200, "cs-web-")
	start := time.Now()
	if got, err := gatewayGet(client, "http://"+e.defaultIP+"/hostname", "cs.e2e.test"); err != nil || got.code != 200 {
		t.Errorf("the protected group with the LAPI and AppSec down = %v %v, want 200", got, err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("a protected request took %s with CrowdSec down", took)
	}
	assertKeyNotLogged(t)
}

func assertKeyNotLogged(t *testing.T) {
	t.Helper()
	logs := kubectl(t, "-n", gatewayNamespace, "logs", "-l", proxyPods, "--all-containers", "--tail=-1")
	if strings.Contains(logs, crowdSecKey) {
		t.Error("the bouncer key appears in the proxy logs")
	}
}
