package main

import (
	"strings"
	"testing"

	"github.com/moby/moby/v2/platforms/android-termux/compose"
)

func TestNormalizePlatform(t *testing.T) {
	tests := []struct {
		input string
		want  string
		ok    bool
	}{
		{"linux/arm64", "linux/arm64", true},
		{"linux/aarch64", "linux/arm64", true},
		{"linux/amd64", "linux/amd64", true},
		{"linux/x86_64", "linux/amd64", true},
		{"linux/arm64/v8", "linux/arm64", true},
		{"windows/amd64", "", false},
		{"linux/386", "", false},
		{"arm64", "", false},
	}
	for _, test := range tests {
		got, err := normalizePlatform(test.input)
		if test.ok && err != nil {
			t.Errorf("%q: unexpected error: %v", test.input, err)
		}
		if !test.ok && err == nil {
			t.Errorf("%q: expected rejection, got %q", test.input, got)
		}
		if test.ok && got != test.want {
			t.Errorf("%q: got %q, want %q", test.input, got, test.want)
		}
	}
}

func TestServicePlatformOverridesHostDefault(t *testing.T) {
	service := &compose.Service{Platform: "linux/amd64"}
	got, err := servicePlatform(service, "linux/arm64")
	if err != nil {
		t.Fatal(err)
	}
	if got != "linux/amd64" {
		t.Fatalf("got %q, want linux/amd64", got)
	}
}

func TestQemuUserIsAllowedOnlyForUserspaceArchitectureFallback(t *testing.T) {
	service := &compose.Service{Platform: "linux/amd64"}
	verdict := compose.Classify(service)
	if got := unsupportedForPlatform(service, verdict, "linux/amd64", false); !strings.Contains(got, "qemu-x86_64") {
		t.Fatalf("missing emulator diagnostic: %q", got)
	}
	if got := unsupportedForPlatform(service, verdict, "linux/amd64", true); got != "" {
		t.Fatalf("QEMU user-mode should allow a plain x86 userspace service, got %q", got)
	}

	service.Privileged = true
	verdict = compose.Classify(service)
	if got := unsupportedForPlatform(service, verdict, "linux/amd64", true); !strings.Contains(got, "VM Lab") {
		t.Fatalf("QEMU user-mode must not satisfy a privileged workload: %q", got)
	}
}

func TestArm64AndUnsupportedComposeRequirements(t *testing.T) {
	service := &compose.Service{Platform: "linux/arm64"}
	if got := unsupportedForPlatform(service, compose.Classify(service), "linux/arm64", false); got != "" {
		t.Fatalf("plain ARM64 userspace should be supported by the PRoot runner, got %q", got)
	}

	service.Unsupported = []string{"healthcheck"}
	got := unsupportedForPlatform(service, compose.Classify(service), "linux/arm64", false)
	if !strings.Contains(got, "healthcheck") {
		t.Fatalf("unsupported Compose key should be reported: %q", got)
	}
}
