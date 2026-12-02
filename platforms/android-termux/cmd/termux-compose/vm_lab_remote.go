package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
	"github.com/moby/moby/v2/platforms/android-termux/compose"
)

const vmLabAPI = "http://127.0.0.1:2375"

type portForward struct {
	HostPort int `json:"hostPort"`
	GuestPort int `json:"guestPort"`
	Protocol string `json:"protocol"`
}

func vmLabEngineRoot() string {
	if root := os.Getenv("UMBREL_ENGINE_DATA_DIR"); root != "" {
		return root
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "termux-engine")
}

func savedBackendPath(o opts) string {
	return filepath.Join(stateDir(o), "backend.json")
}

func savedBackend(o opts) string {
	data, err := os.ReadFile(savedBackendPath(o))
	if err != nil { return "" }
	var state struct { Backend string `json:"backend"` }
	if json.Unmarshal(data, &state) != nil { return "" }
	return state.Backend
}

func savedVMBackend(o opts) bool { return savedBackend(o) == "vm-lab" }

func saveBackend(o opts, backend string) error {
	state := stateDir(o)
	if err := os.MkdirAll(state, 0700); err != nil { return err }
	data, _ := json.Marshal(map[string]string{"backend":backend})
	tmp := savedBackendPath(o)+".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil { return err }
	return os.Rename(tmp, savedBackendPath(o))
}

func saveVMBackend(o opts) error { return saveBackend(o, "vm-lab") }

func clearSavedBackend(o opts) {
	_ = os.Remove(savedBackendPath(o))
}

func serviceNeedsVMLab(service *compose.Service, platform string, qemuX86Available bool) (bool, string, error) {
	if len(service.Devices) > 0 {
		return false, "", fmt.Errorf("service %q requests Android host devices; VM Lab does not pass physical phone devices into the guest", service.Name)
	}
	if service.Privileged { return true, "privileged mode requires a guest kernel", nil }
	for _, volume := range service.Volumes {
		source, _, _ := strings.Cut(volume, ":")
		if strings.Contains(source, "docker.sock") { return true, "Docker socket is provided by the VM Lab guest", nil }
	}
	if len(service.Unsupported) > 0 { return true, "Compose fields handled by Docker Compose in VM Lab: "+strings.Join(service.Unsupported, ", "), nil }
	if service.Build { return true, "image build requires the guest Docker builder", nil }
	if service.Restart != "" && service.Restart != "no" { return true, "container restart policy requires Docker Engine in VM Lab", nil }
	if len(service.Ports) > 0 { return true, "published ports require VM Lab port forwarding", nil }
	if service.NetworkMode == "host" { return false, "", fmt.Errorf("service %q uses network_mode: host; VM Lab host networking is isolated from Android and cannot expose the app to the phone", service.Name) }
	if service.NetworkMode != "" && service.NetworkMode != "default" { return true, "custom network mode requires the guest Linux network stack", nil }
	if service.User != "" { return true, "container user switching is handled by Docker inside VM Lab", nil }
	if len(service.CapAdd) > 0 { return true, "Linux capabilities are handled by Docker inside VM Lab", nil }
	if platform == "linux/amd64" && !qemuX86Available { return true, "foreign architecture requires guest binfmt/QEMU support", nil }
	verdict := compose.Classify(service)
	if verdict.Tier == compose.Adapt || verdict.Tier == compose.Emulate {
		return true, strings.Join(verdict.Reasons, "; "), nil
	}
	return false, "", nil
}

// projectVMLabReason routes an entire Compose project as one unit if any
// service needs guest-kernel or full Docker Compose behavior. Splitting a
// dependency graph across host PRoot and guest Docker would break service DNS.
func projectVMLabReason(o opts, project *compose.Project) (bool, string, error) {
	if len(project.Unsupported) > 0 { return true, "project-level Docker resources require VM Lab: "+strings.Join(project.Unsupported, ", "), nil }
	defaultPlatform, err := normalizePlatform(o.arch)
	if err != nil { return false, "", err }
	_, qemuErr := exec.LookPath("qemu-x86_64")
	qemuAvailable := qemuErr == nil
	var reasons []string
	for _, service := range project.Services {
		if service.ConfigOnly { continue }
		platform, err := servicePlatform(service, defaultPlatform)
		if err != nil { return false, "", fmt.Errorf("service %s: %w", service.Name, err) }
		required, reason, err := serviceNeedsVMLab(service, platform, qemuAvailable)
		if err != nil { return false, "", err }
		if required { reasons = append(reasons, service.Name+": "+reason) }
	}
	if len(reasons) == 0 { return false, "", nil }
	return true, strings.Join(reasons, " | "), nil
}

