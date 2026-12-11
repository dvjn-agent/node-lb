//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"
)

const gatewayNamespace = "node-lb-system"

type listenerSpec struct {
	name, protocol, hostname, secret string
	port                             int
}

func gatewayManifest(name, group string, listeners ...listenerSpec) string {
	var b strings.Builder
	fmt.Fprintf(&b, `apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: %s
spec:
  gatewayClassName: node-lb
  infrastructure:
    labels:
      node-lb.dvjn.dev/group: %s
  listeners:
`, name, group)
	for _, l := range listeners {
		fmt.Fprintf(&b, "    - name: %s\n      protocol: %s\n      port: %d\n", l.name, l.protocol, l.port)
		if l.hostname != "" {
			fmt.Fprintf(&b, "      hostname: %s\n", l.hostname)
		}
		if l.secret != "" {
			fmt.Fprintf(&b, "      tls:\n        certificateRefs:\n          - name: %s\n", l.secret)
		}
	}
	return b.String()
}

func routeManifest(name, gateway, hostname, rule string) string {
	return fmt.Sprintf(`apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: %s
spec:
  parentRefs:
    - name: %s
  hostnames: [%s]
  rules:
    - %s
`, name, gateway, hostname, rule)
}

func backendRule(service string) string {
	return fmt.Sprintf("backendRefs:\n        - name: %s\n          port: 80", service)
}

func clusterIPServiceManifest(name string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Service
metadata:
  name: %[1]s
spec:
  selector:
    app: %[1]s
  ports:
    - port: 80
      targetPort: 80
`, name)
}

// backend runs agnhost behind a ClusterIP Service of the same name.
func backend(t *testing.T, name string, replicas int) {
	t.Helper()
	kubectlApply(t, deploymentManifest(name, ""))
	kubectlApply(t, clusterIPServiceManifest(name))
	if replicas != 1 {
		kubectl(t, "scale", "deployment", name, fmt.Sprintf("--replicas=%d", replicas))
	}
	waitForRollout(t, name)
}

func tlsSecretManifest(t *testing.T, name, host string) (string, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: host},
		DNSNames: []string{host}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: %s
type: kubernetes.io/tls
data:
  tls.crt: %s
  tls.key: %s
`, name, base64.StdEncoding.EncodeToString(certPEM), base64.StdEncoding.EncodeToString(keyPEM)), der
}

// deleteGatewayObjects removes a test's Gateway API objects and waits for
// the group Services to go, so the shared cleanup sees no node-lb tables.
func deleteGatewayObjects(t *testing.T, gateways, routes, secrets []string) {
	t.Helper()
	for _, route := range routes {
		kubectl(t, "delete", "httproute", route, "--ignore-not-found", "--wait=true")
	}
	for _, gateway := range gateways {
		kubectl(t, "delete", "gateway", gateway, "--ignore-not-found", "--wait=true")
	}
	for _, secret := range secrets {
		kubectl(t, "delete", "secret", secret, "--ignore-not-found", "--wait=true")
	}
	waitFor(t, gcTimeout, "group Services to be deleted", func() (bool, string) {
		out, err := kubectlOut("-n", gatewayNamespace, "get", "services",
			"-l", "app.kubernetes.io/managed-by=node-lb-proxy", "-o", "name")
		if err != nil {
			return false, err.Error()
		}
		return out == "", out
	})
}

func gatewayField(name, jsonpath string) (string, error) {
	return kubectlOut("get", "gateway", name, "-o", "jsonpath="+jsonpath)
}

func waitForGatewayAddress(t *testing.T, name, want string) {
	t.Helper()
	waitFor(t, statusTimeout, fmt.Sprintf("Gateway %s address %s", name, want), func() (bool, string) {
		got, err := gatewayField(name, "{.status.addresses[*].value}")
		if err != nil {
			return false, err.Error()
		}
		programmed, _ := gatewayField(name, `{.status.conditions[?(@.type=="Programmed")].status}`)
		return got == want && programmed == "True", fmt.Sprintf("addresses %q programmed %q", got, programmed)
	})
}

type response struct {
	code     int
	body     string
	location string
}

