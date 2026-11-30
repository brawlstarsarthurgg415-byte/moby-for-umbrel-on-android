// termux-compose: a small `docker compose` for Android/Termux (no root).
// Commands: config, up, down, ps. It runs services with PRoot, never claims
// container isolation, and refuses services it cannot run instead of faking.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/moby/moby/v2/platforms/android-termux/compose"
	"github.com/moby/moby/v2/platforms/android-termux/images"
	"github.com/moby/moby/v2/platforms/android-termux/runner"
	"github.com/moby/moby/v2/platforms/android-termux/state"
	"github.com/moby/moby/v2/platforms/android-termux/svc"
)

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

type opts struct {
	files      multi
	project    string
	data       string
	arch       string
	pull       bool
	images     bool
	envFile    string
	profiles   multi
	detach     bool
	foreground bool
	rawArgs    []string
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd, args := splitCommand(os.Args[1:])
	var o opts
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	fs.Var(&o.files, "file", "compose file (repeatable)")
	fs.Var(&o.files, "f", "compose file (repeatable)")
	fs.StringVar(&o.project, "project-name", "umbrel", "project name")
	fs.StringVar(&o.project, "p", "umbrel", "project name")
	fs.StringVar(&o.data, "data", filepath.Join(os.Getenv("HOME"), ".termux-engine"), "state directory")
	fs.StringVar(&o.arch, "platform", "linux/arm64", "image platform")
	fs.BoolVar(&o.pull, "pull", false, "force pulling images again")
	// accepted for compatibility with `docker compose up` as used by Umbrel
	fs.Var(&o.profiles, "profile", "ignored (accepted for compatibility)")
	fs.StringVar(&o.envFile, "env-file", "", "ignored (accepted for compatibility)")
	fs.BoolVar(&o.images, "images", false, "config: list images only")
	fs.BoolVar(&o.detach, "detach", false, "run services in the background and return")
	fs.BoolVar(&o.detach, "d", false, "run services in the background and return")
	fs.BoolVar(&o.foreground, "foreground", false, "internal: run detached supervisor in foreground")
	fs.Bool("build", false, "ignored")
	fs.Bool("remove-orphans", false, "ignored")
	_ = fs.Parse(args)
	o.rawArgs = append([]string(nil), os.Args[1:]...)
	var err error
	switch cmd {
	case "config":
		err = cmdConfig(o)
	case "check":
		err = cmdCheck(o)
	case "up":
		err = cmdUp(o)
	case "down":
		err = cmdDown(o)
	case "ps":
		err = cmdPs(o)
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "termux-compose:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: termux-compose [config|check|up|down|ps] -f compose.yml [-p name] [--data dir]")
	os.Exit(2)
}

func load(o opts) (*compose.Project, error) {
	if len(o.files) == 0 {
		return nil, fmt.Errorf("need at least one -f compose file")
	}
	var bs [][]byte
	for _, f := range o.files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		bs = append(bs, b)
	}
	return compose.ParseFiles(bs, envMap())
}

// splitCommand finds the subcommand among docker-compose style global flags
// (`--project-name umbrel --file a --file b up --detach`) and returns the
// command plus every other argument, so one flag set can parse them all.
func splitCommand(in []string) (string, []string) {
	withValue := map[string]bool{"-f": true, "--file": true, "-p": true, "--project-name": true,
		"--profile": true, "--env-file": true, "--project-directory": true, "--data": true, "--platform": true}
	for i := 0; i < len(in); i++ {
		a := in[i]
		switch {
		case withValue[a]:
			i++
		case strings.HasPrefix(a, "-"):
		default:
			rest := append(append([]string{}, in[:i]...), in[i+1:]...)
			return a, rest
		}
	}
	usage()
	return "", nil
}

func cmdConfig(o opts) error {
	if len(o.files) == 0 {
		return fmt.Errorf("need at least one -f compose file")
	}
	env := envMap()
	if o.images {
		p, err := load(o)
		if err != nil {
			return err
		}
		order, _ := p.Order()
		for _, n := range order {
			if img := p.Services[n].Image; img != "" {
				fmt.Println(img)
			}
		}
		return nil
	}
	var bs [][]byte
	for _, f := range o.files {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		bs = append(bs, b)
	}
	out, err := compose.Render(bs, env)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(out)
	return err
}

func envMap() map[string]string {
	env := map[string]string{}
	for _, e := range os.Environ() {
		k, v, _ := strings.Cut(e, "=")
		env[k] = v
	}
	return env
}

func cmdCheck(o opts) error {
	p, err := load(o)
	if err != nil {
		return err
	}
	order, err := p.Order()
	if err != nil {
		return err
	}
	for _, n := range order {
		s := p.Services[n]
		if s.ConfigOnly {
			fmt.Printf("%-20s CONFIG-ONLY (never started)\n", n)
			continue
		}
		v := compose.Classify(s)
		fmt.Printf("%-20s %-8s %s\n", n, v.Tier, strings.Join(v.Reasons, "; "))
		fmt.Printf("%-20s image=%s\n", "", s.Image)
	}
	return nil
}

