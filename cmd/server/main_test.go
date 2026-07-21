package main

import "testing"

func TestEnvOrDefault(t *testing.T) {
	t.Setenv("ASTER_GATEWAY_TEST_VALUE", "configured")

	if got := envOrDefault("ASTER_GATEWAY_TEST_VALUE", "fallback"); got != "configured" {
		t.Fatalf("envOrDefault() = %q, want configured", got)
	}
	if got := envOrDefault("ASTER_GATEWAY_MISSING_VALUE", "fallback"); got != "fallback" {
		t.Fatalf("envOrDefault() = %q, want fallback", got)
	}
}
