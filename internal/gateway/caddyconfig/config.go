// Package caddyconfig renders a resolved gateway model as Caddy JSON.
package caddyconfig

type config struct {
	Admin   admin   `json:"admin"`
	Storage storage `json:"storage"`
	Apps    apps    `json:"apps"`
}

type admin struct {
	Disabled bool        `json:"disabled"`
	Config   adminConfig `json:"config"`
}

type adminConfig struct {
	Persist bool `json:"persist"`
}

type storage struct {
	Module string `json:"module"`
	Root   string `json:"root"`
}

type apps struct {
	HTTP httpApp `json:"http"`
	TLS  tlsApp  `json:"tls"`
}

type httpApp struct {
	GracePeriod string             `json:"grace_period"`
	Servers     map[string]*server `json:"servers"`
}

type server struct {
	Listen                []string    `json:"listen"`
	Protocols             []string    `json:"protocols"`
	AutomaticHTTPS        autoHTTPS   `json:"automatic_https"`
	StrictSNIHost         bool        `json:"strict_sni_host,omitempty"`
	TLSConnectionPolicies []tlsPolicy `json:"tls_connection_policies,omitempty"`
	Routes                []route     `json:"routes"`
}

type autoHTTPS struct {
	Disable bool `json:"disable"`
}

type tlsPolicy struct {
	CertificateSelection certificateSelection `json:"certificate_selection"`
}

type certificateSelection struct {
	AnyTag []string `json:"any_tag"`
}

type route struct {
	Match    []matcher `json:"match,omitempty"`
	Handle   []handler `json:"handle"`
	Terminal bool      `json:"terminal,omitempty"`
}

type matcher struct {
	Host         []string                 `json:"host,omitempty"`
	HeaderRegexp map[string]regexpMatcher `json:"header_regexp,omitempty"`
	PathRegexp   *regexpMatcher           `json:"path_regexp,omitempty"`
}

type regexpMatcher struct {
	Pattern string `json:"pattern"`
}

// handler holds the fields of the subroute, static_response and
// reverse_proxy handlers; each renders only its own.
type handler struct {
	Handler string `json:"handler"`

	Routes []route `json:"routes,omitempty"`

	StatusCode int                 `json:"status_code,omitempty"`
	Headers    map[string][]string `json:"headers,omitempty"`

	Upstreams     []upstream     `json:"upstreams,omitempty"`
	LoadBalancing *loadBalancing `json:"load_balancing,omitempty"`
	HealthChecks  *healthChecks  `json:"health_checks,omitempty"`
	Transport     *transport     `json:"transport,omitempty"`
}

type upstream struct {
	Dial string `json:"dial"`
}

type loadBalancing struct {
	SelectionPolicy selectionPolicy `json:"selection_policy"`
	Retries         int             `json:"retries"`
}

type selectionPolicy struct {
	Policy  string `json:"policy"`
	Weights []int  `json:"weights,omitempty"`
}

type healthChecks struct {
	Passive passiveHealthChecks `json:"passive"`
}

type passiveHealthChecks struct {
	FailDuration string `json:"fail_duration"`
	MaxFails     int    `json:"max_fails"`
}

type transport struct {
	Protocol  string    `json:"protocol"`
	KeepAlive keepAlive `json:"keep_alive"`
}

type keepAlive struct {
	IdleTimeout string `json:"idle_timeout"`
}

type tlsApp struct {
	Certificates        *certificates `json:"certificates,omitempty"`
	DisableOCSPStapling bool          `json:"disable_ocsp_stapling"`
	DisableStorageCheck bool          `json:"disable_storage_check"`
	DisableStorageClean bool          `json:"disable_storage_clean"`
}

type certificates struct {
	LoadPEM []pemCertificate `json:"load_pem"`
}

type pemCertificate struct {
	Certificate string   `json:"certificate"`
	Key         string   `json:"key"`
	Tags        []string `json:"tags"`
}
