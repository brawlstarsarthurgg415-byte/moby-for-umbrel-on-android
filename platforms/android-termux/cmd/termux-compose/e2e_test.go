package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/v2/platforms/android-termux/oci"
	"github.com/moby/moby/v2/platforms/android-termux/state"
)

// Full CLI flow on this machine with a locally built image (no network).
func TestUpPsDownOffline(t *testing.T) {
	bb, err := os.ReadFile("/usr/bin/busybox")
	if _, e := exec.LookPath("proot"); err != nil || e != nil {
		t.Skip("needs proot and /usr/bin/busybox")
	}
	tmp := t.TempDir()
	data := filepath.Join(tmp, "data")
	l, _ := oci.OpenLayout(filepath.Join(data, "oci"))
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "bin/busybox", Mode: 0o755, Size: int64(len(bb)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(bb)
	tw.Close()
	gz.Close()
	layer, _ := l.PutBlob(&buf, "")
	cfg, _ := l.PutBlob(strings.NewReader(`{"config":{"Env":["FROM_IMAGE=yes"]}}`), "")
	res, _ := json.Marshal(oci.PullResult{Reference: "test/bb:1", Config: cfg, Layers: []oci.Descriptor{layer}})
	cache := filepath.Join(data, "images", "test_bb_1.json")
	_ = os.MkdirAll(filepath.Dir(cache), 0o755)
	_ = os.WriteFile(cache, res, 0o644)

	yml := filepath.Join(tmp, "c.yml")
	_ = os.WriteFile(yml, []byte(`
services:
  app_proxy:
    environment: {A: b}
  app:
    image: test/bb:1
    restart: on-failure
    volumes: ["d:/data"]
    command: ["/bin/busybox","sh","-c","cat /etc/hosts > /data/hosts; echo $FROM_IMAGE-$MINE > /data/out; while true; do sleep 1; done"]
    environment: {MINE: ok}
`), 0o644)

	bin := filepath.Join(tmp, "tc")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	args := func(c string) []string {
		return []string{c, "-f", yml, "-p", "t", "--data", data}
	}
	// a privileged service cannot run: the whole startup is cancelled (fail closed), nothing half-starts
	bad := filepath.Join(tmp, "bad.yml")
	_ = os.WriteFile(bad, []byte("services:\n  ok:\n    image: test/bb:1\n    command: [\"/bin/busybox\",\"sleep\",\"30\"]\n  vm:\n    image: test/bb:1\n    privileged: true\n"), 0o644)
	cancelled, cerr := exec.Command(bin, "up", "-f", bad, "-p", "bad", "--data", data).CombinedOutput()
	if cerr == nil || !strings.Contains(string(cancelled), "startup cancelled") || !strings.Contains(string(cancelled), "BLOCK vm") {
		t.Fatalf("unsupported service must cancel the whole startup: %v\n%s", cerr, cancelled)
	}
	if left, _ := state.ReadAll(data); len(left) != 0 {
		t.Fatalf("nothing may be registered when startup is cancelled: %+v", left)
	}
	out, _ := exec.Command(bin, args("check")...).CombinedOutput()
	if !strings.Contains(string(out), "CONFIG-ONLY") {
		t.Fatalf("check output: %s", out)
	}
	// docker-style invocation: global flags BEFORE the subcommand
	rendered, err := exec.Command(bin, "--project-name", "t", "--file", yml, "config").CombinedOutput()
	if err != nil || !strings.Contains(string(rendered), "image: test/bb:1") {
		t.Fatalf("config yaml: %v %s", err, rendered)
	}
	imgs, _ := exec.Command(bin, "-f", yml, "config", "--images").CombinedOutput()
	if !strings.Contains(string(imgs), "test/bb:1") {
		t.Fatalf("config --images: %s", imgs)
	}
	up := exec.Command(bin, args("up")...)
	outFile, _ := os.Create(filepath.Join(tmp, "up.out"))
	defer outFile.Close()
	up.Stdout, up.Stderr = outFile, outFile
	readOut := func() string { b, _ := os.ReadFile(outFile.Name()); return string(b) }
	if err := up.Start(); err != nil {
		t.Fatal(err)
	}
	vol := filepath.Join(data, "projects", "t", "volumes", "d", "out")
	ok := false
	for i := 0; i < 100 && !ok; i++ {
		b, _ := os.ReadFile(vol)
		ok = string(b) == "yes-ok\n"
		time.Sleep(100 * time.Millisecond)
	}
	if !ok {
		_ = up.Process.Kill()
		t.Fatalf("service did not write volume; output:\n%s", readOut())
	}
	time.Sleep(2500 * time.Millisecond) // let state.json refresh
	if hb, _ := os.ReadFile(filepath.Join(data, "projects", "t", "volumes", "d", "hosts")); !strings.Contains(string(hb), "app") || !strings.Contains(string(hb), "t_app_1") {
		t.Fatalf("service must see sibling names in /etc/hosts, got: %q", hb)
	}
	conts, _ := state.ReadAll(data)
	if len(conts) != 1 || conts[0].Name != "t_app_1" || conts[0].Status != "running" ||
		conts[0].Labels["com.docker.compose.project"] != "t" || conts[0].Labels["com.docker.compose.service"] != "app" ||
		!strings.HasPrefix(conts[0].ImageID, "sha256:") {
		t.Fatalf("containers.json: %+v", conts)
	}
	ps, _ := exec.Command(bin, args("ps")...).CombinedOutput()
	if !strings.Contains(string(ps), "app") || !strings.Contains(string(ps), "running") {
		t.Fatalf("ps: %s", ps)
	}
	if out, err := exec.Command(bin, args("down")...).CombinedOutput(); err != nil {
		t.Fatalf("down: %v %s", err, out)
	}
	_ = up.Wait()
	if left, _ := state.ReadAll(data); len(left) != 0 {
		t.Fatalf("down must remove the containers, still listed: %+v", left)
	}
}
