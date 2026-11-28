package main

import "testing"

func TestGinTestModeStartupRejected(t *testing.T) {
	if err := validateGinMode("test", false); err == nil {
		t.Fatal("production test mode allowed")
	}
	if err := validateGinMode("test", true); err != nil {
		t.Fatal(err)
	}
	if err := validateGinMode("release", false); err != nil {
		t.Fatal(err)
	}
}