func guestPath(hostPath, home string) (string, error) {
	absolute, err := filepath.Abs(hostPath)
	if err != nil { return "", err }
	home, err = filepath.Abs(home)
	if err != nil { return "", err }
	relative, err := filepath.Rel(home, absolute)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("path %q is outside the shared Termux home; VM Lab cannot mount it", hostPath)
	}
	if relative == "." { return "/mnt/termuxhome", nil }
	return "/mnt/termuxhome/" + filepath.ToSlash(relative), nil
}

func parseVMPort(raw string) (portForward, error) {
	var result portForward
	value := strings.TrimSpace(raw)
	parts := strings.Split(value, "/")
	if len(parts) > 2 { return result, fmt.Errorf("invalid port mapping %q", raw) }
	result.Protocol = "tcp"
	if len(parts) == 2 {
		result.Protocol = strings.ToLower(parts[1])
		if result.Protocol != "tcp" && result.Protocol != "udp" { return result, fmt.Errorf("port protocol %q is unsupported", result.Protocol) }
	}
	fields := strings.Split(parts[0], ":")
	var host, guest string
	switch len(fields) {
	case 2:
		host, guest = fields[0], fields[1]
	case 3:
		if fields[0] != "" && fields[0] != "127.0.0.1" && fields[0] != "0.0.0.0" && fields[0] != "::1" {
			return result, fmt.Errorf("host bind address %q cannot be exposed by VM Lab; only local phone access is allowed", fields[0])
		}
		host, guest = fields[1], fields[2]
	default:
		return result, fmt.Errorf("port mapping %q must explicitly specify host:guest ports", raw)
	}
	if strings.Contains(host, "-") || strings.Contains(guest, "-") { return result, fmt.Errorf("port ranges are not yet supported by VM Lab: %q", raw) }
	var err error
	result.HostPort, err = strconv.Atoi(host)
	if err != nil || result.HostPort < 1024 || result.HostPort > 65535 { return result, fmt.Errorf("host port in %q must be between 1024 and 65535", raw) }
	result.GuestPort, err = strconv.Atoi(guest)
	if err != nil || result.GuestPort < 1 || result.GuestPort > 65535 { return result, fmt.Errorf("guest port in %q must be between 1 and 65535", raw) }
	return result, nil
}

func appGatewayService(project *compose.Project) (string, int, bool, error) {
	var host, portText string
	// app-script renders the app_proxy marker into app-gateway.json and removes
	// that marker from the runtime Compose files passed to this adapter.
	if appDataDirectory := os.Getenv("APP_DATA_DIR"); appDataDirectory != "" {
		if data, err := os.ReadFile(filepath.Join(appDataDirectory, "app-gateway.json")); err == nil {
			var values map[string]any
			if err := json.Unmarshal(data, &values); err != nil { return "", 0, false, fmt.Errorf("read app-gateway.json: %w", err) }
			if value, ok := values["APP_HOST"]; ok { host = strings.TrimSpace(fmt.Sprint(value)) }
			if value, ok := values["APP_PORT"]; ok { portText = strings.TrimSpace(fmt.Sprint(value)) }
		} else if !os.IsNotExist(err) {
			return "", 0, false, fmt.Errorf("read app-gateway.json: %w", err)
		}
	}
	// Unit tests and standalone Compose projects can still declare app_proxy
	// directly, without going through Umbrel's app-script renderer.
	if host == "" && portText == "" && project != nil {
		if proxy := project.Services["app_proxy"]; proxy != nil {
			host = strings.TrimSpace(proxy.Environment["APP_HOST"])
			portText = strings.TrimSpace(proxy.Environment["APP_PORT"])
		}
	}
	if host == "" && portText == "" { return "", 0, false, nil }
	if host == "" || portText == "" { return "", 0, false, fmt.Errorf("app gateway config must define both APP_HOST and APP_PORT for VM Lab routing") }
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1024 || port > 65535 {
		return "", 0, false, fmt.Errorf("app gateway APP_PORT %q must be between 1024 and 65535 for local VM Lab forwarding", portText)
	}
	if host == "127.0.0.1" || host == "localhost" {
		return "", 0, false, fmt.Errorf("app gateway APP_HOST %q is a host-loopback target, not a guest Compose service", host)
	}
	if project != nil {
		for name := range project.Services {
			if name == host { return name, port, true, nil }
		}
	}
	return "", 0, false, fmt.Errorf("app gateway APP_HOST %q does not match a Compose service", host)
}

