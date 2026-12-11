package main

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/dvjn/node-lb/internal/proxy/caddyconfig"
)

func TestCrowdSecFlags(t *testing.T) {
	env := func(key string) func(string) string {
		return func(name string) string {
			if name == crowdSecAPIKeyEnv {
				return key
			}
			return ""
		}
	}
	files := func(name string) ([]byte, error) {
		if name == "/secret/key" {
			return []byte("from-file\n"), nil
		}
		return nil, os.ErrNotExist
	}
	for _, tc := range []struct {
		name  string
		flags crowdSecFlags
		key   string
		want  *caddyconfig.CrowdSec
		err   string
	}{
		{name: "off by default", want: nil},
		{name: "groups without a LAPI", flags: crowdSecFlags{groups: "public"}, err: "need -crowdsec-lapi-url"},
		{name: "key from the environment", key: "secret",
			flags: crowdSecFlags{lapiURL: "http://crowdsec:8080", groups: "public, edge ,"},
			want:  &caddyconfig.CrowdSec{APIURL: "http://crowdsec:8080", APIKey: "{env.CROWDSEC_API_KEY}", Groups: []string{"public", "edge"}}},
		{name: "key from a file wins", key: "secret",
			flags: crowdSecFlags{lapiURL: "http://crowdsec:8080", appSecURL: "http://crowdsec:7422", groups: "public", apiKeyFile: "/secret/key"},
			want:  &caddyconfig.CrowdSec{APIURL: "http://crowdsec:8080", APIKey: "{file./secret/key}", AppSecURL: "http://crowdsec:7422", Groups: []string{"public"}}},
		{name: "no key", flags: crowdSecFlags{lapiURL: "http://crowdsec:8080", groups: "public"}, err: "no CrowdSec API key"},
		{name: "unreadable key file", key: "secret", flags: crowdSecFlags{lapiURL: "http://crowdsec:8080", groups: "public", apiKeyFile: "/missing"}, err: "reading"},
		{name: "no groups", key: "secret", flags: crowdSecFlags{lapiURL: "http://crowdsec:8080"}, err: "at least one group"},
		{name: "not a URL", key: "secret", flags: crowdSecFlags{lapiURL: "crowdsec:8080", groups: "public"}, err: "not an http or https URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.flags.options(env(tc.key), files)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

// Invariant: the key itself never reaches the rendered config or the logs.
func TestCrowdSecKeyStaysOutOfTheConfig(t *testing.T) {
	for _, flags := range []crowdSecFlags{
		{lapiURL: "http://crowdsec:8080", groups: "public"},
		{lapiURL: "http://crowdsec:8080", groups: "public", apiKeyFile: "/run/key"},
	} {
		got, err := flags.options(func(string) string { return "the-key" },
			func(string) ([]byte, error) { return []byte("the-key"), nil })
		if err != nil {
			t.Fatal(err)
		}
		for _, field := range []string{got.APIKey, flags.keySource()} {
			if strings.Contains(field, "the-key") {
				t.Errorf("the key leaks into %q", field)
			}
		}
	}
}
