// Package state is the small file contract between termux-compose (writer) and
// the Docker-compatible API (reader): which "containers" exist and how they run.
package state

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type Container struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	Project  string            `json:"project"`
	Service  string            `json:"service"`
	ImageRef string            `json:"imageRef"` // as requested, normalized
	ImageID  string            `json:"imageId"`
	Labels   map[string]string `json:"labels"`
	Created  int64             `json:"created"`
	Status   string            `json:"status"` // running | exited
	Pid      int               `json:"pid"`
	ExitCode int               `json:"exitCode"`
}

// ContainerID is a stable 64-hex ID, like Docker's full container ID.
func ContainerID(project, service string) string {
	h := sha256.Sum256([]byte(project + "/" + service))
	return hex.EncodeToString(h[:])
}

func ProjectDir(data, project string) string { return filepath.Join(data, "projects", project) }

// Write replaces the project's container list atomically.
func Write(data, project string, cs []Container) error {
	dir := ProjectDir(data, project)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, _ := json.Marshal(cs)
	tmp := filepath.Join(dir, "containers.json.tmp")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "containers.json"))
}

// Remove forgets the project's containers (what `compose down` does).
func Remove(data, project string) {
	_ = os.Remove(filepath.Join(ProjectDir(data, project), "containers.json"))
}

// Alive reports whether pid is a running process (a zombie counts as gone).
func Alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		p, perr := os.FindProcess(pid)
		return perr == nil && p.Signal(nil) == nil
	}
	if i := strings.LastIndexByte(string(b), ')'); i >= 0 && i+2 < len(b) {
		return b[i+2] != 'Z'
	}
	return true
}

// ReadAll returns every project's containers. If a project's supervisor
// (engine.pid) is not alive, its containers are reported as exited.
func ReadAll(data string) ([]Container, error) {
	files, _ := filepath.Glob(filepath.Join(data, "projects", "*", "containers.json"))
	var out []Container
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var cs []Container
		if json.Unmarshal(b, &cs) != nil {
			continue
		}
		pidb, _ := os.ReadFile(filepath.Join(filepath.Dir(f), "engine.pid"))
		pid, _ := strconv.Atoi(strings.TrimSpace(string(pidb)))
		alive := Alive(pid)
		for i := range cs {
			if !alive && cs[i].Status == "running" {
				cs[i].Status, cs[i].Pid = "exited", 0
			}
		}
		out = append(out, cs...)
	}
	return out, nil
}
