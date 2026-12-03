// termux-compose: a small `docker compose` for Android/Termux (no root).
// Commands: config, up, pull, logs, down, ps, and shared VM Lab control. It never claims
// container isolation, and refuses services it cannot run instead of faking.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"hash/fnv"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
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
	"github.com/moby/moby/v2/platforms/android-termux/vmlab"
)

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
	profiles multi
	detach bool
	foreground bool
	format string
	build bool
	removeOrphans bool
	tail string
	follow bool
	services []string
	rawArgs []string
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
	fs.StringVar(&o.format, "format", "", "config output format (yaml or json)")
	fs.BoolVar(&o.build, "build", false, "build images before starting services")
	fs.BoolVar(&o.removeOrphans, "remove-orphans", false, "remove containers for services not in the project")
	fs.StringVar(&o.tail, "tail", "all", "number of log lines per service")
	fs.BoolVar(&o.follow, "follow", false, "follow log output")
	fs.Bool("force", false, "accepted for docker compose rm compatibility")
	fs.Bool("stop", false, "accepted for docker compose rm compatibility")
	fs.Bool("no-color", false, "disable ANSI colours in logs")
	if err := fs.Parse(args); err != nil { usage() }
	o.services = fs.Args()
	o.rawArgs = append([]string(nil), os.Args[1:]...)
	var err error
	switch cmd {
	case "config":
		err = cmdConfig(o)
	case "check":
		err = cmdCheck(o)
	case "up":
		err = cmdUp(o)
	case "pull":
		err = cmdPull(o)
	case "logs":
		err = cmdLogs(o)
	case "rm":
		err = cmdRm(o)
	case "down":
		err = cmdDown(o)
	case "ps":
		err = cmdPs(o)
	case "vm-lab":
		err = cmdVMLab(fs.Args(), o)
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "termux-compose:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: termux-compose [config|check|up|pull|logs|rm|down|ps|vm-lab] -f compose.yml [-p name] [--data dir]")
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
		if err != nil { return err }
		order, _ := p.Order()
		for _, n := range order {
			if img := p.Services[n].Image; img != "" { fmt.Println(img) }
		}
		return nil
	}
	var bs [][]byte
	for _, f := range o.files {
		b, err := os.ReadFile(f)
		if err != nil { return err }
		bs = append(bs, b)
	}
	out, err := compose.Render(bs, env)
	if err != nil { return err }
	switch strings.ToLower(o.format) {
	case "", "yaml", "yml":
		_, err = os.Stdout.Write(out)
		return err
	case "json":
		var document map[string]any
		if err := yaml.Unmarshal(out, &document); err != nil { return fmt.Errorf("decode rendered Compose YAML: %w", err) }
		if err := prepareAppProxyConfig(o, document); err != nil { return err }
		encoded, err := json.Marshal(document)
		if err != nil { return err }
		_, err = os.Stdout.Write(append(encoded, '\n'))
		return err
	default:
		return fmt.Errorf("unsupported config format %q (use yaml or json)", o.format)
	}
}

// prepareAppProxyConfig maps an app's in-guest service endpoint to a unique
// loopback port on Android. The Umbrel gateway runs outside QEMU, so it cannot
// resolve a Compose service name inside the guest Docker network.
type appProxyForwardState struct {
	HostPort int `json:"hostPort"`
	ListenPort int `json:"listenPort"`
	TargetService string `json:"targetService"`
	TargetPort int `json:"targetPort"`
}

func appProxyPortPath(o opts) string {
	return filepath.Join(stateDir(o), "app-proxy-host-port.json")
}