func gatewayGet(client *http.Client, url, host string) (response, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return response{}, err
	}
	req.Host = host
	resp, err := client.Do(req)
	if err != nil {
		return response{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return response{resp.StatusCode, string(body), resp.Header.Get("Location")}, err
}

func newGatewayClient() *http.Client {
	return &http.Client{
		Timeout:       5 * time.Second,
		Transport:     &http.Transport{MaxConnsPerHost: 1},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// waitForGatewayResponse polls until host on ip answers with code and a body
// starting with marker.
func waitForGatewayResponse(t *testing.T, ip, host string, code int, marker string) {
	t.Helper()
	client := newGatewayClient()
	waitFor(t, statusTimeout, fmt.Sprintf("%s via %s to answer %d %q", host, ip, code, marker), func() (bool, string) {
		got, err := gatewayGet(client, "http://"+ip+"/hostname", host)
		if err != nil {
			return false, err.Error()
		}
		return got.code == code && strings.HasPrefix(got.body, marker), fmt.Sprintf("%d %q", got.code, got.body)
	})
}

func TestGatewayRoundRobin(t *testing.T) {
	e := setupEnv(t)
	defer cleanup(t, e, []string{"rr-web"}, []string{"rr-web"})
	defer deleteGatewayObjects(t, []string{"rr"}, []string{"rr"}, nil)

	backend(t, "rr-web", 2)
	kubectlApply(t, gatewayManifest("rr", "default", listenerSpec{name: "http", protocol: "HTTP", port: 80}))
	kubectlApply(t, routeManifest("rr", "rr", "rr.e2e.test", backendRule("rr-web")))
	waitForGatewayAddress(t, "rr", e.defaultIP)
	waitForGatewayResponse(t, e.defaultIP, "rr.e2e.test", 200, "rr-web-")

	client := newGatewayClient()
	counts := map[string]int{}
	reused := 0
	for range 20 {
		req, _ := http.NewRequest(http.MethodGet, "http://"+e.defaultIP+"/hostname", nil)
		req.Host = "rr.e2e.test"
		req = req.WithContext(httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				if info.Reused {
					reused++
				}
			},
		}))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		counts[string(body)]++
	}
	if reused < 19 {
		t.Errorf("only %d of 19 follow-up requests reused the connection", reused)
	}
	if len(counts) != 2 {
		t.Fatalf("requests reached %v, want both pods", counts)
	}
	for pod, n := range counts {
		if n < 5 {
			t.Errorf("pod %s got %d of 20 requests over one connection, want at least 5: %v", pod, n, counts)
		}
	}
}

func TestGatewayTLSFromSecret(t *testing.T) {
	e := setupEnv(t)
	defer cleanup(t, e, []string{"tls-web"}, []string{"tls-web"})
	defer deleteGatewayObjects(t, []string{"tls"}, []string{"tls"}, []string{"tls-cert"})

	backend(t, "tls-web", 1)
	secret, leaf := tlsSecretManifest(t, "tls-cert", "tls.e2e.test")
	kubectlApply(t, secret)
	kubectlApply(t, gatewayManifest("tls", "default",
		listenerSpec{name: "https", protocol: "HTTPS", port: 443, hostname: "tls.e2e.test", secret: "tls-cert"}))
	kubectlApply(t, routeManifest("tls", "tls", "tls.e2e.test", backendRule("tls-web")))
	waitForGatewayAddress(t, "tls", e.defaultIP)

	resolved, err := gatewayField("tls", `{.status.listeners[0].conditions[?(@.type=="ResolvedRefs")].status}`)
	if err != nil || resolved != "True" {
		t.Errorf("listener ResolvedRefs = %q (%v), want True", resolved, err)
	}

	var presented []byte
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		ServerName:         "tls.e2e.test",
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			presented = state.PeerCertificates[0].Raw
			return nil
		},
	}}}
	waitFor(t, statusTimeout, "HTTPS through the Gateway", func() (bool, string) {
		got, err := gatewayGet(client, "https://"+e.defaultIP+"/hostname", "tls.e2e.test")
		if err != nil {
			return false, err.Error()
		}
		return got.code == 200 && strings.HasPrefix(got.body, "tls-web-"), fmt.Sprintf("%d %q", got.code, got.body)
	})
	if !bytes.Equal(presented, leaf) {
		t.Error("the Gateway presented a certificate other than the Secret's")
	}
}

func TestGatewayRedirect(t *testing.T) {
	e := setupEnv(t)
	defer cleanup(t, e, nil, nil)
	defer deleteGatewayObjects(t, []string{"redirect"}, []string{"redirect"}, nil)

	kubectlApply(t, gatewayManifest("redirect", "default", listenerSpec{name: "http", protocol: "HTTP", port: 80}))
	kubectlApply(t, routeManifest("redirect", "redirect", "app.e2e.test",
		"filters:\n        - type: RequestRedirect\n          requestRedirect:\n            scheme: https\n            statusCode: 301"))
	waitForGatewayAddress(t, "redirect", e.defaultIP)

	client := newGatewayClient()
	waitFor(t, statusTimeout, "an HTTP to HTTPS redirect", func() (bool, string) {
		got, err := gatewayGet(client, "http://"+e.defaultIP+"/some/path?q=1", "app.e2e.test")
		if err != nil {
			return false, err.Error()
		}
		return got.code == 301 && got.location == "https://app.e2e.test/some/path?q=1",
			fmt.Sprintf("%d Location %q", got.code, got.location)
	})
}

