package vmlab

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testLab(t *testing.T) *Lab {
	t.Helper()
	termuxHome, err := os.UserHomeDir()
	if err != nil { t.Fatal(err) }
	sharedData, err := os.MkdirTemp(termuxHome, ".umbrel-vm-lab-test-")
	if err != nil { t.Fatal(err) }
	t.Cleanup(func() { _ = os.RemoveAll(sharedData) })
	lab, err := New(Config{
		Root: filepath.Join(t.TempDir(), "lab"),
		Home: sharedData,
		ImageURL: defaultImageURL,
		ImageSHA256: "",
	})
	if err != nil {
		t.Fatal(err)
	}
	return lab
}

func TestNewRefusesToShareEntireTermuxHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil { t.Fatal(err) }
	_, err = New(Config{
		Root: filepath.Join(t.TempDir(), "lab"),
		Home: home,
		ImageURL: defaultImageURL,
		ImageSHA256: "",
	})
	if err == nil { t.Fatal("expected the entire Termux home to be rejected as a VM share") }
}

func TestImagePathsUseDedicatedGenericCloudDiskAndPreserveLegacyDisk(t *testing.T) {
	lab := testLab(t)
	base, overlay := lab.imagePaths()
	if filepath.Base(base) != "debian-13-genericcloud-arm64-base.qcow2" {
		t.Fatalf("unexpected Debian base image path: %s", base)
	}
	if filepath.Base(overlay) != "vm-lab-genericcloud.qcow2" {
		t.Fatalf("unexpected VM overlay path: %s", overlay)
	}
	legacy := filepath.Join(lab.cfg.Root, "images", "vm-lab.qcow2")
	if overlay == legacy {
		t.Fatal("genericcloud migration must not overwrite the previous VM disk")
	}
}

func TestPathInsideRequiresDescendant(t *testing.T) {
	root := filepath.Join(t.TempDir(), "umbrel-data")
	child := filepath.Join(root, "app-data", "example")
	if !pathInside(root, child) { t.Fatal("expected child path inside share") }
	if pathInside(root, filepath.Join(filepath.Dir(root), "private")) { t.Fatal("private sibling must be outside share") }
}

func TestNewRejectsSymlinkEscapingTermuxHome(t *testing.T) {
	termuxHome, err := os.UserHomeDir()
	if err != nil { t.Fatal(err) }
	parent, err := os.MkdirTemp(termuxHome, ".umbrel-vm-lab-link-test-")
	if err != nil { t.Fatal(err) }
	t.Cleanup(func() { _ = os.RemoveAll(parent) })
	outside := t.TempDir()
	link := filepath.Join(parent, "share")
	if err := os.Symlink(outside, link); err != nil { t.Fatal(err) }
	_, err = New(Config{
		Root: filepath.Join(t.TempDir(), "lab"),
		Home: link,
		ImageURL: defaultImageURL,
		ImageSHA256: "",
	})
	if err == nil { t.Fatal("expected a symlink escaping Termux HOME to be rejected") }
}

func TestNewRejectsShareOutsideTermuxHome(t *testing.T) {
	_, err := New(Config{
		Root: filepath.Join(t.TempDir(), "lab"),
		Home: filepath.Join(t.TempDir(), "private-share"),
		ImageURL: defaultImageURL,
		ImageSHA256: "",
	})
	if err == nil { t.Fatal("expected an external host directory to be rejected as the VM share") }
}

func TestNewRejectsUnsafeImageSourceAndDigest(t *testing.T) {
	base := Config{Root: t.TempDir(), ImageURL: "http://example.invalid/image.qcow2", ImageSHA256: ""}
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
	if strings.Contains(userData, lab.cfg.Home+"],") {
		t.Fatal("cloud-init mkdir command must not have a trailing comma")
	}
	if !strings.Contains(userData, "  - mkdir -p "+lab.cfg.Home+"\n") {
		t.Fatal("cloud-init mkdir shell command is missing or malformed")
	}
	for _, expected := range []string{
		"#cloud-config",
		"ssh_authorized_keys:",
		"ssh-ed25519 AAAATEST vm-lab-test",
		"docker.io",
		"docker-compose",
		"bootcmd:",
		"sed -i '\\|[[:space:]]/boot/efi[[:space:]]|d' /etc/fstab",
		"systemctl daemon-reload",
		"systemctl reset-failed boot-efi.mount local-fs.target",
		"systemctl start local-fs.target",
		"systemctl default",
		"docker.service.d/10-vm-lab.conf",
		"tcp://0.0.0.0:2375",
		"termuxhome " + lab.cfg.Home + " 9p",
		"  - systemctl enable --now docker",
	} {
		if !strings.Contains(userData, expected) {
			t.Fatalf("cloud-init user-data missing %q", expected)
		}
	}
}

func TestSeedMetadataHasInstanceID(t *testing.T) {
	lab := testLab(t)
	seedURL, err := lab.startSeedServer("ssh-ed25519 AAAATEST vm-lab-test")
	if err != nil {
		t.Fatal(err)
	}
	defer lab.stopSeedServer()

	// 10.0.2.2 is the QEMU guest alias. The host-side unit test must
	// reach the same listener through loopback while preserving its port.
	hostSeedURL := strings.Replace(seedURL, "10.0.2.2", "127.0.0.1", 1)
	response, err := http.Get(hostSeedURL + "meta-data")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || !strings.Contains(string(body), "instance-id: umbrel-vm-lab-05") {
		t.Fatalf("invalid NoCloud metadata: status=%d body=%q", response.StatusCode, body)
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
