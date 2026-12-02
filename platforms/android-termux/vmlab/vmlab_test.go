package vmlab

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func testLab(t *testing.T) *Lab {
	t.Helper()
	lab, err := New(Config{
		Root: filepath.Join(t.TempDir(), "lab"),
		Home: filepath.Join(t.TempDir(), "termux-home"),
		ImageURL: defaultImageURL,
		ImageSHA256: defaultImageSHA,
	})
	if err != nil {
		t.Fatal(err)
	}
	return lab
}

func TestNewRejectsUnsafeImageSourceAndDigest(t *testing.T) {
	base := Config{Root: t.TempDir(), ImageURL: "http://example.invalid/image.qcow2", ImageSHA256: defaultImageSHA}
	if _, err := New(base); err == nil {
		t.Fatal("expected non-HTTPS image source to be rejected")
	}
	base.ImageURL = defaultImageURL
	base.ImageSHA256 = "not-a-sha"
	if _, err := New(base); err == nil {
		t.Fatal("expected malformed image digest to be rejected")
	}
}

func TestCloudInitDeclaresDockerComposeAndSharedHomeMount(t *testing.T) {
	lab := testLab(t)
	userData := lab.cloudInitUserData("ssh-ed25519 AAAATEST vm-lab-test")
	for _, expected := range []string{
		"#cloud-config",
		"ssh_authorized_keys:",
		"ssh-ed25519 AAAATEST vm-lab-test",
		"docker.io",
		"docker-compose",
		"qemu-user-static",
		"binfmt-support",
		"systemd-binfmt",
		"docker.service.d/10-vm-lab.conf",
		"tcp://0.0.0.0:2375",
		"termuxhome /mnt/termuxhome 9p",
		"systemctl, enable, --now, docker",
	} {
		if !strings.Contains(userData, expected) {
			t.Fatalf("cloud-init user-data missing %q", expected)
		}
	}
}

func TestQemuArgumentsUseOnePersistentGuestAndLoopbackControlPorts(t *testing.T) {
	lab := testLab(t)
	args := strings.Join(lab.qemuArguments(
		"/firmware/code.fd",
		"/lab/vars.fd",
		"/lab/vm-lab.qcow2",
		"http://10.0.2.2:9999/token/",
	), " ")
	for _, expected := range []string{
		"virt,accel=tcg",
		"-smp 2",
		"-m 1024",
		"hostfwd=tcp:127.0.0.1:2222-:22",
		"hostfwd=tcp:127.0.0.1:2376-:2375",
		"mount_tag=termuxhome",
		"security_model=none",
		"ds=nocloud-net;s=http://10.0.2.2:9999/token/",
		"vm-lab.qcow2",
	} {
		if !strings.Contains(args, expected) {
			t.Fatalf("QEMU arguments missing %q: %s", expected, args)
		}
	}
}

func TestControlHealthDoesNotClaimGuestIsReady(t *testing.T) {
	lab := testLab(t)
	server := httptest.NewServer(lab.Handler())
	defer server.Close()

	response, err := http.Get(server.URL + "/_ping")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || string(body) != "OK" {
		t.Fatalf("supervisor ping: status=%d body=%q", response.StatusCode, body)
	}

	response, err = http.Get(server.URL + "/vm-lab/ready")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("guest must stay unready before Docker starts; got HTTP %d", response.StatusCode)
	}
}


func TestVMStartControlRequiresPOST(t *testing.T) {
	lab := testLab(t)
	server := httptest.NewServer(lab.Handler())
	defer server.Close()
	response, err := http.Get(server.URL + "/vm-lab/start")
	if err != nil { t.Fatal(err) }
	response.Body.Close()
	if response.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /vm-lab/start must not trigger VM boot; got HTTP %d", response.StatusCode)
	}
}

func TestPortForwardValidationFailsClosed(t *testing.T) {
	lab := testLab(t)
	if err := lab.AddForward(80, 80, "tcp"); err == nil {
		t.Fatal("expected privileged host port to be rejected")
	}
	if err := lab.AddForward(3100, 3100, "icmp"); err == nil {
		t.Fatal("expected unsupported protocol to be rejected")
	}
	if err := lab.AddForward(2376, 2376, "tcp"); err == nil {
		t.Fatal("expected reserved Docker control port to be rejected")
	}
}
