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
)

// Full CLI flow on this machine with a locally built image (no network).
func TestUpPsDownOffline(t *testing.T) {
	// CI runs on Linux, but this integration case validates the Android
	// invocation, which disables PRoot's seccomp accelerator.
	t.Setenv("PROOT_NO_SECCOMP", "1")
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
	cache := filepath.Join(data, "images", safeCacheKey("test/bb:1", "linux/arm64")+".json")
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
    command: ["/bin/busybox","sh","-c","echo started; echo $FROM_IMAGE-$MINE > /data/out; while true; do sleep 1; done"]
    environment: {MINE: ok}
`), 0o644)

	bin := filepath.Join(tmp, "tc")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	args := func(c string) []string {
		return []string{c, "-f", yml, "-p", "t", "--data", data}
	}
	out, _ := exec.Command(bin, args("check")...).CombinedOutput()
	if !strings.Contains(string(out), "CONFIG-ONLY") || !strings.Contains(string(out), "NATIVE") {
		t.Fatalf("check output: %s", out)
	}
	vmYml := filepath.Join(tmp, "vm.yml")
	if err := os.WriteFile(vmYml, []byte("services:\n  vm:\n    image: test/bb:1\n    privileged: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	vmCheck, _ := exec.Command(bin, "check", "-f", vmYml, "-p", "vm", "--data", data).CombinedOutput()
	if !strings.Contains(string(vmCheck), "VM-LAB") {
		t.Fatalf("kernel-dependent service must be routed to VM Lab: %s", vmCheck)
	}
	// docker-style invocation: global flags BEFORE the subcommand
	rendered, err := exec.Command(bin, "--project-name", "t", "--file", yml, "config").CombinedOutput()
	if err != nil || !strings.Contains(string(rendered), "image: test/bb:1") {
		t.Fatalf("config yaml: %v %s", err, rendered)
	}
	renderedJSON, err := exec.Command(bin, "-f", yml, "config", "--format", "json").CombinedOutput()
	if err != nil {
		t.Fatalf("config json: %v %s", err, renderedJSON)
	}
	var renderedConfig map[string]any
	if err := json.Unmarshal(renderedJSON, &renderedConfig); err != nil {
		t.Fatalf("config --format json returned invalid JSON: %v (%s)", err, renderedJSON)
	}
	if err := exec.Command(bin, args("pull")...).Run(); err != nil {
		t.Fatalf("pull should reuse the verified local OCI image: %v", err)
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
		serviceLog, _ := os.ReadFile(filepath.Join(data, "projects", "t", "logs", "app.log"))
		state, _ := os.ReadFile(filepath.Join(data, "projects", "t", "state.json"))
		t.Fatalf("service did not write volume; output:\n%s\nservice log:\n%s\nstate:\n%s", readOut(), serviceLog, state)
	}
	time.Sleep(2500 * time.Millisecond) // let state.json refresh
	ps, _ := exec.Command(bin, args("ps")...).CombinedOutput()
	if !strings.Contains(string(ps), "app") || !strings.Contains(string(ps), "running") {
		t.Fatalf("ps: %s", ps)
	}
	logs, err := exec.Command(bin, args("logs")...).CombinedOutput()
	if err != nil || !strings.Contains(string(logs), "started") {
		t.Fatalf("logs: %v %s", err, logs)
	}
	if out, err := exec.Command(bin, "rm", "--force", "--stop", "-f", yml, "-p", "t", "--data", data).CombinedOutput(); err != nil {
		t.Fatalf("rm --force --stop: %v %s", err, out)
	}
	_ = up.Wait()
}
