package proxy

import (
	"go/build"
	"strings"
	"testing"
)

// Invariant: the plan and its renderer stay independent of any input API,
// so a second input reuses them without a Gateway API import.
func TestNeutralPackagesDoNotImportGatewayAPI(t *testing.T) {
	for _, dir := range []string{".", "caddyconfig"} {
		pkg, err := build.ImportDir(dir, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range pkg.Imports {
			if strings.HasPrefix(path, "sigs.k8s.io/gateway-api") || strings.HasSuffix(path, "/internal/proxy/gatewayapi") {
				t.Errorf("package %s imports %s", pkg.Name, path)
			}
		}
	}
}