func stateDir(o opts) string { return filepath.Join(o.data, "projects", o.project) }

func containerName(project string, s *compose.Service) string {
	if s.ContainerName != "" {
		return s.ContainerName
	}
	return project + "_" + s.Name + "_1"
}

// writeHosts gives every service the names of its siblings. Docker has an
// internal DNS; PRoot shares the phone network, so all names are 127.0.0.1.
func writeHosts(path string, p *compose.Project, project string) error {
	names := map[string]bool{}
	for _, s := range p.Services {
		if s.ConfigOnly {
			continue
		}
		for _, n := range []string{s.Name, containerName(project, s), s.Hostname} {
			if n != "" {
				names[n] = true
			}
		}
	}
	var list []string
	for n := range names {
		list = append(list, n)
	}
	sort.Strings(list)
	body := "127.0.0.1 localhost\n::1 localhost\n127.0.0.1 " + strings.Join(list, " ") + "\n"
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(body), 0o644)
}

func startDetached(o opts) error {
	state := stateDir(o)
	if err := os.MkdirAll(filepath.Join(state, "logs"), 0o755); err != nil {
		return err
	}
	log, err := os.OpenFile(filepath.Join(state, "compose.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	args := append(append([]string(nil), o.rawArgs...), "--foreground")
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = os.Environ()
	cmd.Stdin = nil
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		log.Close()
		return err
	}
	_ = cmd.Process.Release()
	_ = log.Close()
	fmt.Printf("started detached supervisor pid=%d; logs: %s\n", cmd.Process.Pid, filepath.Join(state, "compose.log"))
	return nil
}
func cmdUp(o opts) error {
	if o.detach && !o.foreground {
		return startDetached(o)
	}
	p, err := load(o)
	if err != nil {
		return err
	}
	order, err := p.Order()
	if err != nil {
		return err
	}
	sd := stateDir(o)
	if err := os.MkdirAll(sd, 0o755); err != nil {
		return err
	}
	if b, err := os.ReadFile(filepath.Join(sd, "engine.pid")); err == nil {
		if pid, _ := strconv.Atoi(strings.TrimSpace(string(b))); pid > 0 && alive(pid) {
			return fmt.Errorf("project %q already running (pid %d)", o.project, pid)
		}
	}
	prootBin, err := exec.LookPath("proot")
	if err != nil {
		return fmt.Errorf("proot not found (pkg install proot)")
	}
	feat, err := runner.Detect(prootBin)
	if err != nil {
		return err
	}
	store, err := images.Open(o.data, o.arch)
	if err != nil {
		return err
	}
	hosts := filepath.Join(sd, "hosts")
	if err := writeHosts(hosts, p, o.project); err != nil {
		return err
	}

	var specs []svc.Spec
	var blocked []string
	var conts []state.Container
	for _, name := range order {
		s := p.Services[name]
		if s.ConfigOnly {
			continue
		}
		v := compose.Classify(s)
		if skip := unsupported(s, v); skip != "" {
			fmt.Printf("BLOCK %-18s %s\n", name, skip)
			blocked = append(blocked, name+": "+skip)
			continue
		}
		spec, entry, err := prepare(o, store, prootBin, feat, s, hosts)
		if err != nil {
			fmt.Printf("FAIL  %-18s %v\n", name, err)
			blocked = append(blocked, name+": "+err.Error())
			continue
		}
		fmt.Printf("START %-18s %s [%s]\n", name, s.Image, v.Tier)
		for _, r := range v.Reasons {
			fmt.Printf("      note: %s\n", r)
		}
		spec.LogPath = filepath.Join(sd, "logs", name+".log")
		spec.Restart = s.Restart
		specs = append(specs, spec)
		labels := map[string]string{}
		for k, val := range s.Labels {
			labels[k] = val
		}
		labels["com.docker.compose.project"] = o.project
		labels["com.docker.compose.service"] = s.Name
		labels["com.docker.compose.container-number"] = "1"
		conts = append(conts, state.Container{
			ID: state.ContainerID(o.project, s.Name), Name: containerName(o.project, s),
			Project: o.project, Service: s.Name, ImageRef: entry.Ref, ImageID: entry.ID(),
			Labels: labels, Created: time.Now().Unix(), Status: "created",
		})
	}
	if len(blocked) > 0 {
		return fmt.Errorf("startup cancelled; no services were started because %d service(s) are unsupported or failed preparation: %s", len(blocked), strings.Join(blocked, " | "))
	}
	if len(specs) == 0 {
		return fmt.Errorf("nothing could be started")
	}
	sup := svc.New()
	if err := sup.Start(specs); err != nil {
		sup.Stop()
		return err
	}
	_ = os.WriteFile(filepath.Join(sd, "engine.pid"), []byte(strconv.Itoa(os.Getpid())), 0o644)
	defer os.Remove(filepath.Join(sd, "engine.pid"))
	defer state.Remove(o.data, o.project) // `down` removes the containers, like docker compose
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		st := sup.Status()
		b, _ := json.Marshal(st)
		_ = os.WriteFile(filepath.Join(sd, "state.json"), b, 0o644)
		for i := range conts {
			for _, x := range st {
				if x.Name == conts[i].Service {
					conts[i].Pid, conts[i].ExitCode = x.PID, x.LastExit
					conts[i].Status = "exited"
					if x.State == svc.Running {
						conts[i].Status = "running"
					}
				}
			}
		}
		_ = state.Write(o.data, o.project, conts)
		select {
		case <-ctx.Done():
			fmt.Println("stopping...")
			sup.Stop()
			return nil
		case <-tick.C:
		}
	}
}

