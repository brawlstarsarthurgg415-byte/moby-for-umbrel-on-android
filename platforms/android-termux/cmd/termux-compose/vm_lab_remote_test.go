package main

import (
	"path/filepath"
	"testing"

	"github.com/moby/moby/v2/platforms/android-termux/compose"
)

func TestParseVMPortMapping(t *testing.T) {
	tests := []struct {
		input string
		want portForward
	}{
		{"8080:80", portForward{HostPort: 8080, GuestPort: 80, Protocol: "tcp"}},
		{"127.0.0.1:8443:443/tcp", portForward{HostPort: 8443, GuestPort: 443, Protocol: "tcp"}},
		{"0.0.0.0:5353:53/udp", portForward{HostPort: 5353, GuestPort: 53, Protocol: "udp"}},
	}
	for _, test := range tests {
		got, err := parseVMPort(test.input)
		if err != nil { t.Fatalf("%s: %v", test.input, err) }
		if got != test.want { t.Fatalf("%s: got %+v want %+v", test.input, got, test.want) }
	}
	for _, input := range []string{"80:80", "8080-8082:80-82", "192.168.1.10:8080:80", "8080:80/sctp", "80"} {
		if _, err := parseVMPort(input); err == nil { t.Errorf("accepted unsafe/unsupported mapping %q", input) }
	}
}

func TestGuestPathRequiresSharedHome(t *testing.T) {
	home := t.TempDir()
	got, err := guestPath(filepath.Join(home, "umbrel-data", "app", "compose.yml"), home)
	if err != nil { t.Fatal(err) }
	if got != "/mnt/termuxhome/umbrel-data/app/compose.yml" { t.Fatalf("unexpected guest path %q", got) }
	if _, err := guestPath(t.TempDir(), home); err == nil { t.Fatal("accepted path outside shared Termux home") }
}

func TestProjectRoutesAsOneGroupWhenAnyServiceNeedsVM(t *testing.T) {
	project := &compose.Project{Services: map[string]*compose.Service{
		"native": {Name: "native", Image: "busybox:latest"},
		"kernel": {Name: "kernel", Image: "example/kernel:latest", Privileged: true},
	}}
	required, _, err := projectVMLabReason(opts{arch: "linux/arm64"}, project)
	if err != nil { t.Fatal(err) }
	if !required { t.Fatal("one kernel-dependent service must route the whole Compose app to VM Lab") }
}

func TestProjectRejectsPhysicalAndroidDevicePassthrough(t *testing.T) {
	project := &compose.Project{Services: map[string]*compose.Service{
		"hardware": {Name: "hardware", Image: "example/hardware:latest", Devices: []string{"/dev/example:/dev/example"}},
	}}
	if _, _, err := projectVMLabReason(opts{arch: "linux/arm64"}, project); err == nil {
		t.Fatal("VM Lab must not claim access to physical Android host devices")
	}
}

func TestVMLabBindMountsMustBeInsideSharedHome(t *testing.T) {
	home := t.TempDir()
	project := &compose.Project{Services: map[string]*compose.Service{
		"app": {Name: "app", Volumes: []string{filepath.Join(home, "data")+":/data", "named-volume:/cache", "/var/run/docker.sock:/var/run/docker.sock"}},
	}}
	if err := validateVMLabVolumes(project, home, home); err != nil { t.Fatal(err) }
	project.Services["app"].Volumes = []string{filepath.Join(t.TempDir(), "private")+":/private"}
	if err := validateVMLabVolumes(project, home, home); err == nil { t.Fatal("accepted bind mount outside shared home") }
}

func TestVMBackendStateSurvivesComposeFileChanges(t *testing.T) {
	o := opts{data: t.TempDir(), project: "sample"}
	if savedVMBackend(o) { t.Fatal("unexpected VM backend state") }
	if err := saveVMBackend(o); err != nil { t.Fatal(err) }
	if !savedVMBackend(o) { t.Fatal("VM backend choice was not persisted") }
	clearSavedBackend(o)
	if savedVMBackend(o) { t.Fatal("VM backend state was not cleared") }
}
