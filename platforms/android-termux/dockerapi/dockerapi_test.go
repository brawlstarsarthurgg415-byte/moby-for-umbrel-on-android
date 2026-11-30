package dockerapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/moby/moby/v2/platforms/android-termux/images"
	"github.com/moby/moby/v2/platforms/android-termux/oci"
	"github.com/moby/moby/v2/platforms/android-termux/state"
)

func pr(cfg string, layers ...int64) oci.PullResult {
	r := oci.PullResult{Config: oci.Descriptor{Digest: "sha256:" + cfg}, Manifest: oci.Descriptor{Digest: "sha256:m" + cfg}}
	for i, n := range layers {
		r.Layers = append(r.Layers, oci.Descriptor{Digest: "sha256:layer" + cfg + strconv.Itoa(i) + "000000", Size: n})
	}
	return r
}

type env struct {
	ts    *httptest.Server
	data  string
	store *images.Store
	srv   *Server
}

func setup(t *testing.T) *env {
	d := t.TempDir()
	st, err := images.Open(d, "linux/arm64")
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Add("busybox:1.36", pr("aaaa1111aaaa1111", 10, 20))
	_ = st.Add("getumbrel/web:2", pr("bbbb2222bbbb2222", 5))
	_ = st.Add("getumbrel/web:latest", pr("bbbb2222bbbb2222", 5)) // same image, two names
	cs := []state.Container{
		{ID: state.ContainerID("app", "web"), Name: "app_web_1", Project: "app", Service: "web", ImageRef: "busybox:1.36",
			ImageID: "sha256:aaaa1111aaaa1111", Status: "running", Pid: 7, Created: 1700000000,
			Labels: map[string]string{"com.docker.compose.project": "app", "com.docker.compose.service": "web"}},
		{ID: state.ContainerID("app", "db"), Name: "app_db_1", Project: "app", Service: "db", ImageRef: "getumbrel/web:2",
			ImageID: "sha256:bbbb2222bbbb2222", Status: "exited", ExitCode: 3,
			Labels: map[string]string{"com.docker.compose.project": "app", "com.docker.compose.service": "db"}},
	}
	if err := state.Write(d, "app", cs); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(state.ProjectDir(d, "app"), "engine.pid"), []byte(strconv.Itoa(os.Getpid())), 0o644)
	srv := &Server{Data: d, Store: st}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &env{ts: ts, data: d, store: st, srv: srv}
}

func (e *env) do(t *testing.T, method, path string, out any) int {
	t.Helper()
	req, _ := http.NewRequest(method, e.ts.URL+path, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("%s %s: bad json %q", method, path, b)
		}
	}
	return resp.StatusCode
}

func TestPingVersionInfo(t *testing.T) {
	e := setup(t)
	resp, _ := http.Get(e.ts.URL + "/_ping")
	b, _ := io.ReadAll(resp.Body)
	if string(b) != "OK" || resp.Header.Get("Api-Version") == "" {
		t.Fatalf("ping: %q %v", b, resp.Header)
	}
	if code := e.do(t, "HEAD", "/_ping", nil); code != 200 {
		t.Fatal(code)
	}
	var v map[string]any
	e.do(t, "GET", "/v1.43/version", &v) // version prefix must be accepted
	if v["Arch"] == "" || v["Os"] != "linux" {
		t.Fatalf("%v", v)
	}
	var in map[string]any
	e.do(t, "GET", "/info", &in)
	if in["ContainersRunning"].(float64) != 1 || in["Containers"].(float64) != 2 || in["Architecture"] != "aarch64" {
		t.Fatalf("info: %v", in)
	}
}

func TestListContainersAndFilters(t *testing.T) {
	e := setup(t)
	var all []map[string]any
	e.do(t, "GET", "/containers/json", &all)
	if len(all) != 1 || all[0]["State"] != "running" {
		t.Fatalf("default list must hold only running: %v", all)
	}
	e.do(t, "GET", "/containers/json?all=1", &all)
	if len(all) != 2 {
		t.Fatalf("all=1: %v", all)
	}
	f := url.QueryEscape(`{"label":["com.docker.compose.project=app","com.docker.compose.service=db"]}`)
	e.do(t, "GET", "/containers/json?all=1&filters="+f, &all)
	if len(all) != 1 || all[0]["Names"].([]any)[0] != "/app_db_1" || all[0]["ImageID"] != "sha256:bbbb2222bbbb2222" {
		t.Fatalf("label filter: %v", all)
	}
	e.do(t, "GET", "/containers/json?all=1&filters="+url.QueryEscape(`{"label":["nope"]}`), &all)
	if len(all) != 0 {
		t.Fatalf("missing label must match nothing: %v", all)
	}
	if code := e.do(t, "GET", "/containers/json?filters=%7Bbroken", nil); code != 400 {
		t.Fatalf("bad filters: %d", code)
	}
}

func TestInspectContainerIPForUmbrel(t *testing.T) {
	e := setup(t)
	var c map[string]any
	for _, ref := range []string{"app_web_1", url.PathEscape("app_web_1"), state.ContainerID("app", "web"), state.ContainerID("app", "web")[:12]} {
		if code := e.do(t, "GET", "/containers/"+ref+"/json", &c); code != 200 {
			t.Fatalf("inspect %q: %d", ref, code)
		}
		nets := c["NetworkSettings"].(map[string]any)["Networks"].(map[string]any)
		if nets["umbrel_main_network"].(map[string]any)["IPAddress"] != "127.0.0.1" {
			t.Fatalf("umbrel reads the IP from umbrel_main_network: %v", nets)
		}
	}
	if c["State"].(map[string]any)["Running"] != true {
		t.Fatal("Running")
	}
	var nf map[string]string
	if code := e.do(t, "GET", "/containers/ghost/json", &nf); code != 404 || !strings.Contains(nf["message"], "No such container") {
		t.Fatalf("%d %v", code, nf)
	}
}