func hasHostPortMapping(service *compose.Service, port int) bool {
	for _, raw := range service.Ports {
		forward, err := parseVMPort(raw)
		if err == nil && forward.HostPort == port && forward.GuestPort == port && forward.Protocol == "tcp" { return true }
	}
	return false
}

func addAppGatewayPortToDocument(document *yaml.Node, project *compose.Project) error {
	serviceName, port, enabled, err := appGatewayService(project)
	if err != nil || !enabled { return err }
	if len(document.Content) == 0 { return fmt.Errorf("empty Compose document") }
	root := document.Content[0]
	var services *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "services" { services = root.Content[i+1]; break }
	}
	if services == nil || services.Kind != yaml.MappingNode { return fmt.Errorf("Compose document has no services mapping") }
	var target *yaml.Node
	for i := 0; i+1 < len(services.Content); i += 2 {
		if services.Content[i].Value == serviceName { target = services.Content[i+1]; break }
	}
	if target == nil || target.Kind != yaml.MappingNode { return fmt.Errorf("app_proxy APP_HOST service %q is missing from rendered Compose", serviceName) }
	if hasHostPortMapping(project.Services[serviceName], port) { return nil }
	var ports *yaml.Node
	for i := 0; i+1 < len(target.Content); i += 2 {
		if target.Content[i].Value == "ports" { ports = target.Content[i+1]; break }
	}
	if ports == nil {
		ports = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		target.Content = append(target.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "ports"}, ports)
	} else if ports.Kind == yaml.ScalarNode {
		previous := ports.Value
		ports.Kind, ports.Tag, ports.Value = yaml.SequenceNode, "!!seq", ""
		ports.Content = append(ports.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: previous})
	}
	if ports.Kind != yaml.SequenceNode { return fmt.Errorf("service %q ports must be a YAML sequence for VM Lab routing", serviceName) }
	ports.Content = append(ports.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: fmt.Sprintf("%d:%d", port, port)})
	return nil
}

func projectPortForwards(project *compose.Project) ([]portForward, error) {
	byHost := map[int]portForward{}
	for _, service := range project.Services {
		for _, raw := range service.Ports {
			forward, err := parseVMPort(raw)
			if err != nil { return nil, fmt.Errorf("service %s: %w", service.Name, err) }
			if existing, ok := byHost[forward.HostPort]; ok && (existing.GuestPort != forward.GuestPort || existing.Protocol != forward.Protocol) {
				return nil, fmt.Errorf("host port %d is mapped to multiple guest ports", forward.HostPort)
			}
			byHost[forward.HostPort] = forward
		}
	}
	if _, port, enabled, err := appGatewayService(project); err != nil {
		return nil, err
	} else if enabled {
		forward := portForward{HostPort: port, GuestPort: port, Protocol: "tcp"}
		if existing, ok := byHost[port]; ok && existing != forward {
			return nil, fmt.Errorf("app_proxy port %d conflicts with an existing service port mapping", port)
		}
		byHost[port] = forward
	}
	out := make([]portForward, 0, len(byHost))
	for _, forward := range byHost { out = append(out, forward) }
	return out, nil
}

