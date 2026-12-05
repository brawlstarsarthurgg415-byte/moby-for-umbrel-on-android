package vmlab

import (
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func testLab(t *testing.T) *Lab {
	t.Helper()
	termuxHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	sharedData, err := os.MkdirTemp(termuxHome, ".umbrel-vm-lab-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sharedData) })
	lab, err := New(Config{
		Root:        filepath.Join(t.TempDir(), "lab"),
		Home:        sharedData,
		ImageURL:    defaultImageURL,
		ImageSHA256: "",
	})
	if err != nil {
		t.Fatal(err)
	}
	return lab
}

func TestNewRefusesToShareEntireTermuxHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	_, err = New(Config{
		Root:        filepath.Join(t.TempDir(), "lab"),
		Home:        home,
		ImageURL:    defaultImageURL,
		ImageSHA256: "",
	})
	if err == nil {
		t.Fatal("expected the entire Termux home to be rejected as a VM share")
	}
}

func TestImagePathsUseDedicatedGenericCloudDiskAndPreserveLegacyDisk(t *testing.T) {
	lab := testLab(t)
	base, overlay := lab.imagePaths()
	if filepath.Base(base) != "debian-13-genericcloud-arm64-base.qcow2" {
		t.Fatalf("unexpected Debian base image path: %s", base)
	}
	if filepath.Base(overlay) != "vm-lab-genericcloud-termux-v2.qcow2" {
		t.Fatalf("unexpected VM overlay path: %s", overlay)
	}
	legacy := filepath.Join(lab.cfg.Root, "images", "vm-lab.qcow2")
	if overlay == legacy {
		t.Fatal("genericcloud migration must not overwrite the previous VM disk")
	}
}

func TestPatchTermuxFstabRemovesUnusedEFIMount(t *testing.T) {
	input := "PARTUUID=7e4300ff-2c38-4dc0-a539-97848c657495 / ext4 rw,discard 0 1\n" +
		"PARTUUID=0a53e42e-39a1-455c-a935-30b69549585c /boot/efi vfat defaults,umask=077 0 2\n"
	got, changed := patchTermuxFstab(input)
	if !changed {
		t.Fatal("expected unused EFI fstab entry to be removed")
	}
	if strings.Contains(got, "/boot/efi") {
		t.Fatalf("EFI mount must not block direct-kernel QEMU boot: %q", got)
	}
	if !strings.Contains(got, "/ ext4 rw,discard 0 1") {
		t.Fatalf("root filesystem entry was unexpectedly changed: %q", got)
	}
	again, changed := patchTermuxFstab(got)
	if changed || again != got {
		t.Fatal("EFI fstab patch must be idempotent")
	}
}

func TestLargestGPTPartition(t *testing.T) {
	image := filepath.Join(t.TempDir(), "disk.raw")
	file, err := os.Create(image)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(512 * 8192); err != nil {
		t.Fatal(err)
	}
	header := make([]byte, 512)
	copy(header[:8], "EFI PART")
	binary.LittleEndian.PutUint64(header[72:80], 2)
	binary.LittleEndian.PutUint32(header[80:84], 4)
	binary.LittleEndian.PutUint32(header[84:88], 128)
	if _, err := file.WriteAt(header, 512); err != nil {
		t.Fatal(err)
	}
	entries := make([]byte, 4*128)
	copy(entries[:16], []byte("linux-root-type!"))
	copy(entries[16:32], []byte("linux-root-uuid!"))
	binary.LittleEndian.PutUint64(entries[32:40], 2048)
	binary.LittleEndian.PutUint64(entries[40:48], 6143)
	copy(entries[128:144], []byte("efi-partition!!"))
	copy(entries[144:160], []byte("efi-partition-id"))
	binary.LittleEndian.PutUint64(entries[160:168], 1024)
	binary.LittleEndian.PutUint64(entries[168:176], 2047)
	if _, err := file.WriteAt(entries, 1024); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	start, count, err := largestGPTPartition(image)
	if err != nil {
		t.Fatal(err)
	}
	if start != 2048 || count != 4096 {
		t.Fatalf("unexpected root partition: start=%d count=%d", start, count)
	}
}

func TestPathInsideRequiresDescendant(t *testing.T) {
	root := filepath.Join(t.TempDir(), "umbrel-data")
	child := filepath.Join(root, "app-data", "example")
	if !pathInside(root, child) {
		t.Fatal("expected child path inside share")
	}
	if pathInside(root, filepath.Join(filepath.Dir(root), "private")) {
		t.Fatal("private sibling must be outside share")
	}
}

func TestNewRejectsSymlinkEscapingTermuxHome(t *testing.T) {
	termuxHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	parent, err := os.MkdirTemp(termuxHome, ".umbrel-vm-lab-link-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(parent) })
	outside := t.TempDir()
	link := filepath.Join(parent, "share")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	_, err = New(Config{
		Root:        filepath.Join(t.TempDir(), "lab"),
		Home:        link,
		ImageURL:    defaultImageURL,
		ImageSHA256: "",
	})
	if err == nil {
		t.Fatal("expected a symlink escaping Termux HOME to be rejected")
	}
}

func TestNewRejectsShareOutsideTermuxHome(t *testing.T) {
	_, err := New(Config{
		Root:        filepath.Join(t.TempDir(), "lab"),
		Home:        filepath.Join(t.TempDir(), "private-share"),
		ImageURL:    defaultImageURL,
		ImageSHA256: "",
	})
	if err == nil {
		t.Fatal("expected an external host directory to be rejected as the VM share")
	}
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
	if strings.Contains(userData, "append: true") {
		t.Fatal("cloud-init must not append a duplicate shared-home entry to /etc/fstab")
	}
	if !strings.Contains(userData, "awk '$2 != \""+lab.cfg.Home+"\"' /etc/fstab") {
		t.Fatal("cloud-init must remove an existing shared-home fstab entry before adding it")
	}
	if strings.Count(userData, "termuxhome "+lab.cfg.Home+" 9p") != 1 {
		t.Fatal("cloud-init must declare exactly one shared-home mount")
	}
	for _, expected := range []string{
		"#cloud-config",
		"ssh_authorized_keys:",
		"ssh-ed25519 AAAATEST vm-lab-test",
		"apt-get install -y docker.io docker-compose socat openssh-server rsync",
		"usermod -aG docker umbrel",
		"docker.service.d/10-vm-lab.conf",
		"tcp://0.0.0.0:2375",
		"termuxhome " + lab.cfg.Home + " 9p",
		"  - mount -a || true",
		"  - systemctl enable --now docker",
	} {
		if !strings.Contains(userData, expected) {
			t.Fatalf("cloud-init user-data missing %q", expected)
		}
	}
	if strings.Contains(userData, "qemu-user-binfmt") {
		t.Fatal("VM Lab must not install qemu-user-binfmt unless cross-architecture emulation is explicitly requested")
	}
	if strings.Contains(userData, "bootcmd:") || strings.Contains(userData, "systemctl default") {
		t.Fatal("cloud-init must not re-enter the systemd default target during init-local")
	}
}

func TestNoCloudSeedContainsLocalMetadataAndDHCPNetworkConfig(t *testing.T) {
	lab := testLab(t)
	seedISO, err := lab.createSeedISO("ssh-ed25519 AAAATEST vm-lab-test")
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(seedISO); err != nil || info.Size() == 0 {
		t.Fatalf("NoCloud seed ISO missing or empty: info=%v err=%v", info, err)
	}
	listing, err := exec.Command("xorriso", "-indev", seedISO, "-ls", "/").CombinedOutput()
	if err != nil {
		t.Fatalf("inspect NoCloud seed ISO: %v: %s", err, listing)
	}
	volume, err := exec.Command("xorriso", "-indev", seedISO, "-pvd_info").CombinedOutput()
	if err != nil || !strings.Contains(string(volume), "Volume id    : 'cidata'") {
		t.Fatalf("NoCloud seed ISO must use the exact lowercase cidata volume label: err=%v output=%s", err, volume)
	}
	for _, name := range []string{"user-data", "meta-data", "network-config"} {
		if !strings.Contains(string(listing), name) {
			t.Fatalf("NoCloud ISO is missing %s: %s", name, listing)
		}
	}
	for name, expected := range map[string]string{
		"network-config": "name: eth0\n    subnets:\n      - type: dhcp",
	} {
		data, err := os.ReadFile(filepath.Join(lab.cfg.Root, "runtime", "cidata", name))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), expected) {
			t.Fatalf("NoCloud %s missing %q: %s", name, expected, data)
		}
	}
}

func TestQemuArgumentsUseOnePersistentGuestAndLoopbackControlPorts(t *testing.T) {
	lab := testLab(t)
	args := strings.Join(lab.qemuArguments(
		"/firmware/code.fd",
		"/lab/vars.fd",
		"/lab/vm-lab.qcow2",
		"/lab/runtime/cidata.iso",
	), " ")
	for _, expected := range []string{
		"virt,accel=tcg",
		"-smp 2",
		"-m 1024",
		"-boot order=c,menu=off",
		"hostfwd=tcp:127.0.0.1:2222-:22",
		"hostfwd=tcp:127.0.0.1:2376-:2375",
		"mount_tag=termuxhome",
		"security_model=none",
		"ds=nocloud",
		"file=/lab/runtime/cidata.iso",
		"virtio-blk-pci,drive=labdisk,bootindex=1",
		"drive=cidata",
		"virtio-blk-pci,drive=cidata,bootindex=2",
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
