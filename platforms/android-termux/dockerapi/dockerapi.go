// Package dockerapi answers the small part of the Docker Engine HTTP API that
// Umbrel (dockerode) uses: ping, info, listing/inspecting containers,
// listing/inspecting/removing images and pulling images. Everything else
// returns 501 with a clear message. Container lifecycle is NOT done here:
// Umbrel starts and stops apps through `docker compose` (termux-compose).
package dockerapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/moby/moby/v2/platforms/android-termux/images"
	"github.com/moby/moby/v2/platforms/android-termux/state"
)

const (
	APIVersion = "1.43"
	Version    = "0.1-termux"
	// MainNetwork is the network name Umbrel looks up when it asks for a container IP.
	MainNetwork = "umbrel_main_network"
)

// PullFunc fetches an image. existed=true means it was already present.
type PullFunc func(ctx context.Context, ref string) (e images.Entry, existed bool, err error)

type Server struct {
	Data  string
	Store *images.Store
	Pull  PullFunc // optional: tests inject a fake
}

var verPrefix = regexp.MustCompile(`^/v[0-9]+\.[0-9]+`)
var notFoundRe = regexp.MustCompile(`(?i)(404|not found|unknown|denied|unauthorized)`)

func (s *Server) Handler() http.Handler { return http.HandlerFunc(s.serve) }

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Api-Version", APIVersion)
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func msg(w http.ResponseWriter, code int, m string) {
	writeJSON(w, code, map[string]string{"message": m})
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	path := verPrefix.ReplaceAllString(r.URL.Path, "")
	switch {
	case path == "/_ping" && (r.Method == "GET" || r.Method == "HEAD"):
		w.Header().Set("Api-Version", APIVersion)
		w.Header().Set("OSType", "linux")
		w.Header().Set("Docker-Experimental", "false")
		w.Header().Set("Content-Type", "text/plain")
		if r.Method == "GET" {
			_, _ = w.Write([]byte("OK"))
		}
	case path == "/version" && r.Method == "GET":
		writeJSON(w, 200, map[string]any{"Version": Version, "ApiVersion": APIVersion, "MinAPIVersion": "1.24",
			"Os": "linux", "Arch": goarch(), "KernelVersion": "android-termux (PRoot, no container isolation)"})
	case path == "/info" && r.Method == "GET":
		s.info(w)
	case path == "/containers/json" && r.Method == "GET":
		s.listContainers(w, r)
	case strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/json") && r.Method == "GET":
		s.inspectContainer(w, strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/json"))
	case path == "/images/json" && r.Method == "GET":
		s.listImages(w)
	case path == "/images/create" && r.Method == "POST":
		s.pull(w, r)
	case strings.HasPrefix(path, "/images/") && strings.HasSuffix(path, "/json") && r.Method == "GET":
		s.inspectImage(w, strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/json"))
	case strings.HasPrefix(path, "/images/") && r.Method == "DELETE":
		s.removeImage(w, strings.TrimPrefix(path, "/images/"))
	default:
		msg(w, 501, fmt.Sprintf("not supported by termux-dockerd: %s %s", r.Method, path))
	}
}

func goarch() string {
	if runtime.GOARCH == "arm64" {
		return "arm64"
	}
	return runtime.GOARCH
}

func (s *Server) info(w http.ResponseWriter) {
	cs, _ := state.ReadAll(s.Data)
	running := 0
	for _, c := range cs {
		if c.Status == "running" {
			running++
		}
	}
	host, _ := os.Hostname()
	imgs, _ := s.Store.Entries()
	writeJSON(w, 200, map[string]any{
		"ID": "termux-engine", "Containers": len(cs), "ContainersRunning": running,
		"ContainersStopped": len(cs) - running, "Images": len(imgs), "Driver": "proot",
		"ServerVersion": Version, "OperatingSystem": "Android (Termux)", "OSType": "linux",
		"Architecture": "aarch64", "NCPU": runtime.NumCPU(), "Name": host,
		"Warnings": []string{"Containers run through PRoot: no namespaces, cgroups or network isolation."},
	})
}

// ---------------------------------------------------------------- containers

func (s *Server) listContainers(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	all := q.Get("all") == "1" || q.Get("all") == "true"
	var f map[string][]string
	if raw := q.Get("filters"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &f); err != nil {
			msg(w, 400, "invalid filters: "+err.Error())
			return
		}
	}
	cs, _ := state.ReadAll(s.Data)
	out := []map[string]any{}
	for _, c := range cs {
		if !all && c.Status != "running" || !matches(c, f) {
			continue
		}
		out = append(out, map[string]any{
			"Id": c.ID, "Names": []string{"/" + c.Name}, "Image": images.DisplayName(c.ImageRef),
			"ImageID": c.ImageID, "Command": "", "Created": c.Created, "Ports": []any{},
			"Labels": c.Labels, "State": c.Status, "Status": statusText(c),
			"HostConfig":      map[string]string{"NetworkMode": MainNetwork},
			"NetworkSettings": map[string]any{"Networks": networks()},
			"Mounts":          []any{},
		})
	}
	writeJSON(w, 200, out)
}

func networks() map[string]any {
	// PRoot shares the phone network: every "container" is reachable on loopback.
	return map[string]any{MainNetwork: map[string]any{"IPAddress": "127.0.0.1", "Gateway": "", "NetworkID": MainNetwork}}
}

func statusText(c state.Container) string {
	if c.Status == "running" {
		return "Up"
	}
	return fmt.Sprintf("Exited (%d)", c.ExitCode)
}

func matches(c state.Container, f map[string][]string) bool {
	for key, vals := range f {
		for _, v := range vals {
			ok := false
			switch key {
			case "label":
				k, val, has := strings.Cut(v, "=")
				got, present := c.Labels[k]
				ok = present && (!has || got == val)
			case "name":
				ok = strings.Contains(c.Name, strings.TrimPrefix(v, "/"))
			case "status":
				ok = c.Status == v
			case "id":
				ok = strings.HasPrefix(c.ID, v)
			default:
				ok = true // unknown filter keys do not exclude
			}
			if !ok {
				return false
			}
		}
	}
	return true
}

func (s *Server) findContainer(ref string) (state.Container, bool) {
	ref = strings.TrimPrefix(ref, "/")
	cs, _ := state.ReadAll(s.Data)
	for _, c := range cs {
		if c.Name == ref || c.ID == ref || (len(ref) >= 4 && strings.HasPrefix(c.ID, ref)) {
			return c, true
		}
	}
	return state.Container{}, false
}

func (s *Server) inspectContainer(w http.ResponseWriter, ref string) {
	c, ok := s.findContainer(ref)
	if !ok {
		msg(w, 404, "No such container: "+ref)
		return
	}
	running := c.Status == "running"
	writeJSON(w, 200, map[string]any{
		"Id": c.ID, "Name": "/" + c.Name, "Created": time.Unix(c.Created, 0).UTC().Format(time.RFC3339Nano),
		"Image": c.ImageID,
		"State": map[string]any{"Status": c.Status, "Running": running, "Pid": c.Pid, "ExitCode": c.ExitCode},
		"Config": map[string]any{"Image": images.DisplayName(c.ImageRef), "Labels": c.Labels,
			"Hostname": c.Service},
		"HostConfig":      map[string]string{"NetworkMode": MainNetwork},
		"NetworkSettings": map[string]any{"Networks": networks()},
	})
}

// -------------------------------------------------------------------- images

func repoName(ref string) string { // "busybox:1.36" -> "busybox", "a/b@sha256:x" -> "a/b"
	d := images.DisplayName(ref)
	if i := strings.Index(d, "@"); i >= 0 {
		return d[:i]
	}
	last := d[strings.LastIndex(d, "/")+1:]
	if i := strings.Index(last, ":"); i >= 0 {
		return d[:len(d)-len(last)+i]
	}
	return d
}

func tags(es []images.Entry) (repoTags, repoDigests []string) {
	repoTags, repoDigests = []string{}, []string{}
	for _, e := range es {
		if !strings.Contains(e.Ref, "@") {
			repoTags = append(repoTags, images.DisplayName(e.Ref))
		}
		repoDigests = append(repoDigests, repoName(e.Ref)+"@"+e.ManifestDigest())
	}
	return
}

func size(e images.Entry) int64 {
	var n int64
	for _, l := range e.Result.Layers {
		n += l.Size
	}
	return n
}

func (s *Server) listImages(w http.ResponseWriter) {
	all, _ := s.Store.Entries()
	groups := map[string][]images.Entry{}
	var order []string
	for _, e := range all {
		if _, ok := groups[e.ID()]; !ok {
			order = append(order, e.ID())
		}
		groups[e.ID()] = append(groups[e.ID()], e)
	}
	out := []map[string]any{}
	for _, id := range order {
		es := groups[id]
		rt, rd := tags(es)
		out = append(out, map[string]any{"Id": id, "ParentId": "", "RepoTags": rt, "RepoDigests": rd,
			"Created": 0, "Size": size(es[0]), "VirtualSize": size(es[0]), "SharedSize": -1,
			"Labels": nil, "Containers": -1})
	}
	writeJSON(w, 200, out)
}

func (s *Server) inspectImage(w http.ResponseWriter, name string) {
	e, ok := s.Store.Lookup(name)
	if !ok {
		msg(w, 404, "No such image: "+name)
		return
	}
	var same []images.Entry
	all, _ := s.Store.Entries()
	for _, x := range all {
		if x.ID() == e.ID() {
			same = append(same, x)
		}
	}
	rt, rd := tags(same)
	layers := []string{}
	for _, l := range e.Result.Layers {
		layers = append(layers, l.Digest)
	}
	writeJSON(w, 200, map[string]any{"Id": e.ID(), "RepoTags": rt, "RepoDigests": rd, "Created": "1970-01-01T00:00:00Z",
		"Architecture": "arm64", "Os": "linux", "Size": size(e), "VirtualSize": size(e),
		"RootFS": map[string]any{"Type": "layers", "Layers": layers}})
}

func (s *Server) removeImage(w http.ResponseWriter, name string) {
	e, ok := s.Store.Lookup(name)
	if !ok {
		msg(w, 404, "No such image: "+name)
		return
	}
	cs, _ := state.ReadAll(s.Data)
	for _, c := range cs {
		if c.ImageID == e.ID() {
			msg(w, 409, fmt.Sprintf("conflict: unable to delete %s - container %s is using its referenced image", name, c.ID[:12]))
			return
		}
	}
	all, _ := s.Store.Entries()
	var same []images.Entry
	for _, x := range all {
		if x.ID() == e.ID() {
			same = append(same, x)
		}
	}
	// Removing by ID while several names point at the image needs force (like Docker).
	byRef := e.Ref == images.Normalize(name) || images.DisplayName(e.Ref) == images.DisplayName(images.Normalize(name))
	if !byRef && len(same) > 1 {
		msg(w, 409, "conflict: unable to delete "+name+" (must be forced) - image is referenced in multiple repositories")
		return
	}
	if err := s.Store.Remove(e.Ref); err != nil {
		msg(w, 500, err.Error())
		return
	}
	res := []map[string]string{{"Untagged": images.DisplayName(e.Ref)}}
	if len(same) == 1 {
		res = append(res, map[string]string{"Deleted": e.ID()})
	}
	writeJSON(w, 200, res)
}

func (s *Server) pull(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ref := q.Get("fromImage")
	if ref == "" {
		msg(w, 400, "fromImage is required")
		return
	}
	if tag := q.Get("tag"); tag != "" && !strings.Contains(ref, "@") {
		if strings.HasPrefix(tag, "sha256:") {
			ref += "@" + tag
		} else {
			ref += ":" + tag
		}
	}
	pull := s.Pull
	if pull == nil {
		pull = func(ctx context.Context, ref string) (images.Entry, bool, error) {
			if e, ok := s.Store.Lookup(ref); ok {
				return e, true, nil
			}
			e, err := s.Store.Ensure(ctx, ref, true)
			return e, false, err
		}
	}
	// Like the real daemon: a failure before any download (not found, denied,
	// no network) is an HTTP error. docker-modem's followProgress does NOT
	// reject on {"error":...} lines inside a 200 stream, so Umbrel would think
	// a failed pull worked.
	e, existed, err := pull(r.Context(), ref)
	if err != nil {
		code := 500
		if notFoundRe.MatchString(err.Error()) {
			code = 404
		}
		msg(w, code, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fl, _ := w.(http.Flusher)
	emit := func(v any) {
		_ = json.NewEncoder(w).Encode(v)
		if fl != nil {
			fl.Flush()
		}
	}
	emit(map[string]string{"status": "Pulling from " + repoName(ref), "id": images.Normalize(ref)})
	if !existed { // events Umbrel uses for its progress bar; sent after the fact (no live byte counts)
		for _, l := range e.Result.Layers {
			id := strings.TrimPrefix(l.Digest, "sha256:")[:12]
			d := map[string]int64{"current": l.Size, "total": l.Size}
			emit(map[string]any{"status": "Pulling fs layer", "id": id})
			emit(map[string]any{"status": "Downloading", "id": id, "progressDetail": d})
			emit(map[string]any{"status": "Extracting", "id": id, "progressDetail": d})
			emit(map[string]any{"status": "Pull complete", "id": id})
		}
	}
	emit(map[string]string{"status": "Digest: " + e.ManifestDigest()})
	if existed {
		emit(map[string]string{"status": "Status: Image is up to date for " + images.DisplayName(e.Ref)})
	} else {
		emit(map[string]string{"status": "Status: Downloaded newer image for " + images.DisplayName(e.Ref)})
	}
}