func TestImagesListInspectRemove(t *testing.T) {
	e := setup(t)
	var l []map[string]any
	e.do(t, "GET", "/images/json?all=1", &l)
	if len(l) != 2 {
		t.Fatalf("same image under two names must be ONE entry: %v", l)
	}
	var web map[string]any
	for _, x := range l {
		if x["Id"] == "sha256:bbbb2222bbbb2222" {
			web = x
		}
	}
	if rt := web["RepoTags"].([]any); len(rt) != 2 {
		t.Fatalf("RepoTags: %v", rt)
	}
	var one map[string]any
	if code := e.do(t, "GET", "/images/getumbrel/web:2/json", &one); code != 200 || one["Id"] != "sha256:bbbb2222bbbb2222" {
		t.Fatalf("inspect with slash in name: %d %v", code, one)
	}
	var nf map[string]string
	if code := e.do(t, "GET", "/images/ghost:1/json", &nf); code != 404 {
		t.Fatalf("missing image must be 404 (Umbrel relies on it): %d", code)
	}
	// in use by a container: refuse
	var c map[string]string
	if code := e.do(t, "DELETE", "/images/busybox:1.36", &c); code != 409 {
		t.Fatalf("in-use image must be 409: %d %v", code, c)
	}
	// by ID while two names exist: refuse; by name: allowed, image stays
	if code := e.do(t, "DELETE", "/images/bbbb2222", nil); code != 409 {
		t.Fatalf("remove by ID with 2 names: %d", code)
	}
	state.Remove(e.data, "app") // no containers left
	var res []map[string]string
	if code := e.do(t, "DELETE", "/images/getumbrel/web:latest", &res); code != 200 || res[0]["Untagged"] != "getumbrel/web:latest" || len(res) != 1 {
		t.Fatalf("remove one name: %d %v", code, res)
	}
	if code := e.do(t, "DELETE", "/images/getumbrel/web:2", &res); code != 200 || res[len(res)-1]["Deleted"] != "sha256:bbbb2222bbbb2222" {
		t.Fatalf("remove last name deletes the image: %d %v", code, res)
	}
	if code := e.do(t, "DELETE", "/images/getumbrel/web:2", &nf); code != 404 {
		t.Fatalf("second remove: %d", code)
	}
}

func pullLines(t *testing.T, e *env, q string) []map[string]any {
	resp, err := http.Post(e.ts.URL+"/images/create?"+q, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out []map[string]any
	dec := json.NewDecoder(resp.Body)
	for dec.More() {
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

func TestPullStreamsLayerEventsUmbrelUnderstands(t *testing.T) {
	e := setup(t)
	var asked string
	e.srv.Pull = func(_ context.Context, ref string) (images.Entry, bool, error) {
		asked = ref
		return images.Entry{Ref: ref, Result: pr("cccc3333cccc3333", 100, 200)}, false, nil
	}
	lines := pullLines(t, e, "fromImage=nginx&tag=1.27")
	if asked != "nginx:1.27" {
		t.Fatalf("fromImage+tag must join: %q", asked)
	}
	counts := map[string]int{}
	for _, l := range lines {
		counts[l["status"].(string)]++
	}
	if counts["Pulling fs layer"] != 2 || counts["Downloading"] != 2 || counts["Extracting"] != 2 {
		t.Fatalf("layer events: %v", counts)
	}
	last := lines[len(lines)-1]["status"].(string)
	if !strings.HasPrefix(last, "Status: Downloaded newer image") {
		t.Fatalf("last line: %q", last)
	}
	d := lines[2]["progressDetail"].(map[string]any)
	if d["current"] != d["total"] || d["total"].(float64) != 100 {
		t.Fatalf("progressDetail: %v", d)
	}
}

func TestPullAlreadyPresentHasNoLayerEvents(t *testing.T) {
	e := setup(t)
	lines := pullLines(t, e, "fromImage=busybox:1.36")
	for _, l := range lines {
		if s := l["status"].(string); s == "Pulling fs layer" || s == "Downloading" {
			t.Fatalf("already-present image must emit no layer events (Umbrel treats that as 'already downloaded'): %v", lines)
		}
	}
	if !strings.Contains(lines[len(lines)-1]["status"].(string), "up to date") {
		t.Fatalf("%v", lines)
	}
}

func TestPullFailureIsAnHTTPError(t *testing.T) {
	e := setup(t)
	for _, c := range []struct {
		err  string
		want int
	}{{"denied: requested access to the resource is denied", 404}, {"manifest unknown", 404}, {"dial tcp: no such host", 500}} {
		e.srv.Pull = func(context.Context, string) (images.Entry, bool, error) {
			return images.Entry{}, false, errors.New(c.err)
		}
		resp, err := http.Post(e.ts.URL+"/images/create?fromImage=x&tag=1", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != c.want || !strings.Contains(string(b), c.err) {
			t.Fatalf("%q: want HTTP %d with the message (docker-modem ignores error lines in a 200 stream), got %d %s", c.err, c.want, resp.StatusCode, b)
		}
	}
}

func TestUnsupportedIs501(t *testing.T) {
	e := setup(t)
	var m map[string]string
	if code := e.do(t, "POST", "/containers/create", &m); code != 501 || !strings.Contains(m["message"], "not supported") {
		t.Fatalf("%d %v", code, m)
	}
}
