package main

import "testing"

func TestHealthProbeIsDisabledByDefault(t *testing.T) {
	if defaultHealthProbeBindAddress != "0" {
		t.Fatalf("default probe address = %q, want \"0\"", defaultHealthProbeBindAddress)
	}
}
