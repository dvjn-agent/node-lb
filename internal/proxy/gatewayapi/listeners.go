package gatewayapi

import (
	"crypto/tls"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/dvjn/node-lb/internal/proxy"
)

func resolveListeners(gateway *gatewayv1.Gateway, secrets map[types.NamespacedName]*corev1.Secret) []*Listener {
	var listeners []*Listener
	for _, spec := range gateway.Spec.Listeners {
		listener := &Listener{
			Name:             spec.Name,
			Port:             spec.Port,
			Protocol:         spec.Protocol,
			Supported:        true,
			HTTPRouteAllowed: true,
			allowed:          spec.AllowedRoutes,
		}
		if spec.Hostname != nil {
			listener.Hostname = string(*spec.Hostname)
		}

		switch spec.Protocol {
		case gatewayv1.HTTPProtocolType:
		case gatewayv1.HTTPSProtocolType:
			if spec.TLS != nil && spec.TLS.Mode != nil && *spec.TLS.Mode != gatewayv1.TLSModeTerminate {
				listener.Supported = false
				listener.UnsupportedReason = string(gatewayv1.ListenerReasonUnsupportedProtocol)
				listener.UnsupportedBy = fmt.Sprintf("TLS mode %s is not supported", *spec.TLS.Mode)
				break
			}
			if spec.TLS != nil && len(spec.TLS.Options) > 0 {
				listener.Supported = false
				listener.UnsupportedReason = string(gatewayv1.ListenerReasonUnsupportedValue)
				listener.UnsupportedBy = "tls.options is not supported"
				break
			}
			resolveCertificate(gateway, spec, listener, secrets)
		default:
			listener.Supported = false
			listener.UnsupportedReason = string(gatewayv1.ListenerReasonUnsupportedProtocol)
			listener.UnsupportedBy = fmt.Sprintf("protocol %s is not supported", spec.Protocol)
		}

		if spec.AllowedRoutes != nil && len(spec.AllowedRoutes.Kinds) > 0 {
			listener.HTTPRouteAllowed = false
			for _, kind := range spec.AllowedRoutes.Kinds {
				if (kind.Group == nil || *kind.Group == gatewayv1.GroupName) && kind.Kind == "HTTPRoute" {
					listener.HTTPRouteAllowed = true
				} else {
					listener.InvalidKinds = true
				}
			}
		}
		listeners = append(listeners, listener)
	}
	return listeners
}

// resolveCertificate uses the first certificateRef that resolves to a
// usable kubernetes.io/tls Secret in the Gateway's namespace.
func resolveCertificate(gateway *gatewayv1.Gateway, spec gatewayv1.Listener, listener *Listener, secrets map[types.NamespacedName]*corev1.Secret) {
	if spec.TLS == nil || len(spec.TLS.CertificateRefs) == 0 {
		listener.CertReason = string(gatewayv1.ListenerReasonInvalidCertificateRef)
		listener.CertMessage = "an HTTPS listener needs a certificateRef"
		return
	}
	for i, ref := range spec.TLS.CertificateRefs {
		reason, message, cert := checkCertificateRef(gateway, ref, secrets)
		if cert != nil {
			cert.Tag = fmt.Sprintf("%s/%s/%s", gateway.Namespace, gateway.Name, spec.Name)
			listener.Certificate = cert
			listener.CertReason, listener.CertMessage = "", ""
			return
		}
		if i == 0 {
			listener.CertReason, listener.CertMessage = reason, message
		}
	}
}

func checkCertificateRef(gateway *gatewayv1.Gateway, ref gatewayv1.SecretObjectReference, secrets map[types.NamespacedName]*corev1.Secret) (string, string, *proxy.Certificate) {
	invalid := string(gatewayv1.ListenerReasonInvalidCertificateRef)
	if (ref.Group != nil && *ref.Group != "") || (ref.Kind != nil && *ref.Kind != "Secret") {
		return invalid, "certificateRefs must be core Secrets", nil
	}
	namespace := gateway.Namespace
	if ref.Namespace != nil && string(*ref.Namespace) != gateway.Namespace {
		return string(gatewayv1.ListenerReasonRefNotPermitted),
			fmt.Sprintf("Secret %s/%s is in another namespace; ReferenceGrant is not supported", *ref.Namespace, ref.Name), nil
	}
	name := types.NamespacedName{Namespace: namespace, Name: string(ref.Name)}
	secret := secrets[name]
	if secret == nil || secret.Type != corev1.SecretTypeTLS {
		return invalid, fmt.Sprintf("Secret %s of type kubernetes.io/tls not found", name), nil
	}
	cert, key := secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey]
	if _, err := tls.X509KeyPair(cert, key); err != nil {
		return invalid, fmt.Sprintf("Secret %s does not hold a valid certificate and key: %v", name, err), nil
	}
	return "", "", &proxy.Certificate{Cert: cert, Key: key}
}

type portClaim struct {
	protocol gatewayv1.ProtocolType
	gateway  *Gateway
	held     []heldHostname
}

type heldHostname struct {
	hostname string
	gateway  *Gateway
}

// assignConflicts treats the listeners of a group's Gateways as one set.
// Inside a Gateway, listeners on one port conflict only on a different
// protocol or an identical hostname, as Gateway API defines. Across
// Gateways, the older Gateway keeps the port, and a newer Gateway's listener
// also loses when its hostname overlaps one the older Gateway holds, since
// one Caddy server could not tell their requests apart.
func assignConflicts(gateways []*Gateway, group string) {
	claims := map[int32]*portClaim{}
	for _, gateway := range gateways {
		for _, listener := range gateway.Listeners {
			if !listener.Supported {
				continue
			}
			for _, other := range gateway.Listeners {
				if other == listener || !other.Supported || other.Port != listener.Port {
					continue
				}
				if other.Protocol != listener.Protocol {
					listener.Conflict = string(gatewayv1.ListenerReasonProtocolConflict)
					listener.ConflictMessage = fmt.Sprintf("listener %s of this Gateway uses port %d with protocol %s", other.Name, other.Port, other.Protocol)
					break
				}
				if other.Hostname == listener.Hostname {
					listener.Conflict = string(gatewayv1.ListenerReasonHostnameConflict)
					listener.ConflictMessage = fmt.Sprintf("listener %s of this Gateway uses port %d with the same hostname", other.Name, other.Port)
				}
			}
			if listener.Conflict != "" {
				continue
			}
			claim := claims[listener.Port]
			if claim == nil {
				continue
			}
			if claim.protocol != listener.Protocol {
				listener.Conflict = string(gatewayv1.ListenerReasonProtocolConflict)
				listener.ConflictMessage = fmt.Sprintf("older Gateway %s in node-lb group %s uses port %d with protocol %s",
					claim.gateway.Key, group, listener.Port, claim.protocol)
				continue
			}
			for _, held := range claim.held {
				if proxy.HostnamesOverlap(held.hostname, listener.Hostname) {
					listener.Conflict = string(gatewayv1.ListenerReasonHostnameConflict)
					listener.ConflictMessage = fmt.Sprintf("older Gateway %s in node-lb group %s holds an overlapping hostname on port %d",
						held.gateway.Key, group, listener.Port)
					break
				}
			}
		}
		for _, listener := range gateway.Listeners {
			if !listener.HoldsPort() {
				continue
			}
			claim := claims[listener.Port]
			if claim == nil {
				claim = &portClaim{protocol: listener.Protocol, gateway: gateway}
				claims[listener.Port] = claim
			}
			claim.held = append(claim.held, heldHostname{hostname: listener.Hostname, gateway: gateway})
		}
	}
}
