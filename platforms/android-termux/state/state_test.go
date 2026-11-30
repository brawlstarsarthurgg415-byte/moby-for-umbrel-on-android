package state

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestRoundTripAndLiveness(t *testing.T) {
	d := t.TempDir()
	cs := []Container{{ID: ContainerID("p", "web"), Name: "p_web_1", Project: "p", Service: "web", Status: "running", Pid: 99}}
	if err := Write(d, "p", cs); err != nil {
		t.Fatal(err)
	}
	// no engine.pid: supervisor is gone, so "running" must not be reported
	got, _ := ReadAll(d)
	if len(got) != 1 || got[0].Status != "exited" || got[0].Pid != 0 {
		t.Fatalf("dead supervisor must show exited: %+v", got)
	}
	// with a live supervisor (this very test process) it stays running
	_ = os.WriteFile(filepath.Join(ProjectDir(d, "p"), "engine.pid"), []byte(strconv.Itoa(os.Getpid())), 0o644)
	got, _ = ReadAll(d)
	if got[0].Status != "running" {
		t.Fatalf("live supervisor must keep running: %+v", got)
	}
	Remove(d, "p")
	if got, _ = ReadAll(d); len(got) != 0 {
		t.Fatalf("removed project still listed: %+v", got)
	}
}

func TestContainerIDStable(t *testing.T) {
	a, b := ContainerID("p", "s"), ContainerID("p", "s")
	if a != b || len(a) != 64 || a == ContainerID("p", "t") {
		t.Fatal("id must be stable, 64 hex, and unique per service")
	}
}