// Two Gateways in the default group share its address; a Gateway in the
// internal group answers only for its own routes.
func TestGatewayIsolation(t *testing.T) {
	e := setupEnv(t)
	backends := []string{"iso-a", "iso-b", "iso-c"}
	defer cleanup(t, e, backends, backends)
	defer deleteGatewayObjects(t, []string{"iso-a", "iso-b", "iso-c"}, []string{"iso-a", "iso-b", "iso-c"}, nil)

	for _, name := range backends {
		backend(t, name, 1)
	}
	kubectlApply(t, gatewayManifest("iso-a", "default", listenerSpec{name: "http", protocol: "HTTP", port: 80, hostname: "a.e2e.test"}))
	kubectlApply(t, gatewayManifest("iso-c", "default", listenerSpec{name: "http", protocol: "HTTP", port: 80, hostname: "c.e2e.test"}))
	kubectlApply(t, gatewayManifest("iso-b", "internal", listenerSpec{name: "http", protocol: "HTTP", port: 80}))
	for _, name := range []string{"a", "b", "c"} {
		kubectlApply(t, routeManifest("iso-"+name, "iso-"+name, name+".e2e.test", backendRule("iso-"+name)))
	}
	waitForGatewayAddress(t, "iso-a", e.defaultIP)
	waitForGatewayAddress(t, "iso-c", e.defaultIP)
	waitForGatewayAddress(t, "iso-b", e.internalIP)

	waitForGatewayResponse(t, e.defaultIP, "a.e2e.test", 200, "iso-a-")
	waitForGatewayResponse(t, e.defaultIP, "c.e2e.test", 200, "iso-c-")
	waitForGatewayResponse(t, e.internalIP, "b.e2e.test", 200, "iso-b-")

	client := newGatewayClient()
	for _, check := range []struct{ ip, host string }{
		{e.internalIP, "a.e2e.test"},
		{e.internalIP, "c.e2e.test"},
		{e.defaultIP, "b.e2e.test"},
	} {
		got, err := gatewayGet(client, "http://"+check.ip+"/hostname", check.host)
		if err != nil {
			t.Errorf("%s via %s: %v", check.host, check.ip, err)
			continue
		}
		if got.code != 404 {
			t.Errorf("%s via %s = %d %q, want 404 from the other group's server", check.host, check.ip, got.code, got.body)
		}
	}
}

func TestGatewayStatusAddresses(t *testing.T) {
	e := setupEnv(t)
	defer cleanup(t, e, []string{"st-web"}, []string{"st-web"})
	defer deleteGatewayObjects(t, []string{"st"}, []string{"st"}, nil)

	backend(t, "st-web", 1)
	kubectlApply(t, gatewayManifest("st", "internal", listenerSpec{name: "http", protocol: "HTTP", port: 80}))
	kubectlApply(t, routeManifest("st", "st", "st.e2e.test", backendRule("st-web")))
	waitForGatewayAddress(t, "st", e.internalIP)

	if got, _ := gatewayField("st", "{.status.addresses[0].type}"); got != "IPAddress" {
		t.Errorf("address type = %q, want IPAddress", got)
	}
	if got, _ := gatewayField("st", `{.status.conditions[?(@.type=="Accepted")].status}`); got != "True" {
		t.Errorf("Accepted = %q", got)
	}
	waitFor(t, statusTimeout, "HTTPRoute st to be accepted", func() (bool, string) {
		out, err := kubectlOut("get", "httproute", "st", "-o",
			`jsonpath={.status.parents[0].controllerName} {.status.parents[0].conditions[?(@.type=="Accepted")].status}`)
		if err != nil {
			return false, err.Error()
		}
		return out == "node-lb.dvjn.dev/gateway True", out
	})

	service := "-l=app.kubernetes.io/managed-by=node-lb-proxy,node-lb.dvjn.dev/group=internal"
	out := kubectl(t, "-n", gatewayNamespace, "get", "services", service, "-o",
		`jsonpath={.items[0].spec.externalTrafficPolicy} {.items[0].metadata.annotations['node-lb\.dvjn\.dev/bound']}`)
	if fields := strings.Fields(out); len(fields) != 2 || fields[0] != "Local" || !strings.HasPrefix(fields[1], e.internalIP+"/TCP/80") {
		t.Errorf("group Service = %q, want Local policy and node-lb's bound annotation for %s", out, e.internalIP)
	}

	raw := kubectl(t, "-n", gatewayNamespace, "get", "services", service, "--show-managed-fields", "-o", "jsonpath={.items[0].metadata.managedFields}")
	var managed []struct {
		Manager  string          `json:"manager"`
		FieldsV1 json.RawMessage `json:"fieldsV1"`
	}
	if err := json.Unmarshal([]byte(raw), &managed); err != nil {
		t.Fatal(err)
	}
	var writers []string
	for _, entry := range managed {
		if strings.Contains(string(entry.FieldsV1), `"f:node-lb.dvjn.dev/gateways"`) {
			writers = append(writers, entry.Manager)
		}
	}
	if len(writers) != 1 || writers[0] != "controller" {
		t.Errorf("the group Service's members annotation was written by %v, want only the controller", writers)
	}
}