// unsupported returns why a service is refused right now ("" = can run).
func unsupported(s *compose.Service, v compose.Verdict) string {
	// Only the NATIVE tier is currently implemented end-to-end. ADAPT and
	// EMULATE describe future work; silently running them would ignore Compose
	// semantics such as port publishing, user IDs, capabilities or devices.
	if v.Tier != compose.Native {
		return "NOT SUPPORTED YET (requires an Android adaptation or real VM): " + strings.Join(v.Reasons, "; ")
	}
	return ""
}

func prepare(o opts, store *images.Store, prootBin string, feat runner.Features, s *compose.Service, hosts string) (svc.Spec, images.Entry, error) {
	var spec svc.Spec
	entry, err := store.Ensure(context.Background(), s.Image, o.pull)
	if err != nil {
		return spec, entry, err
	}
	img, err := runner.ReadImageConfig(store.Layout(), entry.Result.Config)
	if err != nil {
		return spec, entry, err
	}
	rf := store.RootfsDir(entry.Ref)
	if err := runner.BuildRootfs(store.Layout(), entry.Result.Layers, rf); err != nil {
		return spec, entry, err
	}
	argv, err := runner.Argv(img, s.Entrypoint, s.Command)
	if err != nil {
		return spec, entry, err
	}
	var binds []runner.Bind
	for _, v := range s.Volumes {
		b, err := runner.ParseVolume(v, filepath.Join(o.data, "projects", o.project))
		if err != nil {
			return spec, entry, err
		}
		binds = append(binds, b)
	}
	binds = append(binds, runner.Bind{Host: hosts, Guest: "/etc/hosts"})
	for _, r := range []string{filepath.Join(os.Getenv("PREFIX"), "etc/resolv.conf"), "/etc/resolv.conf"} {
		if fi, err := os.Stat(r); err == nil && !fi.IsDir() {
			binds = append(binds, runner.Bind{Host: r, Guest: "/etc/resolv.conf"})
			break
		}
	}
	wd := s.WorkingDir
	if wd == "" {
		wd = img.WorkingDir
	}
	user := s.User
	if user == "" {
		user = img.User
	}
	qemu := ""
	if strings.Contains(s.Platform, "amd64") || strings.Contains(s.Platform, "x86") {
		qemu = "qemu-x86_64"
	}
	cmd, err := runner.Command(runner.Options{ProotPath: prootBin, Features: feat, Rootfs: rf, Binds: binds,
		WorkingDir: wd, FakeRoot: user == "" || user == "root" || user == "0", QemuUser: qemu, Argv: argv})
	if err != nil {
		return spec, entry, err
	}
	env := runner.MergeEnv(append(os.Environ(), img.Env...), s.Environment)
	// Android's seccomp interaction blocks PRoot execve on some kernels.
	// Disable PRoot's seccomp accelerator only on Android; Linux CI/hosts keep defaults.
	if runtime.GOOS == "android" {
		env = append(env, "PROOT_NO_SECCOMP=1")
	}
	return svc.Spec{Name: s.Name, Argv: cmd, Env: env}, entry, nil
}

func cmdDown(o opts) error {
	b, err := os.ReadFile(filepath.Join(stateDir(o), "engine.pid"))
	if err != nil {
		return fmt.Errorf("project %q is not running", o.project)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if pid <= 0 || syscall.Kill(pid, syscall.SIGTERM) != nil {
		return fmt.Errorf("cannot signal pid %d", pid)
	}
	for i := 0; i < 300; i++ {
		if !alive(pid) {
			fmt.Println("stopped")
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("pid %d did not stop within 30s", pid)
}

func cmdPs(o opts) error {
	b, err := os.ReadFile(filepath.Join(stateDir(o), "state.json"))
	if err != nil {
		return fmt.Errorf("no state for project %q", o.project)
	}
	var st []svc.Status
	if err := json.Unmarshal(b, &st); err != nil {
		return err
	}
	for _, s := range st {
		fmt.Printf("%-20s %-8s pid=%d restarts=%d\n", s.Name, s.State, s.PID, s.Restarts)
	}
	return nil
}

// alive reports whether pid is a running process (a zombie counts as gone).
func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	if i := strings.LastIndexByte(string(b), ')'); i >= 0 && i+2 < len(b) {
		return b[i+2] != 'Z'
	}
	return true
}
