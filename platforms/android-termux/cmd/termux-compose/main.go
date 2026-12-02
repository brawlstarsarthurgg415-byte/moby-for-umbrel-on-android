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
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/moby/moby/v2/platforms/android-termux/compose"
	"github.com/moby/moby/v2/platforms/android-termux/oci"
	"github.com/moby/moby/v2/platforms/android-termux/runner"
	"github.com/moby/moby/v2/platforms/android-termux/svc"
)

func defaultDataDir() string {
	if value := os.Getenv("UMBREL_COMPOSE_DATA_DIR"); value != "" { return value }
	return filepath.Join(os.Getenv("HOME"), ".termux-engine")
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

type opts struct {
	files    multi
	project  string
	data     string
	arch     string
	pull     bool
	images   bool
	envFile  string
	format   string
	tailLines int
	profiles multi
	detach bool
	foreground bool
	rawArgs []string
	positional []string
	command string
	projectDirectory string
	removeOrphans bool
	build bool
	force bool
	stop bool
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
	fs.StringVar(&o.data, "data", defaultDataDir(), "state directory")
	fs.StringVar(&o.arch, "platform", "linux/arm64", "image platform")
	fs.BoolVar(&o.pull, "pull", false, "force pulling images again")
	// accepted for compatibility with `docker compose up` as used by Umbrel
	fs.Var(&o.profiles, "profile", "ignored (accepted for compatibility)")
	fs.StringVar(&o.envFile, "env-file", "", "Compose environment file")
	fs.StringVar(&o.projectDirectory, "project-directory", "", "Compose project directory")
	fs.StringVar(&o.format, "format", "yaml", "config output format: yaml or json")
	fs.IntVar(&o.tailLines, "tail", 500, "logs: maximum lines per service")
	fs.BoolVar(&o.images, "images", false, "config: list images only")
	fs.BoolVar(&o.detach, "detach", false, "run services in the background and return")
	fs.BoolVar(&o.detach, "d", false, "run services in the background and return")
	fs.BoolVar(&o.foreground, "foreground", false, "internal: run detached supervisor in foreground")
	fs.Bool("build", false, "accepted; image builds are not implemented")
	fs.BoolVar(&o.removeOrphans, "remove-orphans", false, "remove orphan containers")
	fs.BoolVar(&o.build, "build", false, "build images before starting")
	fs.BoolVar(&o.force, "force", false, "accepted for compose rm compatibility")
	fs.BoolVar(&o.stop, "stop", false, "accepted for compose rm compatibility")
	fs.Bool("quiet", false, "accepted for pull compatibility")
	_ = fs.Parse(args)
	o.command = cmd
	o.rawArgs = append([]string(nil), os.Args[1:]...)
	o.positional = append([]string(nil), fs.Args()...)
	var err error
	switch cmd {
	case "config":
		err = cmdConfig(o)
	case "check":
		err = cmdCheck(o)
	case "pull":
		err = cmdPull(o)
	case "up":
		err = cmdUp(o)
	case "down", "rm":
		err = cmdDown(o)
	case "logs":
		err = cmdLogs(o)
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
	switch strings.ToLower(o.format) {
	case "", "yaml", "yml":
		_, err = os.Stdout.Write(out)
		return err
	case "json":
		var value any
		if err := yaml.Unmarshal(out, &value); err != nil {
			return fmt.Errorf("decode rendered Compose YAML: %w", err)
		}
		encoded, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			return fmt.Errorf("encode rendered Compose JSON: %w", err)
		}
		_, err = fmt.Fprintln(os.Stdout, string(encoded))
		return err
	default:
		return fmt.Errorf("unsupported config format %q (use yaml or json)", o.format)
	}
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
	vmRequired, vmReason, err := projectVMLabReason(o, p)
	if err != nil { return err }
	if vmRequired { fmt.Printf("PROJECT VM-LAB: this app is routed as one group because: %s\\n", vmReason) }
	for _, n := range order {
		s := p.Services[n]
		if s.ConfigOnly {
			fmt.Printf("%-20s CONFIG-ONLY (never started)\n", n)
			continue
		}
		v := compose.Classify(s)
		platform, platformErr := servicePlatform(s, "linux/arm64")
		if platformErr != nil {
			fmt.Printf("%-20s BLOCKED   %s\n", n, platformErr)
			continue
		}
		qemuReady := false
		if platform == "linux/amd64" {
			_, qemuErr := exec.LookPath("qemu-x86_64")
			qemuReady = qemuErr == nil
		}
		reason := strings.Join(v.Reasons, "; ")
		tier := "PROOT"
		if vmRequired { tier = "VM-LAB"; reason = "app-level VM Lab routing; see project reason above" }
		if platform == "linux/amd64" {
			if qemuReady {
				tier = "QEMU-USER"
				reason = strings.TrimSpace(reason + "; QEMU user-mode translates userspace only; the Android kernel is still shared")
			} else {
				tier = "BLOCKED"
				reason = strings.TrimSpace(reason + "; install qemu-user-x86-64 for this userspace architecture")
			}
		}
		if required := kernelRequirement(s); required != "" {
			tier = "VM-LAB"
			reason = required
		} else if blocked := unsupportedForPlatform(s, v, platform, qemuReady); blocked != "" {
			tier = "BLOCKED"
			reason = blocked
		}
		fmt.Printf("%-20s %-10s %s\n", n, tier, reason)
		fmt.Printf("%-20s image=%s platform=%s\n", "", s.Image, platform)
	}
	return nil
}

func stateDir(o opts) string { return filepath.Join(o.data, "projects", o.project) }

func safeName(s string) string {
	return strings.NewReplacer("/", "_", ":", "_", "@", "_").Replace(s)
}

func loadRegistry(layout *oci.Layout, platform string) (*oci.Registry, error) {
	parts := strings.SplitN(platform, "/", 2)
	if len(parts) != 2 {
		return nil, fmt.Errorf("invalid normalized platform %q", platform)
	}
	return oci.NewRegistry(layout, oci.PullOptions{
		PlatformOS: parts[0], PlatformArchitecture: parts[1],
		MaxBlobBytes: 2 << 30, MaxTotalBytes: 6 << 30,
	})
}

func ensureImage(o opts, layout *oci.Layout, reg *oci.Registry, service *compose.Service, platform string) error {
	cache := filepath.Join(o.data, "images", safeCacheKey(service.Image, platform)+".json")
	var result oci.PullResult
	if data, err := os.ReadFile(cache); err == nil && !o.pull {
		if json.Unmarshal(data, &result) != nil {
			result = oci.PullResult{}
		}
	}
	if len(result.Layers) == 0 {
		var err error
		result, err = reg.Pull(context.Background(), service.Image)
		if err != nil {
			return fmt.Errorf("pull %s (%s): %w", service.Image, platform, err)
		}
		if err := os.MkdirAll(filepath.Dir(cache), 0o755); err != nil {
			return err
		}
		data, err := json.Marshal(result)
		if err != nil {
			return err
		}
		if err := os.WriteFile(cache, data, 0o600); err != nil {
			return err
		}
	}
	if _, err := runner.ReadImageConfig(layout, result.Config); err != nil {
		return fmt.Errorf("read image config for %s: %w", service.Image, err)
	}
	rootfs := filepath.Join(o.data, "rootfs", safeCacheKey(service.Image, platform))
	if err := runner.BuildRootfs(layout, result.Layers, rootfs); err != nil {
		return fmt.Errorf("unpack image %s: %w", service.Image, err)
	}
	return nil
}

func cmdPull(o opts) error {
	project, err := load(o)
	if err != nil {
		return err
	}
	order, err := project.Order()
	if err != nil {
		return err
	}
	vmRequired, _, err := projectVMLabReason(o, project)
	if err != nil { return err }
	if savedVMBackend(o) { vmRequired = true }
	if vmRequired {
		fmt.Println("PULL via shared VM Lab Docker Engine")
		return vmLabCompose(o, project, "pull")
	}
	layout, err := oci.OpenLayout(filepath.Join(o.data, "oci"))
	if err != nil {
		return err
	}
	fallback, err := normalizePlatform(o.arch)
	if err != nil {
		return err
	}
	var failures []string
	for _, name := range order {
		service := project.Services[name]
		if service.ConfigOnly || service.Image == "" {
			continue
		}
		platform, err := servicePlatform(service, fallback)
		if err != nil {
			failures = append(failures, name+": "+err.Error())
			continue
		}
		registry, err := loadRegistry(layout, platform)
		if err == nil {
			err = ensureImage(o, layout, registry, service, platform)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "FAIL  %-18s %v\n", name, err)
			failures = append(failures, name+": "+err.Error())
			continue
		}
		fmt.Printf("PULLED %-18s %s [%s]\n", name, service.Image, platform)
	}
	if len(failures) > 0 {
		return fmt.Errorf("%d image(s) could not be prepared: %s", len(failures), strings.Join(failures, " | "))
	}
	return nil
}

