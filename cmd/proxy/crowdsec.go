package main

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/dvjn/node-lb/internal/proxy/caddyconfig"
)

const crowdSecAPIKeyEnv = "CROWDSEC_API_KEY"

type crowdSecFlags struct {
	lapiURL, appSecURL, groups, apiKeyFile string
}

// options checks the bouncer key is readable now, but hands Caddy a
// placeholder, so the key never appears in a rendered config.
func (f crowdSecFlags) options(getenv func(string) string, readFile func(string) ([]byte, error)) (*caddyconfig.CrowdSec, error) {
	if f.lapiURL == "" {
		if f.appSecURL != "" || f.groups != "" || f.apiKeyFile != "" {
			return nil, errors.New("-crowdsec-appsec-url, -crowdsec-groups and -crowdsec-api-key-file need -crowdsec-lapi-url")
		}
		return nil, nil
	}
	for flag, raw := range map[string]string{"-crowdsec-lapi-url": f.lapiURL, "-crowdsec-appsec-url": f.appSecURL} {
		if raw == "" {
			continue
		}
		if u, err := url.Parse(raw); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("%s %q is not an http or https URL", flag, raw)
		}
	}
	var groups []string
	for group := range strings.SplitSeq(f.groups, ",") {
		if group = strings.TrimSpace(group); group != "" {
			groups = append(groups, group)
		}
	}
	if len(groups) == 0 {
		return nil, errors.New("-crowdsec-lapi-url needs -crowdsec-groups to name at least one group")
	}

	key, placeholder := getenv(crowdSecAPIKeyEnv), "{env."+crowdSecAPIKeyEnv+"}"
	if f.apiKeyFile != "" {
		if strings.ContainsAny(f.apiKeyFile, "{}") {
			return nil, fmt.Errorf("-crowdsec-api-key-file %q must not contain braces", f.apiKeyFile)
		}
		raw, err := readFile(f.apiKeyFile)
		if err != nil {
			return nil, fmt.Errorf("reading the CrowdSec API key: %w", err)
		}
		key, placeholder = string(raw), "{file."+f.apiKeyFile+"}"
	}
	if strings.TrimSpace(key) == "" {
		return nil, fmt.Errorf("no CrowdSec API key: set $%s or -crowdsec-api-key-file", crowdSecAPIKeyEnv)
	}
	return &caddyconfig.CrowdSec{APIURL: f.lapiURL, APIKey: placeholder, AppSecURL: f.appSecURL, Groups: groups}, nil
}

func (f crowdSecFlags) keySource() string {
	if f.apiKeyFile != "" {
		return "file " + f.apiKeyFile
	}
	return "$" + crowdSecAPIKeyEnv
}