func prepareAppProxyConfig(o opts, document map[string]any) error {
	rawServices, ok := document["services"].(map[string]any)
	if !ok { return nil }
	rawProxy, ok := rawServices["app_proxy"].(map[string]any)
	if !ok { return nil }
	rawEnvironment, ok := rawProxy["environment"].(map[string]any)
	if !ok { return fmt.Errorf("app_proxy environment must be a mapping for Android Termux routing") }
	targetHost, ok := rawEnvironment["APP_HOST"].(string)
	if !ok || strings.TrimSpace(targetHost) == "" {
		return fmt.Errorf("app_proxy has an invalid APP_HOST for Android Termux routing")
	}
	guestPort, err := strconv.Atoi(fmt.Sprint(rawEnvironment["APP_PORT"]))
	if err != nil || guestPort < 1 || guestPort > 65535 {
		return fmt.Errorf("app_proxy has an invalid APP_PORT for Android Termux routing")
	}
	p, err := load(o)
	if err != nil { return err }
	rawEnvironment["APP_HOST"] = "127.0.0.1"
	if !projectNeedsVMLab(p) {
		// Native PRoot processes run in the Termux network namespace. Remove
		// any stale guest forward left by an app that changed runtime type.
		_ = os.Remove(appProxyPortPath(o))
		return nil
	}

	lab, err := newVMLab(o)
	if err != nil { return err }
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	if err := lab.Start(ctx); err != nil { return fmt.Errorf("start shared VM Lab for app gateway: %w", err) }

	// Stable per-app start point; try the next local ports if another app or
	// process already owns a candidate. The selected forward is persisted by Lab.
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(o.project))
	hostStart := 40000 + int(hash.Sum32()%20000)
	listenStart := 30000 + int((hash.Sum32()>>8)%10000)
	var hostPort, listenPort int
	for offset := 0; offset < 128; offset++ {
		candidate := 40000 + ((hostStart - 40000 + offset) % 20000)
		guestCandidate := 30000 + ((listenStart - 30000 + offset) % 10000)
		addErr := lab.AddForward(candidate, guestCandidate, "tcp")
		if addErr == nil {
			hostPort, listenPort = candidate, guestCandidate
			break
		}
		if !lab.Ready() { return fmt.Errorf("VM Lab became unavailable while forwarding app gateway port: %w", addErr) }
	}
	if hostPort == 0 { return fmt.Errorf("could not allocate a loopback port for app %q in VM Lab", o.project) }
	if err := os.MkdirAll(stateDir(o), 0700); err != nil {
		_ = lab.RemoveForward(hostPort)
		return fmt.Errorf("create VM Lab project state: %w", err)
	}
	state := appProxyForwardState{
		HostPort:hostPort, ListenPort:listenPort,
		TargetService:targetHost, TargetPort:guestPort,
	}
	data, err := json.Marshal(state)
	if err != nil { _ = lab.RemoveForward(hostPort); return err }
	if err := os.WriteFile(appProxyPortPath(o), data, 0600); err != nil {
		_ = lab.RemoveForward(hostPort)
		return fmt.Errorf("persist VM Lab app-proxy port: %w", err)
	}
	rawEnvironment["APP_PORT"] = strconv.Itoa(hostPort)
	return nil
}

func envMap() map[string]string {
	env := map[string]string{}
	for _, e := range os.Environ() {
		k, v, _ := strings.Cut(e, "=")
		env[k] = v
	}
	return env
}

func newVMLab(o opts) (*vmlab.Lab, error) {
	root := filepath.Join(o.data, "vm-lab")
	return vmlab.New(vmlab.Config{Root: root, Home: os.Getenv("UMBREL_DATA_DIR")})
}

func projectNeedsVMLab(p *compose.Project) bool {
	for _, service := range p.Services {
		if !service.ConfigOnly && compose.Classify(service).Tier != compose.Native {
			return true
		}
	}
	return false
}

var composeVariablePattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)}`)

var vmLabDefaultEnvironment = map[string]bool{
	"UMBREL_DATA_DIR": true,
	"UMBREL_DOMAIN": true,
	"DEVICE_HOSTNAME": true,
	"BITCOIN_NETWORK": true,
	"TOR_PROXY_IP": true,
	"TOR_PROXY_PORT": true,
	"TOR_PASSWORD": true,
	"TOR_HASHED_PASSWORD": true,
	"REMOTE_TOR_ACCESS": true,
	"NETWORK_IP": true,
	"GATEWAY_IP": true,
}

func vmLabEnvironment(o opts) (map[string]string, error) {
	// Forward only variables actually referenced by the Compose documents.
	// Passing the entire Termux environment would unnecessarily expose unrelated
	// process credentials to the guest Docker daemon.
	envAllowlist := make(map[string]bool, len(vmLabDefaultEnvironment))
	for key := range vmLabDefaultEnvironment { envAllowlist[key] = true }
	for _, filename := range o.files {
		data, err := os.ReadFile(filename)
		if err != nil { return nil, fmt.Errorf("read Compose file %s for environment selection: %w", filename, err) }
		for _, match := range composeVariablePattern.FindAllSubmatch(data, -1) {
			if len(match) > 1 { envAllowlist[string(match[1])] = true }
		}
	}
	env := make(map[string]string)
	for _, entry := range os.Environ() {
		key, value, _ := strings.Cut(entry, "=")
		if envAllowlist[key] {
			env[key] = value
		}
	}
	if envAllowlist["GATEWAY_IP"] {
		// QEMU user networking exposes the Android host at 10.0.2.2 from
		// the Debian guest; the upstream umbrelOS bridge address is not valid here.
		env["GATEWAY_IP"] = "10.0.2.2"
	}
	return env, nil
}

func vmLabHostPort(spec string) (int, string, error) {
	parts := strings.SplitN(spec, "/", 2)
	protocol := "tcp"
	if len(parts) == 2 {
		protocol = strings.ToLower(parts[1])
		if protocol != "tcp" {
			return 0, protocol, fmt.Errorf("VM Lab currently publishes TCP ports only (got %s)", protocol)
		}
	}
	fields := strings.Split(parts[0], ":")
	host := fields[len(fields)-1]
	if len(fields) >= 2 { host = fields[len(fields)-2] }
	if host == "" || strings.Contains(host, "-") {
		return 0, protocol, fmt.Errorf("VM Lab cannot forward Compose port range or automatic host port %q", spec)
	}
	port, err := strconv.Atoi(host)
	if err != nil || port < 1024 || port > 65535 {
		return 0, protocol, fmt.Errorf("VM Lab host port in %q must be between 1024 and 65535", spec)
	}
	return port, protocol, nil
}

func withinDirectory(root, candidate string) bool {
	relative, err := filepath.Rel(root, candidate)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative)
}

func validateVMLabVolumeSources(p *compose.Project, shareDirectory, projectDirectory string) error {
	share, err := filepath.Abs(shareDirectory)
	if err != nil { return err }
	for _, service := range p.Services {
		if service.ConfigOnly { continue }
		for _, volume := range service.Volumes {
			parts := strings.SplitN(volume, ":", 2)
			if len(parts) < 2 { continue }
			source := parts[0]
			if source == "/var/run/docker.sock" { continue }
			isBind := filepath.IsAbs(source) || strings.HasPrefix(source, ".") || strings.Contains(source, string(filepath.Separator))
			if !isBind { continue }
			candidate := source
			if !filepath.IsAbs(candidate) { candidate = filepath.Join(projectDirectory, candidate) }
			candidate, err = filepath.Abs(candidate)
			if err != nil { return err }
			resolved := candidate
			if value, resolveErr := filepath.EvalSymlinks(candidate); resolveErr == nil {
				resolved = value
			} else if parent, parentErr := filepath.EvalSymlinks(filepath.Dir(candidate)); parentErr == nil {
				resolved = filepath.Join(parent, filepath.Base(candidate))
			}
			if !withinDirectory(share, resolved) {
				return fmt.Errorf("service %s bind mount %q is outside the shared Umbrel data directory; VM Lab will not expose arbitrary Termux files", service.Name, source)
			}
		}
	}
	return nil
}

func runVMLabCompose(o opts, p *compose.Project, action string) error {
	lab, err := newVMLab(o)
	if err != nil { return err }
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	if action == "down" || action == "ps" {
		status := lab.Status()
		if status.PID == 0 || !status.Ready {
			return fmt.Errorf("VM Lab is not running; use 'termux-compose vm-lab start' or start the app first")
		}
	} else {
		if err := lab.Start(ctx); err != nil { return err }
	}

	if action == "up" {
		for _, service := range p.Services {
			if service.ConfigOnly { continue }
			for _, spec := range service.Ports {
				port, protocol, err := vmLabHostPort(spec)
				if err != nil { return fmt.Errorf("service %s: %w", service.Name, err) }
				if err := lab.AddForward(port, port, protocol); err != nil {
					return fmt.Errorf("forward service %s port %s: %w", service.Name, spec, err)
				}
			}
		}
	}
	projectDir, err := filepath.Abs(filepath.Dir(o.files[len(o.files)-1]))
	if err != nil { return err }
	shareDirectory := os.Getenv("UMBREL_DATA_DIR")
	if shareDirectory == "" {
		home, homeErr := os.UserHomeDir()
		if homeErr != nil { return homeErr }
		shareDirectory = filepath.Join(home, "umbrel-data")
	}
	if err := validateVMLabVolumeSources(p, shareDirectory, projectDir); err != nil { return err }
	for _, service := range p.Services {
		if service.ConfigOnly { continue }
		if service.NetworkMode == "host" {
			return fmt.Errorf("service %s requests network_mode: host; Android VM Lab cannot share the Android host network", service.Name)
		}
		if len(service.Devices) > 0 {
			return fmt.Errorf("service %s requests host devices; device passthrough is unavailable in unrooted Android VM Lab", service.Name)
		}
	}
	args := []string{action}
	switch action {
	case "up":
		if o.detach { args = append(args, "-d") }
		if o.build { args = append(args, "--build") }
		if o.removeOrphans { args = append(args, "--remove-orphans") }
	case "logs":
		if o.follow { args = append(args, "--follow") }
		if o.tail != "" { args = append(args, "--tail", o.tail) }
	}
	args = append(args, o.services...)
	environment, err := vmLabEnvironment(o)
	if err != nil { return err }
	output, err := lab.RunCompose(ctx, projectDir, o.project, o.files, environment, args)
	if len(output) > 0 { _, _ = os.Stdout.Write(output) }
	if err != nil { return err }
	if action == "up" {
		if data, readErr := os.ReadFile(appProxyPortPath(o)); readErr == nil {
			var state appProxyForwardState
			if json.Unmarshal(data, &state) == nil {
				if proxyErr := lab.StartAppProxy(ctx, projectDir, o.project, o.files, environment, state.TargetService, state.TargetPort, state.ListenPort); proxyErr != nil {
					return proxyErr
				}
			}
		}
	}
	if action == "down" || action == "rm" {
		for _, service := range p.Services {
			for _, spec := range service.Ports {
				port, _, parseErr := vmLabHostPort(spec)
				if parseErr == nil {
					if removeErr := lab.RemoveForward(port); removeErr != nil { return removeErr }
				}
			}
		}
		if data, readErr := os.ReadFile(appProxyPortPath(o)); readErr == nil {
			var state appProxyForwardState
			if json.Unmarshal(data, &state) == nil {
				if stopErr := lab.StopAppProxy(ctx, state.ListenPort); stopErr != nil { return stopErr }
				if removeErr := lab.RemoveForward(state.HostPort); removeErr != nil { return removeErr }
			}
			_ = os.Remove(appProxyPortPath(o))
		}
	}
	_ = os.MkdirAll(stateDir(o), 0700)
	_ = os.WriteFile(filepath.Join(stateDir(o), "vm-lab-project"), []byte("shared-vm-lab\n"), 0600)
	return nil
}

func cmdVMLab(args []string, o opts) error {
	if len(args) == 0 { return fmt.Errorf("usage: termux-compose vm-lab [status|start|stop]") }
	lab, err := newVMLab(o)
	if err != nil { return err }
	switch args[0] {
	case "status":
		data, _ := json.MarshalIndent(lab.Status(), "", "  ")
		fmt.Println(string(data))
		return nil
	case "start":
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
		defer cancel()
		if err := lab.Start(ctx); err != nil { return err }
		data, _ := json.MarshalIndent(lab.Status(), "", "  ")
		fmt.Println(string(data))
		return nil
	case "stop":
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		if err := lab.Stop(ctx); err != nil { return err }
		fmt.Println("VM Lab stopped; persistent disk and app data were retained.")
		return nil
	default:
		return fmt.Errorf("unknown VM Lab command %q (use status, start or stop)", args[0])
	}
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

func cmdPull(o opts) error {
	p, err := load(o)
	if err != nil { return err }
	if projectNeedsVMLab(p) { return runVMLabCompose(o, p, "pull") }
	parts := strings.SplitN(o.arch, "/", 2)
	if len(parts) != 2 { return fmt.Errorf("platform must be OS/ARCH") }
	layout, err := oci.OpenLayout(filepath.Join(o.data, "oci"))
	if err != nil { return err }
	reg, err := oci.NewRegistry(layout, oci.PullOptions{
		PlatformOS: parts[0], PlatformArchitecture: parts[1],
		MaxBlobBytes: 2 << 30, MaxTotalBytes: 6 << 30,
	})
	if err != nil { return err }
	for _, service := range p.Services {
		if service.ConfigOnly || service.Image == "" { continue }
		cache := filepath.Join(o.data, "images", safeName(service.Image)+".json")
		if _, statErr := os.Stat(cache); statErr == nil && !o.pull { continue }
		result, pullErr := reg.Pull(context.Background(), service.Image)
		if pullErr != nil { return fmt.Errorf("pull %s: %w", service.Image, pullErr) }
		if err := os.MkdirAll(filepath.Dir(cache), 0700); err != nil { return err }
		data, err := json.Marshal(result)
		if err != nil { return err }
		if err := os.WriteFile(cache, data, 0600); err != nil { return err }
		fmt.Printf("pulled %s\n", service.Image)
	}
	return nil
}

func cmdLogs(o opts) error {
	p, err := load(o)
	if err != nil { return err }
	if projectNeedsVMLab(p) { return runVMLabCompose(o, p, "logs") }
	logDir := filepath.Join(stateDir(o), "logs")
	if len(o.services) == 0 {
		entries, err := os.ReadDir(logDir)
		if err != nil { return fmt.Errorf("no service logs found: %w", err) }
		for _, entry := range entries {
			if entry.IsDir() { continue }
			if err := printTail(filepath.Join(logDir, entry.Name()), o.tail); err != nil { return err }
		}
		return nil
	}
	for _, service := range o.services {
		if err := printTail(filepath.Join(logDir, service+".log"), o.tail); err != nil { return err }
	}
	return nil
}

func cmdRm(o opts) error {
	p, err := load(o)
	if err == nil && projectNeedsVMLab(p) {
		return runVMLabCompose(o, p, "rm")
	}
	// Native Termux components are ordinary supervised processes rather than
	// OCI containers; removing them is the same lifecycle operation as down.
	return cmdDown(o)
}

func printTail(path, count string) error {
	data, err := os.ReadFile(path)
	if err != nil { return err }
	if count == "" || count == "all" { _, err = os.Stdout.Write(data); return err }
	n, err := strconv.Atoi(count)
	if err != nil || n < 0 { return fmt.Errorf("invalid --tail value %q", count) }
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if n < len(lines) { lines = lines[len(lines)-n:] }
	_, err = fmt.Fprintln(os.Stdout, strings.Join(lines, "\n"))
	return err
}

func stateDir(o opts) string { return filepath.Join(o.data, "projects", o.project) }

func safeName(s string) string {
	return strings.NewReplacer("/", "_", ":", "_", "@", "_").Replace(s)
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
	if projectNeedsVMLab(p) {
		return runVMLabCompose(o, p, "up")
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
	parts := strings.SplitN(o.arch, "/", 2)
	if len(parts) != 2 {
		return fmt.Errorf("platform must be OS/ARCH")
	}
	reg, err := oci.NewRegistry(layout, oci.PullOptions{PlatformOS: parts[0], PlatformArchitecture: parts[1],
		MaxBlobBytes: 2 << 30, MaxTotalBytes: 6 << 30})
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
		if skip := unsupported(s, v); skip != "" {
			fmt.Printf("BLOCK %-18s %s\n", name, skip)
			blocked = append(blocked, name+": "+skip)
			continue
		}
		spec, err := prepare(o, layout, reg, prootBin, feat, s)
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

func prepare(o opts, layout *oci.Layout, reg *oci.Registry, prootBin string, feat runner.Features, s *compose.Service) (svc.Spec, error) {
	var spec svc.Spec
	cache := filepath.Join(o.data, "images", safeName(s.Image)+".json")
	var res oci.PullResult
	if b, err := os.ReadFile(cache); err == nil && !o.pull {
		if json.Unmarshal(b, &res) != nil {
			res = oci.PullResult{}
		}
	}
	if len(res.Layers) == 0 {
		var err error
		if res, err = reg.Pull(context.Background(), s.Image); err != nil {
			return spec, fmt.Errorf("pull %s: %w", s.Image, err)
		}
		_ = os.MkdirAll(filepath.Dir(cache), 0o755)
		b, _ := json.Marshal(res)
		_ = os.WriteFile(cache, b, 0o644)
	}
	img, err := runner.ReadImageConfig(layout, res.Config)
	if err != nil {
		return spec, err
	}
	rf := filepath.Join(o.data, "rootfs", safeName(s.Image))
	if err := runner.BuildRootfs(layout, res.Layers, rf); err != nil {
		return spec, err
	}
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
	if strings.Contains(s.Platform, "amd64") || strings.Contains(s.Platform, "x86") {
		qemu = "qemu-x86_64"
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
	if p, err := load(o); err == nil && projectNeedsVMLab(p) {
		return runVMLabCompose(o, p, "down")
	}
	if _, err := os.Stat(filepath.Join(stateDir(o), "vm-lab-project")); err == nil {
		if p, loadErr := load(o); loadErr == nil { return runVMLabCompose(o, p, "down") }
		return fmt.Errorf("VM Lab project is marked as installed, but its Compose files could not be loaded")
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
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("pid %d did not stop within 30s", pid)
}

func cmdPs(o opts) error {
	if p, err := load(o); err == nil && projectNeedsVMLab(p) {
		return runVMLabCompose(o, p, "ps")
	}
	if _, err := os.Stat(filepath.Join(stateDir(o), "vm-lab-project")); err == nil {
		if p, loadErr := load(o); loadErr == nil { return runVMLabCompose(o, p, "ps") }
		return fmt.Errorf("VM Lab project is marked as installed, but its Compose files could not be loaded")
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