func ensureVMLabReady() error {
	ctx, cancel := context.WithTimeout(context.Background(), 22*time.Minute)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, vmLabAPI+"/vm-lab/start", nil)
	if err != nil { return err }
	client := &http.Client{Timeout: 22*time.Minute}
	response, err := client.Do(request)
	if err != nil { return fmt.Errorf("VM Lab supervisor is not reachable at 127.0.0.1:2375; start the Umbrel Termux engine first: %w", err) }
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 32<<10))
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("VM Lab did not become ready (HTTP %d): %s", response.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func addVMLabPortForward(forward portForward) error {
	body, _ := json.Marshal(forward)
	request, err := http.NewRequest(http.MethodPost, vmLabAPI+"/vm-lab/forward", bytes.NewReader(body))
	if err != nil { return err }
	request.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Timeout: 8*time.Second}).Do(request)
	if err != nil { return fmt.Errorf("register VM Lab port %d: %w", forward.HostPort, err) }
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(response.Body, 8<<10))
		return fmt.Errorf("register VM Lab port %d failed (HTTP %d): %s", forward.HostPort, response.StatusCode, strings.TrimSpace(string(data)))
	}
	return nil
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func validateVMLabVolumes(project *compose.Project, workingDirectory, home string) error {
	for _, service := range project.Services {
		for _, volume := range service.Volumes {
			source, _, _ := strings.Cut(volume, ":")
			if source == "" || source == "/var/run/docker.sock" { continue }
			if filepath.IsAbs(source) {
				if _, err := guestPath(source, home); err != nil {
					return fmt.Errorf("service %s volume %q: %w", service.Name, volume, err)
				}
				continue
			}
			// Simple names are Docker-managed named volumes. Relative paths are
			// host bind mounts and must resolve under the shared Termux home.
			if source == "." || strings.HasPrefix(source, "./") || strings.HasPrefix(source, "../") || strings.Contains(source, string(os.PathSeparator)) {
				if _, err := guestPath(filepath.Join(workingDirectory, source), home); err != nil {
					return fmt.Errorf("service %s volume %q: %w", service.Name, volume, err)
				}
			}
		}
	}
	return nil
}

func createVMLabComposeFile(o opts, project *compose.Project, home string) (string, func(), error) {
	var sources [][]byte
	for _, file := range o.files {
		hostFile := file
		if !filepath.IsAbs(hostFile) { hostFile = filepath.Join(o.projectDirectory, hostFile) }
		if o.projectDirectory == "" && !filepath.IsAbs(file) {
			cwd, err := os.Getwd()
			if err != nil { return "", nil, err }
			hostFile = filepath.Join(cwd, file)
		}
		data, err := os.ReadFile(hostFile)
		if err != nil { return "", nil, fmt.Errorf("read Compose file %s: %w", file, err) }
		sources = append(sources, data)
	}
	rendered, err := compose.Render(sources, envMap())
	if err != nil { return "", nil, fmt.Errorf("render merged Compose project for VM Lab: %w", err) }
	var document yaml.Node
	if err := yaml.Unmarshal(rendered, &document); err != nil { return "", nil, err }
	if len(document.Content) == 0 { return "", nil, fmt.Errorf("rendered Compose document is empty") }
	root := document.Content[0]
	var services *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "services" { services = root.Content[i+1]; break }
	}
	if services == nil || services.Kind != yaml.MappingNode { return "", nil, fmt.Errorf("rendered Compose document has no services mapping") }
	if err := addAppGatewayPortToDocument(&document, project); err != nil { return "", nil, err }
	for i := 0; i+1 < len(services.Content); {
		name := services.Content[i].Value
		if service, ok := project.Services[name]; ok && (service.ConfigOnly || name == "app_proxy") {
			services.Content = append(services.Content[:i], services.Content[i+2:]...)
			continue
		}
		i += 2
	}
	if len(services.Content) == 0 { return "", nil, fmt.Errorf("all services are Umbrel config-only entries; nothing can run in VM Lab") }
	rootDir := filepath.Join(vmLabEngineRoot(), "vm-lab", "compose-tmp")
	if _, err := guestPath(rootDir, home); err != nil { return "", nil, fmt.Errorf("VM Lab temporary Compose directory: %w", err) }
	if err := os.MkdirAll(rootDir, 0700); err != nil { return "", nil, err }
	file, err := os.CreateTemp(rootDir, "compose-*.yml")
	if err != nil { return "", nil, err }
	name := file.Name()
	if err := file.Chmod(0644); err != nil { file.Close(); os.Remove(name); return "", nil, err }
	if _, err := file.Write(renderedDocument(&document)); err != nil { file.Close(); os.Remove(name); return "", nil, err }
	if err := file.Sync(); err != nil { file.Close(); os.Remove(name); return "", nil, err }
	if err := file.Close(); err != nil { os.Remove(name); return "", nil, err }
	return name, func() { _ = os.Remove(name) }, nil
}

func renderedDocument(document *yaml.Node) []byte {
	data, err := yaml.Marshal(document)
	if err != nil { return nil }
	return data
}

