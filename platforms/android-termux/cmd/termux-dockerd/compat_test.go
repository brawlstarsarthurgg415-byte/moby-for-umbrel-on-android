package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/v2/platforms/android-termux/images"
	"github.com/moby/moby/v2/platforms/android-termux/oci"
	"github.com/moby/moby/v2/platforms/android-termux/state"
)

func findDockerode() string {
	for _, c := range []string{os.Getenv("DOCKERODE_PATH"), "/tmp/dk/node_modules/dockerode"} {
		if c != "" {
			if _, err := os.Stat(filepath.Join(c, "package.json")); err == nil {
				return c
			}
		}
	}
	return ""
}

func pull(cfg string) oci.PullResult {
	return oci.PullResult{Config: oci.Descriptor{Digest: "sha256:" + cfg}, Manifest: oci.Descriptor{Digest: "sha256:m" + cfg},
		Layers: []oci.Descriptor{{Digest: "sha256:l" + cfg + "000000000000", Size: 10}}}
}

// The real client library Umbrel uses talks to our socket.
func TestRealDockerodeCompatibility(t *testing.T) {
	dp := findDockerode()
	if _, err := exec.LookPath("node"); err != nil || dp == "" {
		t.Skip("needs node and dockerode (npm i dockerode in /tmp/dk or DOCKERODE_PATH)")
	}
	data := t.TempDir()
	st, _ := images.Open(data, "linux/arm64")
	_ = st.Add("busybox:1.36", pull("aaaa1111aaaa1111"))
	_ = st.Add("getumbrel/web:2", pull("bbbb2222bbbb2222"))
	_ = st.Add("spare:1", pull("dddd4444dddd4444"))
	lbl := func(s string) map[string]string {
		return map[string]string{"com.docker.compose.project": "app", "com.docker.compose.service": s}
	}
	_ = state.Write(data, "app", []state.Container{
		{ID: state.ContainerID("app", "web"), Name: "app_web_1", Project: "app", Service: "web", ImageRef: "busybox:1.36",
			ImageID: "sha256:aaaa1111aaaa1111", Status: "running", Labels: lbl("web")},
		{ID: state.ContainerID("app", "db"), Name: "app_db_1", Project: "app", Service: "db", ImageRef: "getumbrel/web:2",
			ImageID: "sha256:bbbb2222bbbb2222", Status: "exited", Labels: lbl("db")},
	})
	_ = os.WriteFile(filepath.Join(state.ProjectDir(data, "app"), "engine.pid"), []byte(strconv.Itoa(os.Getpid())), 0o644)

	sock := filepath.Join(os.TempDir(), "tme-compat-"+strconv.Itoa(os.Getpid())+".sock")
	ctx, cancel := context.WithCancel(context.Background())
	ready, done := make(chan struct{}), make(chan error, 1)
	go func() { done <- serve(ctx, data, sock, "", "linux/arm64", ready) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatal(err)
	}
	defer func() { cancel(); <-done }()
	if fi, err := os.Stat(sock); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket must exist with mode 0600: %v %v", fi, err)
	}

	cmd := exec.Command("node", "testdata/compat.js")
	cmd.Env = append(os.Environ(), "DOCKER_HOST=unix://"+sock, "DOCKERODE_PATH="+dp)
	var out []byte
	var err error
	finished := make(chan struct{})
	go func() { out, err = cmd.CombinedOutput(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(60 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("dockerode client hung")
	}
	if err != nil {
		t.Fatalf("dockerode failed: %v\n%s", err, out)
	}
	var r struct {
		Ping, IP, ImageID, PullFail, FilteredID, FilteredImageID string
		Missing, RemoveInUse, AfterRemove                        any
		Running, Running2                                        any
		RunningNames                                             []string `json:"running"`
		Images                                                   []struct {
			ID   string
			Tags []string
		}
		PullPresent struct{ Layers int }
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if e := json.Unmarshal([]byte(lines[len(lines)-1]), &r); e != nil {
		t.Fatalf("bad output: %s", out)
	}
	check := func(name string, got, want any) {
		if got != want {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	check("ping", r.Ping, "OK")
	check("running containers", strings.Join(r.RunningNames, ","), "/app_web_1")
	check("label filter id", r.FilteredID, state.ContainerID("app", "web"))
	check("label filter image id", r.FilteredImageID, "sha256:aaaa1111aaaa1111")
	check("IP umbrel reads", r.IP, "127.0.0.1")
	check("getImage.inspect id", r.ImageID, "sha256:aaaa1111aaaa1111")
	check("missing image statusCode (Umbrel's isMissingImage)", r.Missing, float64(404))
	check("remove image in use", r.RemoveInUse, float64(409))
	check("after removing unused image", r.AfterRemove, float64(404))
	check("pull of present image: layer events", r.PullPresent.Layers, 0)
	if !strings.HasPrefix(r.PullFail, "pull error") {
		t.Errorf("a failed pull must make docker.pull() fail (Umbrel rejects on it), got %q", r.PullFail)
	}
	if len(r.Images) != 3 {
		t.Errorf("listImages(all) = %+v", r.Images)
	}
}