func tailLog(data []byte, limit int) []byte {
	if limit <= 0 {
		return data
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

func cmdLogs(o opts) error {
	project, loadErr := load(o)
	if savedBackend(o) == "vm-lab" { return vmLabCompose(o, project, "logs") }
	if savedBackend(o) != "proot" && loadErr == nil {
		vmRequired, _, err := projectVMLabReason(o, project)
		if err != nil { return err }
		if vmRequired { return vmLabCompose(o, project, "logs") }
	}
	state := stateDir(o)
	if len(o.positional) > 0 {
		for _, name := range o.positional {
			path := filepath.Join(state, "logs", safeName(name)+".log")
			data, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("logs for service %q unavailable: %w", name, err)
			}
			_, _ = os.Stdout.Write(tailLog(data, o.tailLines))
		}
		return nil
	}
	entries, err := os.ReadDir(filepath.Join(state, "logs"))
	if err != nil {
		return fmt.Errorf("no service logs for project %q: %w", o.project, err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, readErr := os.ReadFile(filepath.Join(state, "logs", entry.Name()))
		if readErr != nil {
			return readErr
		}
		fmt.Fprintf(os.Stdout, "===== %s =====\n", entry.Name())
		_, _ = os.Stdout.Write(tailLog(data, o.tailLines))
	}
	return nil
}

func startDetached(o opts) error {
	state := stateDir(o)
	if err := os.MkdirAll(filepath.Join(state, "logs"), 0o755); err != nil { return err }
	log, err := os.OpenFile(filepath.Join(state, "compose.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil { return err }
	args := append(append([]string(nil), o.rawArgs...), "--foreground")
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = os.Environ()
	cmd.Stdin = nil
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil { log.Close(); return err }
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
	vmRequired, vmReason, err := projectVMLabReason(o, p)
	if err != nil { return err }
	if savedVMBackend(o) { vmRequired = true }
	if vmRequired {
		fmt.Println("START app via shared VM Lab: " + vmReason)
		if err := saveVMBackend(o); err != nil { return err }
		return vmLabCompose(o, p, "up")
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
	layout, err := oci.OpenLayout(filepath.Join(o.data, "oci"))
	if err != nil {
		return err
	}
	// QEMU user-mode is a narrow fallback for foreign-architecture
	// userspace. It cannot satisfy kernel, device, namespace or cgroup needs.
	qemuX86, qemuErr := exec.LookPath("qemu-x86_64")
	if qemuErr != nil {
		qemuX86 = ""
	}
	defaultPlatform, err := normalizePlatform(o.arch)
	if err != nil {
		return err
	}

	var specs []svc.Spec
	var blocked []string
	for _, name := range order {
		s := p.Services[name]
		if s.ConfigOnly {
			continue
		}
		v := compose.Classify(s)
		platform, platformErr := servicePlatform(s, defaultPlatform)
		if platformErr != nil {
			fmt.Printf("BLOCK %-18s %v\n", name, platformErr)
			blocked = append(blocked, name+": "+platformErr.Error())
			continue
		}
		if skip := unsupportedForPlatform(s, v, platform, qemuX86 != ""); skip != "" {
			fmt.Printf("BLOCK %-18s %s\n", name, skip)
			blocked = append(blocked, name+": "+skip)
			continue
		}
		parts := strings.SplitN(platform, "/", 2)
		reg, registryErr := oci.NewRegistry(layout, oci.PullOptions{
			PlatformOS: parts[0], PlatformArchitecture: parts[1],
			MaxBlobBytes: 2 << 30, MaxTotalBytes: 6 << 30,
		})
		if registryErr != nil {
			blocked = append(blocked, name+": registry platform: "+registryErr.Error())
			continue
		}
		spec, err := prepare(o, layout, reg, prootBin, feat, s, platform, qemuX86)
		if err != nil {
			fmt.Printf("FAIL  %-18s %v\n", name, err)
			blocked = append(blocked, name+": "+err.Error())
			continue
		}
		fmt.Printf("START %-18s %s [%s]\n", name, s.Image, executionTier(s, platform))
		for _, r := range v.Reasons {
			fmt.Printf("      note: %s\n", r)
		}
		spec.LogPath = filepath.Join(sd, "logs", name+".log")
		spec.Restart = s.Restart
		specs = append(specs, spec)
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
	if err := saveBackend(o, "proot"); err != nil {
		sup.Stop()
		return err
	}
	defer clearSavedBackend(o)
	_ = os.WriteFile(filepath.Join(sd, "engine.pid"), []byte(strconv.Itoa(os.Getpid())), 0o644)
	defer os.Remove(filepath.Join(sd, "engine.pid"))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		b, _ := json.Marshal(sup.Status())
		_ = os.WriteFile(filepath.Join(sd, "state.json"), b, 0o644)
		select {
		case <-ctx.Done():
			fmt.Println("stopping...")
			sup.Stop()
			return nil
		case <-tick.C:
		}
	}
}

// normalizePlatform accepts the Docker OS/architecture spelling and
// rejects unsupported architectures before registry downloads begin.
func normalizePlatform(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	parts := strings.Split(value, "/")
	if len(parts) < 2 || parts[0] != "linux" {
		return "", fmt.Errorf("unsupported image platform %q (expected linux/arm64 or linux/amd64)", value)
	}
	arch := parts[1]
	switch arch {
	case "aarch64":
		arch = "arm64"
	case "x86_64":
		arch = "amd64"
	}
	if arch != "arm64" && arch != "amd64" {
		return "", fmt.Errorf("unsupported image architecture %q (supported: arm64, amd64)", parts[1])
	}
	return "linux/" + arch, nil
}

func servicePlatform(s *compose.Service, fallback string) (string, error) {
	requested := strings.TrimSpace(s.Platform)
	if requested == "" {
		requested = fallback
	}
	return normalizePlatform(requested)
}

func executionTier(s *compose.Service, platform string) string {
	if kernelRequirement(s) != "" {
		return "VM-LAB"
	}
	if platform == "linux/amd64" {
		return "QEMU-USER"
	}
	return "PROOT"
}

func kernelRequirement(s *compose.Service) string {
	if s.Privileged {
		return "privileged service needs a real guest kernel; VM Lab is not enabled yet"
	}
	if len(s.Devices) > 0 {
		return "host device access needs a real guest kernel; VM Lab is not enabled yet"
	}
	for _, volume := range s.Volumes {
		if strings.Contains(volume, "docker.sock") {
			return "Docker socket access needs an Engine inside VM Lab; not enabled yet"
		}
	}
	return ""
}

func unsupportedForPlatform(s *compose.Service, v compose.Verdict, platform string, qemuX86Available bool) string {
	if required := kernelRequirement(s); required != "" {
		return required
	}
	if s.Build {
		return "Compose build is not implemented; publish an OCI image first"
	}
	if len(s.Unsupported) > 0 {
		return "unsupported Compose keys: " + strings.Join(s.Unsupported, ", ")
	}
	if s.NetworkMode != "" && s.NetworkMode != "default" {
		return "network_mode " + s.NetworkMode + " needs a real networking adapter"
	}
	if len(s.Ports) > 0 {
		return "Compose port publishing is not implemented by the unrooted Termux runner"
	}
	if s.User != "" {
		return "container user switching is not implemented; execution uses the Termux app UID"
	}
	if len(s.CapAdd) > 0 {
		return "cap_add cannot be granted by the Android app sandbox"
	}
	if platform == "linux/amd64" && !qemuX86Available {
		return "linux/amd64 image needs qemu-x86_64; install qemu-user-x86-64"
	}
	if platform == "linux/arm64" && v.Tier == compose.Emulate {
		return "this ARM64 service requires kernel emulation, which is not available in PRoot"
	}
	if v.Tier == compose.Adapt {
		return "service requires an adaptation not implemented by this runtime: " + strings.Join(v.Reasons, "; ")
	}
	return ""
}

func safeCacheKey(image, platform string) string {
	return safeName(image) + "_" + strings.ReplaceAll(platform, "/", "_")
}

func prepare(o opts, layout *oci.Layout, reg *oci.Registry, prootBin string, feat runner.Features, s *compose.Service, platform, qemuX86 string) (svc.Spec, error) {
	var spec svc.Spec
	if err := ensureImage(o, layout, reg, s, platform); err != nil {
		return spec, err
	}
	cache := filepath.Join(o.data, "images", safeCacheKey(s.Image, platform)+".json")
	data, err := os.ReadFile(cache)
	if err != nil {
		return spec, err
	}
	var res oci.PullResult
	if err := json.Unmarshal(data, &res); err != nil {
		return spec, fmt.Errorf("read cached image metadata: %w", err)
	}
	img, err := runner.ReadImageConfig(layout, res.Config)
	if err != nil {
		return spec, err
	}
	rf := filepath.Join(o.data, "rootfs", safeCacheKey(s.Image, platform))
	argv, err := runner.Argv(img, s.Entrypoint, s.Command)
	if err != nil {
		return spec, err
	}
	var binds []runner.Bind
	for _, v := range s.Volumes {
		b, err := runner.ParseVolume(v, filepath.Join(o.data, "projects", o.project))
		if err != nil {
			return spec, err
		}
		binds = append(binds, b)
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
	if platform == "linux/amd64" {
		if qemuX86 == "" {
			return spec, fmt.Errorf("qemu-x86_64 disappeared after compatibility planning")
		}
		qemu = qemuX86
	}
	cmd, err := runner.Command(runner.Options{ProotPath: prootBin, Features: feat, Rootfs: rf, Binds: binds,
		WorkingDir: wd, FakeRoot: user == "" || user == "root" || user == "0", QemuUser: qemu, Argv: argv})
	if err != nil {
		return spec, err
	}
	env := runner.MergeEnv(append(os.Environ(), img.Env...), s.Environment)
	// Android's seccomp interaction blocks PRoot execve on some kernels.
	// Disable PRoot's seccomp accelerator only on Android; Linux CI/hosts keep defaults.
	if runtime.GOOS == "android" {
		env = append(env, "PROOT_NO_SECCOMP=1")
	}
	return svc.Spec{Name: s.Name, Argv: cmd, Env: env}, nil
}

func cmdDown(o opts) error {
	project, loadErr := load(o)
	if savedBackend(o) == "vm-lab" {
		if err := vmLabCompose(o, project, o.command); err != nil { return err }
		clearSavedBackend(o)
		return nil
	}
	if savedBackend(o) != "proot" && loadErr == nil {
		vmRequired, _, err := projectVMLabReason(o, project)
		if err != nil { return err }
		if vmRequired {
			if err := vmLabCompose(o, project, o.command); err != nil { return err }
			clearSavedBackend(o)
			return nil
		}
	}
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
			clearSavedBackend(o)
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("pid %d did not stop within 30s", pid)
}

func cmdPs(o opts) error {
	project, loadErr := load(o)
	if savedBackend(o) == "vm-lab" { return vmLabCompose(o, project, "ps") }
	if savedBackend(o) != "proot" && loadErr == nil {
		vmRequired, _, err := projectVMLabReason(o, project)
		if err != nil { return err }
		if vmRequired { return vmLabCompose(o, project, "ps") }
	}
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