func vmLabCompose(o opts, project *compose.Project, action string) error {
	home, err := os.UserHomeDir()
	if err != nil { return err }
	workingDirectory := o.projectDirectory
	if workingDirectory == "" {
		workingDirectory, err = os.Getwd()
		if err != nil { return err }
	}
	guestWorkingDirectory, err := guestPath(workingDirectory, home)
	if err != nil { return fmt.Errorf("VM Lab project directory: %w", err) }
	if project != nil {
		if err := validateVMLabVolumes(project, workingDirectory, home); err != nil { return err }
	}

	var forwards []portForward
	if action == "up" {
		forwards, err = projectPortForwards(project)
		if err != nil { return err }
	}
	composeFile := ""
	cleanupCompose := func() {}
	if project != nil {
		composeFile, cleanupCompose, err = createVMLabComposeFile(o, project, home)
		if err != nil { return err }
		defer cleanupCompose()
	}
	if err := ensureVMLabReady(); err != nil { return err }
	if action == "up" {
		for _, forward := range forwards {
			if err := addVMLabPortForward(forward); err != nil { return err }
		}
	}
	key := filepath.Join(vmLabEngineRoot(), "vm-lab", "ssh", "id_ed25519")
	if _, err := os.Stat(key); err != nil { return fmt.Errorf("VM Lab SSH key is missing at %s; guest provisioning did not finish", key) }

	var lines []string
	lines = append(lines, "set -eu", "export HOME=/home/umbrel", "export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "export USER=umbrel")
	for _, entry := range os.Environ() {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || name == "" { continue }
		switch name {
		case "HOME", "PATH", "PWD", "OLDPWD", "PREFIX", "TMPDIR", "TMP", "TEMP", "ANDROID_DATA", "ANDROID_ROOT", "LD_PRELOAD", "LD_LIBRARY_PATH", "SHELL", "USER", "LOGNAME":
			continue
		}
		value = strings.ReplaceAll(value, home+string(os.PathSeparator), "/mnt/termuxhome/")
		if value == home { value = "/mnt/termuxhome" }
		lines = append(lines, "export "+name+"="+shellQuote(value))
	}
	lines = append(lines, "cd "+shellQuote(guestWorkingDirectory))
	var args []string
	args = append(args, "docker", "compose", "--project-name", o.project)
	if composeFile != "" {
		guestFile, err := guestPath(composeFile, home)
		if err != nil { return fmt.Errorf("generated VM Lab Compose file: %w", err) }
		args = append(args, "--file", guestFile)
		args = append(args, "--project-directory", guestWorkingDirectory)
	} else {
		for _, file := range o.files {
			hostFile := file
			if !filepath.IsAbs(hostFile) { hostFile = filepath.Join(workingDirectory, hostFile) }
			guestFile, err := guestPath(hostFile, home)
			if err != nil { return fmt.Errorf("Compose file %s: %w", file, err) }
			args = append(args, "--file", guestFile)
		}
	}
	if o.envFile != "" {
		envFile, err := guestPath(o.envFile, home)
		if err != nil { return fmt.Errorf("Compose env file: %w", err) }
		args = append(args, "--env-file", envFile)
	}
	for _, profile := range o.profiles { args = append(args, "--profile", profile) }
	switch action {
	case "up":
		args = append(args, "up")
		if o.detach { args = append(args, "--detach") }
		if o.build { args = append(args, "--build") }
		if o.removeOrphans { args = append(args, "--remove-orphans") }
	case "pull":
		args = append(args, "pull")
	case "down":
		args = append(args, "down")
		if o.removeOrphans { args = append(args, "--remove-orphans") }
	case "rm":
		args = append(args, "rm")
		if o.force { args = append(args, "--force") }
		if o.stop { args = append(args, "--stop") }
	case "ps":
		args = append(args, "ps")
	case "logs":
		args = append(args, "logs", "--tail", strconv.Itoa(o.tailLines))
	default:
		return fmt.Errorf("unsupported VM Lab Compose action %q", action)
	}
	args = append(args, o.positional...)
	quoted := make([]string, len(args))
	for i, arg := range args { quoted[i] = shellQuote(arg) }
	lines = append(lines, "exec "+strings.Join(quoted, " "))

	sshArgs := []string{"-T", "-i", key, "-p", "2222", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "umbrel@127.0.0.1", "bash -s"}
	command := exec.Command("ssh", sshArgs...)
	command.Stdin = strings.NewReader(strings.Join(lines, "\n")+"\n")
	command.Stdout, command.Stderr = os.Stdout, os.Stderr
	if err := command.Run(); err != nil { return fmt.Errorf("VM Lab Compose %s failed: %w", action, err) }
	return nil
}
