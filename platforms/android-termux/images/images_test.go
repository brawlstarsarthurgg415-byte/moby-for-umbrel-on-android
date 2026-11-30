package images

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moby/moby/v2/platforms/android-termux/oci"
)

func res(cfg string) oci.PullResult {
	return oci.PullResult{
		Config:   oci.Descriptor{Digest: "sha256:" + cfg},
		Manifest: oci.Descriptor{Digest: "sha256:m" + cfg},
		Layers:   []oci.Descriptor{{Digest: "sha256:l" + cfg}},
	}
}

func TestNormalizeAndDisplay(t *testing.T) {
	for in, want := range map[string]string{
		"busybox": "busybox:latest", "busybox:1.36": "busybox:1.36",
		"localhost:5000/x": "localhost:5000/x:latest", "a/b@sha256:ab": "a/b@sha256:ab",
	} {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q)=%q want %q", in, got, want)
		}
	}
	if DisplayName("docker.io/library/busybox:1") != "busybox:1" || DisplayName("docker.io/u/i:2") != "u/i:2" {
		t.Fatal("DisplayName")
	}
}

func TestAddLookupRemove(t *testing.T) {
	d := t.TempDir()
	s, err := Open(d, "linux/arm64")
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Add("busybox:1.36", res("aaaa1111"))
	_ = s.Add("getumbrel/app:2", res("bbbb2222"))
	all, _ := s.Entries()
	if len(all) != 2 {
		t.Fatalf("entries: %+v", all)
	}
	for _, name := range []string{"busybox:1.36", "docker.io/library/busybox:1.36", "aaaa", "sha256:aaaa1111"} {
		if e, ok := s.Lookup(name); !ok || e.Ref != "busybox:1.36" {
			t.Errorf("lookup %q -> %v %v", name, e.Ref, ok)
		}
	}
	if _, ok := s.Lookup("nope"); ok {
		t.Fatal("unexpected hit")
	}
	_ = os.MkdirAll(s.RootfsDir("busybox:1.36"), 0o755)
	if err := s.Remove("aaaa"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.RootfsDir("busybox:1.36")); err == nil {
		t.Fatal("rootfs must be removed with the image")
	}
	if _, ok := s.Lookup("busybox:1.36"); ok {
		t.Fatal("image still listed")
	}
	if err := s.Remove("aaaa"); err != os.ErrNotExist {
		t.Fatalf("second remove: %v", err)
	}
}

func TestLegacyCacheFormat(t *testing.T) {
	d := t.TempDir()
	s, _ := Open(d, "linux/arm64")
	_ = os.MkdirAll(filepath.Join(d, "images"), 0o755)
	r := res("cccc3333")
	r.Reference = "docker.io/library/old:1"
	b := strings.NewReplacer("\n", "").Replace(mustJSON(r))
	_ = os.WriteFile(filepath.Join(d, "images", "old_1.json"), []byte(b), 0o644)
	if e, ok := s.Lookup("cccc"); !ok || e.Ref != "docker.io/library/old:1" {
		t.Fatalf("legacy entry not read: %+v %v", e, ok)
	}
}

func TestBadPlatform(t *testing.T) {
	if _, err := Open(t.TempDir(), "arm64"); err == nil {
		t.Fatal("platform without OS must fail")
	}
}

func mustJSON(v any) string {
	b, _ := jsonMarshal(v)
	return string(b)
}
