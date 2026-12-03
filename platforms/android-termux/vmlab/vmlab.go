package vmlab

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	defaultImageURL         = "https://cdimage.debian.org/cdimage/cloud/trixie/daily/latest/debian-13-genericcloud-arm64-daily.qcow2"
	defaultImageManifestURL = "https://cdimage.debian.org/cdimage/cloud/trixie/daily/latest/SHA512SUMS"
	dockerGuestAddr         = "127.0.0.1:2376"
	defaultRAMMiB           = 1024
	defaultCPUs             = 2
	defaultDiskGiB          = 12
)

type Config struct {
	Root         string
	Home         string
	QEMU         string
	QEMUImg      string
	FirmwareCode string
	FirmwareVars string
	ImageURL     string
	ImageSHA256  string
	RAMMiB       int
	CPUs         int
	DiskGiB      int
	BootTimeout  time.Duration
	Logger       *log.Logger
}

type Status struct {
	Ready     bool      `json:"ready"`
	Starting  bool      `json:"starting"`
	PID       int       `json:"pid,omitempty"`
	Backend   string    `json:"backend"`
	Guest     string    `json:"guest"`
	DockerAPI string    `json:"dockerApi"`
	SSH       string    `json:"ssh"`
	HomeShare string    `json:"homeShare"`
	LastError string    `json:"lastError,omitempty"`
	StartedAt time.Time `json:"startedAt,omitempty"`
}

type Lab struct {
	cfg         Config
	mu          sync.RWMutex
	cmd         *exec.Cmd
	done        chan struct{}
	ready       bool
	starting    bool
	lastErr     error
	started     time.Time
	forwards    map[int]int
	qmpPath     string
	forwardPath string
	pidPath     string
	startedPath string
	lockPath    string
	serialPath  string
	dockerProxy http.Handler
}

func New(cfg Config) (*Lab, error) {
	if cfg.Root == "" {
		return nil, errors.New("VM Lab root directory is required")
	}
	root, err := filepath.Abs(cfg.Root)
	if err != nil {
		return nil, err
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	home := cfg.Home
	if home == "" {
		home = os.Getenv("UMBREL_DATA_DIR")
	}
	if home == "" {
		home = filepath.Join(userHome, "umbrel-data")
	}
	home, err = filepath.Abs(home)
	if err != nil {
		return nil, err
	}
	userHome, err = filepath.Abs(userHome)
	if err != nil {
		return nil, err
	}
	// Never export the whole Termux home into the guest. The VM Lab receives
	// only Umbrel's managed data tree; SSH keys and unrelated Termux files stay private.
	if home == string(filepath.Separator) || filepath.Clean(home) == filepath.Clean(userHome) {
		return nil, errors.New("VM Lab share must be a dedicated Umbrel data directory, not the filesystem root or Termux home")
	}
	if strings.ContainsAny(home, ",\r\n\t ") {
		return nil, fmt.Errorf("VM Lab data path cannot contain commas, whitespace or newlines: %q", home)
	}
	if err := os.MkdirAll(home, 0700); err != nil {
		return nil, fmt.Errorf("create Umbrel data share: %w", err)
	}
	resolvedHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		return nil, fmt.Errorf("resolve VM Lab data share: %w", err)
	}
	resolvedUserHome, err := filepath.EvalSymlinks(userHome)
	if err != nil {
		return nil, fmt.Errorf("resolve Termux HOME: %w", err)
	}
	resolvedRelative, err := filepath.Rel(resolvedUserHome, resolvedHome)
	if err != nil || resolvedRelative == "." || resolvedRelative == ".." ||
		strings.HasPrefix(resolvedRelative, ".."+string(filepath.Separator)) || filepath.IsAbs(resolvedRelative) {
		return nil, errors.New("VM Lab data share resolves outside Termux HOME; symlink escapes are forbidden")
	}
	home = resolvedHome
	if cfg.QEMU == "" {
		cfg.QEMU = os.Getenv("UMBREL_QEMU_SYSTEM_AARCH64")
	}
	if cfg.QEMU == "" {
		cfg.QEMU = "qemu-system-aarch64"
	}
	if cfg.QEMUImg == "" {
		cfg.QEMUImg = os.Getenv("UMBREL_QEMU_IMG")
	}
	if cfg.QEMUImg == "" {
		cfg.QEMUImg = "qemu-img"
	}
	if cfg.ImageURL == "" {
		cfg.ImageURL = defaultImageURL
	}
	// The official Debian daily image is verified against its adjacent SHA512SUMS manifest.
	// ImageSHA256 remains an optional override for explicitly pinned custom images.
	if cfg.RAMMiB == 0 {
		cfg.RAMMiB = defaultRAMMiB
	}
	if cfg.CPUs == 0 {
		cfg.CPUs = defaultCPUs
	}
	if cfg.DiskGiB == 0 {
		cfg.DiskGiB = defaultDiskGiB
	}
	if cfg.BootTimeout == 0 {
		cfg.BootTimeout = 20 * time.Minute
	}
	if cfg.RAMMiB < 768 || cfg.RAMMiB > 2048 {
		return nil, errors.New("VM Lab RAM must be between 768 and 2048 MiB")
	}
	if cfg.CPUs < 1 || cfg.CPUs > 4 {
		return nil, errors.New("VM Lab vCPU count must be between 1 and 4")
	}
	if cfg.DiskGiB < 8 || cfg.DiskGiB > 64 {
		return nil, errors.New("VM Lab disk must be between 8 and 64 GiB")
	}
	if cfg.ImageSHA256 != "" {
		if len(cfg.ImageSHA256) != 64 {
			return nil, errors.New("VM Lab image SHA-256 must contain 64 hexadecimal characters")
		}
		if _, err := hex.DecodeString(cfg.ImageSHA256); err != nil {
			return nil, errors.New("VM Lab image SHA-256 is not hexadecimal")
		}
	}
	parsed, err := url.Parse(cfg.ImageURL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return nil, errors.New("VM Lab base image must use an HTTPS URL")
	}
	if cfg.Logger == nil {
		cfg.Logger = log.New(os.Stderr, "[vm-lab] ", log.LstdFlags)
	}
	cfg.Root, cfg.Home = root, home
	for _, dir := range []string{root, filepath.Join(root, "images"), filepath.Join(root, "runtime"), filepath.Join(root, "ssh"), filepath.Join(root, "logs")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, fmt.Errorf("create VM Lab directory %s: %w", dir, err)
		}
	}
	target, _ := url.Parse("http://" + dockerGuestAddr)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		http.Error(w, "VM Lab Docker guest is not ready: "+err.Error(), http.StatusServiceUnavailable)
	}
	lab := &Lab{
		cfg:         cfg,
		forwards:    make(map[int]int),
		dockerProxy: proxy,
		qmpPath:     filepath.Join(root, "runtime", "qmp.sock"),
		forwardPath: filepath.Join(root, "runtime", "forwards.json"),
		pidPath:     filepath.Join(root, "runtime", "qemu.pid"),
		startedPath: filepath.Join(root, "runtime", "started-at"),
		lockPath:    filepath.Join(root, "runtime", "vm-lab.lock"),
		serialPath:  filepath.Join(root, "logs", "guest-serial.log"),
	}
	if data, readErr := os.ReadFile(lab.forwardPath); readErr == nil {
		if err := json.Unmarshal(data, &lab.forwards); err != nil {
			return nil, fmt.Errorf("read VM Lab port-forward state: %w", err)
		}
	}
	return lab, nil
}

func (l *Lab) withProcessLock() (func(), error) {
	file, err := os.OpenFile(l.lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("lock VM Lab lifecycle: %w", err)
	}
	return func() { _ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN); _ = file.Close() }, nil
}
func (l *Lab) readPID() int {
	data, err := os.ReadFile(l.pidPath)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		return 0
	}
	return pid
}
func (l *Lab) guestProcessAlive(pid int) bool {
	if pid <= 1 || syscall.Kill(pid, 0) != nil {
		return false
	}
	commandLine, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err == nil && !strings.Contains(string(commandLine), l.qmpPath) {
		return false
	}
	return true
}
func (l *Lab) writePID(pid int) error {
	if pid <= 1 {
		return errors.New("invalid QEMU process id")
	}
	tmp := l.pidPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(pid)+"\n"), 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, l.pidPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	started := time.Now().UTC().Format(time.RFC3339Nano)
	if err := os.WriteFile(l.startedPath+".tmp", []byte(started+"\n"), 0600); err != nil {
		return err
	}
	if err := os.Rename(l.startedPath+".tmp", l.startedPath); err != nil {
		_ = os.Remove(l.startedPath + ".tmp")
		return err
	}
	return nil
}
func (l *Lab) clearPID(pid int) {
	if pid > 1 && l.readPID() != pid {
		return
	}
	_ = os.Remove(l.pidPath)
	_ = os.Remove(l.startedPath)
}
func (l *Lab) readStartedAt() time.Time {
	data, err := os.ReadFile(l.startedPath)
	if err != nil {
		return time.Time{}
	}
	value, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data)))
	if err != nil {
		return time.Time{}
	}
	return value
}
func (l *Lab) waitGuestExit(ctx context.Context, pid int, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for l.guestProcessAlive(pid) {
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return false
		case <-ticker.C:
		}
	}
	return true
}
func (l *Lab) dockerAPIReady() bool {
	client := &http.Client{Timeout: 1500 * time.Millisecond}
	response, err := client.Get("http://" + dockerGuestAddr + "/_ping")
	if err != nil {
		return false
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 32))
	return response.StatusCode == http.StatusOK && strings.TrimSpace(string(body)) == "OK"
}

func (l *Lab) imagePaths() (string, string) {
	// Keep all previous images and overlays untouched as recovery backups.
	return filepath.Join(l.cfg.Root, "images", "debian-13-genericcloud-arm64-base.qcow2"),
		filepath.Join(l.cfg.Root, "images", "vm-lab-genericcloud-termux-v2.qcow2")
}

func (l *Lab) preparedImagePath(source string) string {
	return strings.TrimSuffix(source, ".qcow2") + "-termux-v2.raw"
}

func patchTermuxFstab(content string) (string, bool) {
	lines := strings.Split(content, "\n")
	filtered := make([]string, 0, len(lines))
	changed := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			filtered = append(filtered, line)
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) >= 2 && fields[1] == "/boot/efi" {
			// QEMU boots the guest kernel directly; no EFI system partition
			// is needed. growroot may consume the EFI partition when expanding
			// the root filesystem, so retaining this mount blocks systemd.
			changed = true
			continue
		}
		filtered = append(filtered, line)
	}
	return strings.Join(filtered, "\n"), changed
}

func largestGPTPartition(imagePath string) (uint64, uint64, error) {
	file, err := os.Open(imagePath)
	if err != nil {
		return 0, 0, err
	}
	defer file.Close()

	header := make([]byte, 512)
	if _, err := file.ReadAt(header, 512); err != nil {
		return 0, 0, fmt.Errorf("read GPT header: %w", err)
	}
	if string(header[:8]) != "EFI PART" {
		return 0, 0, errors.New("Debian image has no valid GPT partition table")
	}
	entriesLBA := binary.LittleEndian.Uint64(header[72:80])
	entryCount := binary.LittleEndian.Uint32(header[80:84])
	entrySize := binary.LittleEndian.Uint32(header[84:88])
	if entryCount == 0 || entryCount > 4096 || entrySize < 128 || entrySize > 1024 {
		return 0, 0, errors.New("Debian image GPT partition table has invalid dimensions")
	}
	tableSize := uint64(entryCount) * uint64(entrySize)
	if tableSize > 4<<20 {
		return 0, 0, errors.New("Debian image GPT partition table exceeds safety limit")
	}
	table := make([]byte, int(tableSize))
	if _, err := file.ReadAt(table, int64(entriesLBA)*512); err != nil {
		return 0, 0, fmt.Errorf("read GPT partition entries: %w", err)
	}

	var bestStart, bestCount uint64
	for i := uint32(0); i < entryCount; i++ {
		entry := table[int(i*entrySize):int((i+1)*entrySize)]
		if strings.Trim(string(entry[:16]), "\x00") == "" {
			continue
		}
		start := binary.LittleEndian.Uint64(entry[32:40])
		end := binary.LittleEndian.Uint64(entry[40:48])
		if end < start {
			continue
		}
		count := end - start + 1
		if count > bestCount {
			bestStart, bestCount = start, count
		}
	}
	if bestCount == 0 {
		return 0, 0, errors.New("Debian image has no usable root partition")
	}
	// Debian cloud images align partitions to 1 MiB; larger dd blocks avoid
	// millions of tiny 512-byte operations on Android shared storage.
	if bestStart%2048 != 0 || bestCount%2048 != 0 {
		return 0, 0, errors.New("Debian root partition is not aligned to 1 MiB")
	}
	return bestStart, bestCount, nil
}

func runImageCommand(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return nil
}

func sha256File(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (l *Lab) prepareBaseImage(ctx context.Context, source string) (string, error) {
	prepared := l.preparedImagePath(source)
	marker := prepared + ".source.sha256"
	sourceHash, err := sha256File(source)
	if err != nil {
		return "", fmt.Errorf("hash verified Debian base image: %w", err)
	}
	if markerData, err := os.ReadFile(marker); err == nil && strings.TrimSpace(string(markerData)) == sourceHash {
		if info, statErr := os.Stat(prepared); statErr == nil && info.Size() > 0 {
			return prepared, nil
		}
	}

	if _, err := exec.LookPath("debugfs"); err != nil {
		return "", errors.New("debugfs not found; install e2fsprogs in Termux to prepare the Debian VM image")
	}
	if _, err := exec.LookPath("dd"); err != nil {
		return "", errors.New("dd not found; install coreutils in Termux to prepare the Debian VM image")
	}

	tempDir, err := os.MkdirTemp(filepath.Dir(source), ".vmlab-image-prepare-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tempDir)
	raw := filepath.Join(tempDir, "disk.raw")
	rootfs := filepath.Join(tempDir, "rootfs.img")
	fstabSource := filepath.Join(tempDir, "fstab.source")
	fstabPatched := filepath.Join(tempDir, "fstab.patched")

	if err := runImageCommand(ctx, l.cfg.QEMUImg, "convert", "-O", "raw", "-S", "4096", source, raw); err != nil {
		return "", fmt.Errorf("convert Debian image for offline fstab preparation: %w", err)
	}
	start, count, err := largestGPTPartition(raw)
	if err != nil {
		return "", err
	}
	if err := runImageCommand(ctx, "dd", "if="+raw, "of="+rootfs, "bs=1M", "skip="+strconv.FormatUint(start/2048, 10), "count="+strconv.FormatUint(count/2048, 10), "conv=sparse", "status=none"); err != nil {
		return "", fmt.Errorf("extract Debian root partition for fstab preparation: %w", err)
	}
	if err := runImageCommand(ctx, "debugfs", "-R", "dump /etc/fstab "+fstabSource, rootfs); err != nil {
		return "", fmt.Errorf("read Debian /etc/fstab: %w", err)
	}
	fstabData, err := os.ReadFile(fstabSource)
	if err != nil {
		return "", err
	}
	patchedFstab, changed := patchTermuxFstab(string(fstabData))
	if changed {
		if err := os.WriteFile(fstabPatched, []byte(patchedFstab), 0600); err != nil {
			return "", err
		}
		for _, args := range [][]string{
			{"-w", "-R", "rm /etc/fstab", rootfs},
			{"-w", "-R", "write " + fstabPatched + " /etc/fstab", rootfs},
			{"-w", "-R", "set_inode_field /etc/fstab mode 0100644", rootfs},
			{"-w", "-R", "set_inode_field /etc/fstab uid 0", rootfs},
			{"-w", "-R", "set_inode_field /etc/fstab gid 0", rootfs},
		} {
			if err := runImageCommand(ctx, "debugfs", args...); err != nil {
				return "", fmt.Errorf("patch Debian /etc/fstab for Termux: %w", err)
			}
		}
		if err := runImageCommand(ctx, "dd", "if="+rootfs, "of="+raw, "bs=1M", "seek="+strconv.FormatUint(start/2048, 10), "conv=notrunc,sparse", "status=none"); err != nil {
			return "", fmt.Errorf("write patched Debian root partition: %w", err)
		}
	}

	preparedTmp := prepared + ".tmp"
	_ = os.Remove(preparedTmp)
	if err := os.Rename(raw, preparedTmp); err != nil {
		return "", err
	}
	if err := os.Rename(preparedTmp, prepared); err != nil {
		_ = os.Remove(preparedTmp)
		return "", err
	}
	if err := os.Chmod(prepared, 0600); err != nil {
		return "", err
	}
	if err := os.WriteFile(marker, []byte(sourceHash+"\n"), 0600); err != nil {
		return "", fmt.Errorf("save prepared Debian image marker: %w", err)
	}
	l.cfg.Logger.Printf("prepared Debian ARM64 base image for Termux (unused EFI fstab mount removed)")
	return prepared, nil
}

func firstFile(candidates []string) (string, error) {
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		info, err := os.Stat(candidate)
		if err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			return candidate, nil
		}
	}
	return "", errors.New("no readable candidate was found")
}

func (l *Lab) firmwarePaths() (string, string, error) {
	prefix := os.Getenv("PREFIX")
	if prefix == "" {
		prefix = "/data/data/com.termux/files/usr"
	}
	code, err := firstFile([]string{
		l.cfg.FirmwareCode,
		filepath.Join(prefix, "share/qemu/edk2-aarch64-code.fd"),
		filepath.Join(prefix, "share/AAVMF/AAVMF_CODE.fd"),
		filepath.Join(prefix, "share/edk2/aarch64/QEMU_EFI.fd"),
	})
	if err != nil {
		return "", "", fmt.Errorf("ARM64 UEFI code firmware missing: %w", err)
	}
	vars, err := firstFile([]string{
		l.cfg.FirmwareVars,
		filepath.Join(prefix, "share/qemu/edk2-aarch64-vars.fd"),
		// Termux QEMU packages the matching 64 MiB ARM variable store under
		// edk2-arm-vars.fd; the 768 KiB EDK2 AAVMF fallback is not compatible
		// with the 64 MiB pflash code image above.
		filepath.Join(prefix, "share/qemu/edk2-arm-vars.fd"),
		filepath.Join(prefix, "share/AAVMF/AAVMF_VARS.fd"),
		filepath.Join(prefix, "share/edk2/aarch64/QEMU_VARS.fd"),
	})
	if err != nil {
		return "", "", fmt.Errorf("ARM64 UEFI variables firmware missing: %w", err)
	}
	codeInfo, codeErr := os.Stat(code)
	varsInfo, varsErr := os.Stat(vars)
	if codeErr != nil || varsErr != nil || codeInfo.Size() != varsInfo.Size() {
		return "", "", fmt.Errorf("ARM64 UEFI pflash code/vars size mismatch: code=%s vars=%s", code, vars)
	}
	return code, vars, nil
}

func verifySHA256(path, expected string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return err
	}
	if fmt.Sprintf("%x", hash.Sum(nil)) != strings.ToLower(expected) {
		return errors.New("SHA-256 mismatch")
	}
	return nil
}

func fetchHTTPS(ctx context.Context, source string, limit int64) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return errors.New("VM Lab download redirected away from HTTPS")
		}
		if len(via) >= 5 {
			return errors.New("too many VM Lab download redirects")
		}
		return nil
	}}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %s", response.Status)
	}
	if response.ContentLength > limit {
		return nil, errors.New("VM Lab download exceeds size limit")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("VM Lab download exceeds size limit")
	}
	return data, nil
}

func (l *Lab) expectedImageSHA512(ctx context.Context) (string, error) {
	manifestURL := defaultImageManifestURL
	if parsed, err := url.Parse(l.cfg.ImageURL); err == nil {
		parsed.Path = filepath.ToSlash(filepath.Join(filepath.Dir(parsed.Path), "SHA512SUMS"))
		parsed.RawQuery, parsed.Fragment = "", ""
		manifestURL = parsed.String()
	}
	data, err := fetchHTTPS(ctx, manifestURL, 2<<20)
	if err != nil {
		return "", fmt.Errorf("download Debian SHA512SUMS manifest: %w", err)
	}
	imageName := filepath.Base(l.cfg.ImageURL)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == imageName {
			if len(fields[0]) != 128 {
				return "", errors.New("Debian SHA512SUMS contains an invalid digest")
			}
			if _, err := hex.DecodeString(fields[0]); err != nil {
				return "", errors.New("Debian SHA512SUMS contains a non-hexadecimal digest")
			}
			return strings.ToLower(fields[0]), nil
		}
	}
	return "", fmt.Errorf("Debian SHA512SUMS does not contain %s", imageName)
}

func verifySHA512(path, expected string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	hash := sha512.New()
	if _, err := io.Copy(hash, file); err != nil {
		return err
	}
	if fmt.Sprintf("%x", hash.Sum(nil)) != strings.ToLower(expected) {
		return errors.New("SHA-512 mismatch")
	}
	return nil
}

func (l *Lab) downloadBase(ctx context.Context, destination string) error {
	checksumPath := destination + ".sha512"
	var expectedSHA512 string
	if l.cfg.ImageSHA256 != "" {
		if err := verifySHA256(destination, l.cfg.ImageSHA256); err == nil {
			return nil
		}
	} else if checksum, err := os.ReadFile(checksumPath); err == nil {
		expectedSHA512 = strings.TrimSpace(string(checksum))
		if len(expectedSHA512) == 128 && verifySHA512(destination, expectedSHA512) == nil {
			return nil
		}
	}
	if l.cfg.ImageSHA256 == "" {
		var err error
		expectedSHA512, err = l.expectedImageSHA512(ctx)
		if err != nil {
			return err
		}
	}

	tmp := destination + ".download"
	_ = os.Remove(tmp)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, l.cfg.ImageURL, nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 20 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return errors.New("VM Lab image download redirected away from HTTPS")
		}
		if len(via) >= 5 {
			return errors.New("too many VM Lab image redirects")
		}
		return nil
	}}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("download Debian ARM64 cloud image: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("download Debian ARM64 cloud image: HTTP %s", response.Status)
	}
	if response.ContentLength > 2<<30 {
		return errors.New("VM Lab base image exceeds the 2 GiB safety limit")
	}
	file, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	written, copyErr := io.Copy(file, io.LimitReader(response.Body, (2<<30)+1))
	syncErr := file.Sync()
	closeErr := file.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return copyErr
	}
	if syncErr != nil {
		_ = os.Remove(tmp)
		return syncErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return closeErr
	}
	if written > 2<<30 {
		_ = os.Remove(tmp)
		return errors.New("VM Lab base image exceeds the 2 GiB safety limit")
	}
	if l.cfg.ImageSHA256 != "" {
		err = verifySHA256(tmp, l.cfg.ImageSHA256)
	} else {
		err = verifySHA512(tmp, expectedSHA512)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("Debian ARM64 image checksum verification failed: %w", err)
	}
	if err := os.Rename(tmp, destination); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if l.cfg.ImageSHA256 == "" {
		if err := os.WriteFile(checksumPath, []byte(expectedSHA512+"\n"), 0600); err != nil {
			return fmt.Errorf("save Debian image checksum: %w", err)
		}
	}
	return nil
}

func (l *Lab) ensureSSHKey(ctx context.Context) (string, error) {
	private := filepath.Join(l.cfg.Root, "ssh", "id_ed25519")
	public := private + ".pub"
	if _, err := os.Stat(private); err == nil {
		if _, err := os.Stat(public); err == nil {
			data, readErr := os.ReadFile(public)
			if readErr == nil {
				return strings.TrimSpace(string(data)), nil
			}
		}
	}
	_ = os.Remove(private)
	_ = os.Remove(public)
	cmd := exec.CommandContext(ctx, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", private, "-C", "umbrel-vm-lab")
	if output, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("create VM Lab SSH key (install openssh in Termux): %w: %s", err, strings.TrimSpace(string(output)))
	}
	if err := os.Chmod(private, 0600); err != nil {
		return "", err
	}
	data, err := os.ReadFile(public)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func (l *Lab) cloudInitUserData(publicKey string) string {
	lines := []string{
		"#cloud-config",
		"users:",
		"  - default",
		"  - name: umbrel",
		"    gecos: Umbrel VM Lab",
		"    groups: [sudo, docker]",
		"    shell: /bin/bash",
		"    lock_passwd: true",
		"    sudo: [\"ALL=(ALL) NOPASSWD:ALL\"]",
		"    ssh_authorized_keys:",
		"      - " + publicKey,
		"ssh_pwauth: false",
		"disable_root: true",
		"package_update: true",
		"package_upgrade: false",
		// Some Debian cloud-image revisions retain an EFI mount in fstab whose
		// PARTUUID is absent from the resized qcow2 overlay. Remove that stale
		// optional boot mount on every boot, before local service provisioning.
		"bootcmd:",
		"  - sed -i '\\|[[:space:]]/boot/efi[[:space:]]|{s|^[^[:space:]]*|/dev/vda15|;s|defaults,umask=077|defaults,umask=077,nofail,x-systemd.device-timeout=5s|;}' /etc/fstab",
		"  - systemctl daemon-reload || true",
		"  - systemctl reset-failed boot-efi.mount local-fs.target || true",
		"  - systemctl start local-fs.target || true",
		"  - systemctl default || true",
		"packages:",
		"  - docker.io",
		"  - docker-compose",
		"  - qemu-user-binfmt",
		"  - socat",
		"  - openssh-server",
		"  - rsync",
		"write_files:",
		"  - path: /etc/systemd/system/docker.service.d/10-vm-lab.conf",
		"    permissions: \"0644\"",
		"    content: |",
		"      [Service]",
		"      ExecStart=",
		"      ExecStart=/usr/sbin/dockerd -H fd:// --containerd=/run/containerd/containerd.sock -H tcp://0.0.0.0:2375",
		"  - path: /etc/fstab",
		"    permissions: \"0644\"",
		"    append: true",
		"    content: |",
		"      termuxhome " + l.cfg.Home + " 9p trans=virtio,version=9p2000.L,cache=loose,nofail,_netdev 0 0",
		"runcmd:",
		// Repeat the fstab cleanup in the final stage as a recovery guard, then
		// mount the shared directory and enable the guest services.
		"  - sed -i '\\|[[:space:]]/boot/efi[[:space:]]|{s|^[^[:space:]]*|/dev/vda15|;s|defaults,umask=077|defaults,umask=077,nofail,x-systemd.device-timeout=5s|;}' /etc/fstab",
		"  - systemctl daemon-reload || true",
		"  - systemctl reset-failed boot-efi.mount local-fs.target || true",
		"  - systemctl start local-fs.target || true",
		"  - systemctl default || true",
		// Use plain shell-command scalars instead of YAML flow sequences. This
		// avoids cloud-init parsing failures on the Debian ARM64 guest.
		"  - mkdir -p " + l.cfg.Home,
		"  - mount -a",
		"  - mkdir -p /usr/libexec/docker/cli-plugins",
		"  - ln -sf /usr/bin/docker-compose /usr/libexec/docker/cli-plugins/docker-compose",
		"  - systemctl daemon-reload",
		"  - systemctl enable --now ssh",
		"  - systemctl enable --now docker",
	}
	return strings.Join(lines, "\n") + "\n"
}

func (l *Lab) createSeedISO(publicKey string) (string, error) {
	userData := l.cloudInitUserData(publicKey)
	// Validate every seed document before creating the boot media. NoCloud must
	// not need the guest NIC to be up before it can obtain its own network config.
	var parsedUserData map[string]any
	if err := yaml.Unmarshal([]byte(userData), &parsedUserData); err != nil {
		return "", fmt.Errorf("validate VM Lab cloud-init user-data: %w", err)
	}
	if _, ok := parsedUserData["runcmd"].([]any); !ok {
		return "", errors.New("validate VM Lab cloud-init user-data: runcmd must be a YAML sequence")
	}
	networkConfig := "version: 1\nconfig:\n  - type: physical\n    name: eth0\n    subnets:\n      - type: dhcp\n"
	var parsedNetworkConfig map[string]any
	if err := yaml.Unmarshal([]byte(networkConfig), &parsedNetworkConfig); err != nil {
		return "", fmt.Errorf("validate VM Lab cloud-init network-config: %w", err)
	}
	if _, ok := parsedNetworkConfig["config"].([]any); !ok {
		return "", errors.New("validate VM Lab cloud-init network-config: config must be a YAML sequence")
	}
	// A local CIDATA ISO removes the chicken-and-egg dependency in nocloud-net:
	// the guest can read metadata and DHCP configuration before it has networking.
	seedDir := filepath.Join(l.cfg.Root, "runtime", "cidata")
	if err := os.MkdirAll(seedDir, 0700); err != nil {
		return "", err
	}
	files := map[string]string{
		"user-data":      userData,
		"meta-data":      "instance-id: umbrel-vm-lab-09\nlocal-hostname: umbrel-vm-lab\n",
		"network-config": networkConfig,
	}
	for name, contents := range files {
		if err := os.WriteFile(filepath.Join(seedDir, name), []byte(contents), 0600); err != nil {
			return "", fmt.Errorf("write NoCloud %s: %w", name, err)
		}
	}
	seedISO := filepath.Join(l.cfg.Root, "runtime", "cidata.iso")
	tmpISO := seedISO + ".tmp"
	_ = os.Remove(tmpISO)
	cmd := exec.Command("xorriso",
		"-outdev", "stdio:"+tmpISO,
		"-volid", "cidata",
		"-map", filepath.Join(seedDir, "user-data"), "/user-data",
		"-map", filepath.Join(seedDir, "meta-data"), "/meta-data",
		"-map", filepath.Join(seedDir, "network-config"), "/network-config",
		"-commit", "-end",
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(tmpISO)
		return "", fmt.Errorf("create local NoCloud CIDATA image: %w: %s", err, strings.TrimSpace(string(output)))
	}
	if err := os.Rename(tmpISO, seedISO); err != nil {
		_ = os.Remove(tmpISO)
		return "", err
	}
	return seedISO, nil
}

func (l *Lab) ensureOverlay(ctx context.Context, base, overlay string) error {
	if _, err := os.Stat(overlay); errors.Is(err, os.ErrNotExist) {
		cmd := exec.CommandContext(ctx, l.cfg.QEMUImg, "create", "-f", "qcow2", "-F", "raw", "-b", base, overlay)
		if output, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("create shared VM Lab disk: %w: %s", err, strings.TrimSpace(string(output)))
		}
	}
	cmd := exec.CommandContext(ctx, l.cfg.QEMUImg, "resize", overlay, strconv.Itoa(l.cfg.DiskGiB)+"G")
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("resize shared VM Lab disk: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func (l *Lab) qemuArguments(code, vars, overlay, seedISO string) []string {
	args := []string{
		"-machine", "virt,accel=tcg",
		"-cpu", "max",
		"-smp", strconv.Itoa(l.cfg.CPUs),
		"-m", strconv.Itoa(l.cfg.RAMMiB),
		"-display", "none",
		"-monitor", "none",
		"-no-reboot",
		// The local CIDATA disk changes the UEFI device map. Explicitly keep the
		// Debian system disk first instead of falling back to the UEFI shell.
		"-boot", "order=c,menu=off",
		"-rtc", "base=utc",
		"-serial", "file:" + l.serialPath,
		"-qmp", "unix:" + l.qmpPath + ",server=on,wait=off",
		"-drive", "if=pflash,format=raw,readonly=on,file=" + code,
		"-drive", "if=pflash,format=raw,file=" + vars,
		"-drive", "if=none,id=labdisk,format=qcow2,file=" + overlay,
		"-device", "virtio-blk-device,drive=labdisk",
		"-drive", "if=none,id=cidata,format=raw,readonly=on,file=" + seedISO,
		"-device", "virtio-blk-device,drive=cidata",
		"-netdev", "user,id=net0,hostfwd=tcp:127.0.0.1:2222-:22,hostfwd=tcp:127.0.0.1:2376-:2375",
		"-device", "virtio-net-device,netdev=net0",
		"-virtfs", "local,path=" + l.cfg.Home + ",mount_tag=termuxhome,security_model=none,id=termuxhome",
		"-smbios", "type=1,serial=ds=nocloud",
	}
	shared := filepath.Join(l.cfg.Home, "storage", "shared")
	if info, err := os.Stat(shared); err == nil && info.IsDir() && !strings.ContainsAny(shared, ",\r\n") {
		args = append(args, "-virtfs", "local,path="+shared+",mount_tag=termuxshared,security_model=none,id=termuxshared")
	}
	return args
}

func (l *Lab) Start(ctx context.Context) error {
	l.mu.Lock()
	if l.starting {
		l.mu.Unlock()
		return errors.New("VM Lab is already starting")
	}
	l.starting = true
	l.lastErr = nil
	l.mu.Unlock()
	release, lockErr := l.withProcessLock()
	if lockErr != nil {
		l.mu.Lock()
		l.starting = false
		l.lastErr = lockErr
		l.mu.Unlock()
		return lockErr
	}
	defer release()
	pid := l.readPID()
	if pid > 1 && l.guestProcessAlive(pid) {
		l.mu.Lock()
		l.started = l.readStartedAt()
		l.mu.Unlock()
		err := l.waitDockerReady(ctx)
		if err == nil {
			err = l.ensureGuestNetwork(ctx)
		}
		l.mu.Lock()
		l.starting = false
		if err != nil {
			l.lastErr = err
			l.ready = false
		} else {
			l.lastErr = nil
			l.ready = true
		}
		l.mu.Unlock()
		return err
	}
	if pid > 1 {
		l.clearPID(pid)
	}
	err := l.startGuest(ctx)
	l.mu.Lock()
	l.starting = false
	if err != nil {
		l.lastErr = err
		l.ready = false
	}
	l.mu.Unlock()
	return err
}

// stopGuestAfterStartFailure is called by Start while it already owns the
// VM Lab lifecycle flock. It must not call Stop(), which would recursively
// acquire that flock and deadlock the first-boot recovery path.
func (l *Lab) stopGuestAfterStartFailure() {
	pid := l.readPID()
	if pid <= 1 || !l.guestProcessAlive(pid) {
		if pid > 1 {
			l.clearPID(pid)
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_ = l.qmpCommand("system_powerdown", nil)
	if l.waitGuestExit(ctx, pid, 2*time.Second) {
		l.clearPID(pid)
		return
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
	if l.waitGuestExit(ctx, pid, 2*time.Second) {
		l.clearPID(pid)
		return
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	if l.waitGuestExit(ctx, pid, 3*time.Second) {
		l.clearPID(pid)
	}
	// Otherwise retain the PID and disk so a later call can recover safely.
}

func (l *Lab) startGuest(ctx context.Context) error {
	if _, err := exec.LookPath(l.cfg.QEMU); err != nil {
		return fmt.Errorf("QEMU ARM64 system emulator not found: %w", err)
	}
	if _, err := exec.LookPath(l.cfg.QEMUImg); err != nil {
		return fmt.Errorf("qemu-img not found: %w", err)
	}
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		return errors.New("ssh-keygen not found; install the Termux openssh package")
	}
	if _, err := exec.LookPath("xorriso"); err != nil {
		return errors.New("xorriso not found; install the Termux xorriso package for local NoCloud boot media")
	}
	if _, err := exec.CommandContext(ctx, l.cfg.QEMU, "--version").CombinedOutput(); err != nil {
		return fmt.Errorf("QEMU ARM64 could not start: %w", err)
	}
	if _, err := exec.CommandContext(ctx, l.cfg.QEMUImg, "--version").CombinedOutput(); err != nil {
		return fmt.Errorf("qemu-img could not start: %w", err)
	}
	code, varsSource, err := l.firmwarePaths()
	if err != nil {
		return err
	}
	base, overlay := l.imagePaths()
	l.cfg.Logger.Printf("checking pinned Debian ARM64 base image at %s", l.cfg.ImageURL)
	if err := l.downloadBase(ctx, base); err != nil {
		return err
	}
	preparedBase, err := l.prepareBaseImage(ctx, base)
	if err != nil {
		return err
	}
	if err := l.ensureOverlay(ctx, preparedBase, overlay); err != nil {
		return err
	}
	vars := filepath.Join(l.cfg.Root, "runtime", "uefi-vars.fd")
	if _, err := os.Stat(vars); errors.Is(err, os.ErrNotExist) {
		if err := copyFile(varsSource, vars); err != nil {
			return fmt.Errorf("copy UEFI variable store: %w", err)
		}
	}
	publicKey, err := l.ensureSSHKey(ctx)
	if err != nil {
		return err
	}
	seedISO, err := l.createSeedISO(publicKey)
	if err != nil {
		return err
	}

	_ = os.Remove(l.qmpPath)
	serial, err := os.OpenFile(l.serialPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	args := l.qemuArguments(code, vars, overlay, seedISO)
	cmd := exec.Command(l.cfg.QEMU, args...)
	cmd.Stdout, cmd.Stderr = serial, serial
	if err := cmd.Start(); err != nil {
		_ = serial.Close()
		return fmt.Errorf("start shared ARM64 VM Lab guest: %w", err)
	}
	if err := l.writePID(cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = serial.Close()
		return fmt.Errorf("persist VM Lab QEMU process id: %w", err)
	}
	l.mu.Lock()
	l.cmd = cmd
	l.done = make(chan struct{})
	l.started = time.Now()
	l.mu.Unlock()
	go func() {
		waitErr := cmd.Wait()
		_ = serial.Close()
		l.clearPID(cmd.Process.Pid)
		l.mu.Lock()
		l.cmd = nil
		l.ready = false
		if waitErr != nil && l.lastErr == nil {
			l.lastErr = fmt.Errorf("QEMU VM Lab guest exited: %w", waitErr)
		}
		if l.done != nil {
			close(l.done)
			l.done = nil
		}
		l.mu.Unlock()
	}()

	l.cfg.Logger.Printf("started one persistent ARM64 guest (TCG, %d vCPU, %d MiB RAM); provisioning Docker and Compose", l.cfg.CPUs, l.cfg.RAMMiB)
	bootCtx, cancel := context.WithTimeout(ctx, l.cfg.BootTimeout)
	defer cancel()
	if err := l.waitDockerReady(bootCtx); err != nil {
		l.stopGuestAfterStartFailure()
		return err
	}
	if err := l.ensureGuestNetwork(bootCtx); err != nil {
		l.stopGuestAfterStartFailure()
		return err
	}
	if err := l.restoreForwards(); err != nil {
		l.stopGuestAfterStartFailure()
		return err
	}
	l.mu.Lock()
	l.ready = true
	l.lastErr = nil
	l.mu.Unlock()
	l.cfg.Logger.Printf("shared VM Lab guest is ready; Docker API is loopback-only on the Android host")
	return nil
}

func copyFile(source, destination string) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(output, input)
	syncErr := output.Sync()
	closeErr := output.Close()
	if copyErr != nil {
		_ = os.Remove(destination)
		return copyErr
	}
	if syncErr != nil {
		_ = os.Remove(destination)
		return syncErr
	}
	return closeErr
}

func (l *Lab) runSSHScript(ctx context.Context, script string) ([]byte, error) {
	privateKey := filepath.Join(l.cfg.Root, "ssh", "id_ed25519")
	ssh := exec.CommandContext(ctx, "ssh", "-i", privateKey, "-p", "2222",
		"-o", "IdentitiesOnly=yes", "-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null", "-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10", "umbrel@127.0.0.1", "sh", "-s")
	ssh.Stdin = strings.NewReader(script)
	output, err := ssh.CombinedOutput()
	if err != nil {
		return output, fmt.Errorf("VM Lab guest command failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return output, nil
}

func (l *Lab) ensureGuestNetwork(ctx context.Context) error {
	script := "set -eu\n" +
		"docker network inspect umbrel_main_network >/dev/null 2>&1 || " +
		"docker network create --driver bridge umbrel_main_network >/dev/null\n"
	if _, err := l.runSSHScript(ctx, script); err != nil {
		return fmt.Errorf("prepare shared Umbrel Docker network in VM Lab: %w", err)
	}
	return nil
}

// StartAppProxy exposes one guest Docker service on a dedicated guest-host TCP
// port. QEMU forwards the Android loopback port to this socat listener.
func (l *Lab) StartAppProxy(ctx context.Context, projectDir, projectName string, files []string, environment map[string]string, service string, targetPort, listenPort int) error {
	release, lockErr := l.withProcessLock()
	if lockErr != nil {
		return lockErr
	}
	defer release()
	if !l.Ready() {
		return errors.New("VM Lab guest is not ready")
	}
	if targetPort < 1 || targetPort > 65535 || listenPort < 1024 || listenPort > 65535 {
		return errors.New("VM Lab app-proxy ports are out of range")
	}
	for _, r := range service {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.') {
			return fmt.Errorf("invalid app-proxy service name %q", service)
		}
	}
	share, err := filepath.EvalSymlinks(l.cfg.Home)
	if err != nil {
		return fmt.Errorf("resolve VM Lab share: %w", err)
	}
	dir, err := filepath.Abs(projectDir)
	if err != nil {
		return err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if filepath.Clean(share) != filepath.Clean(dir) && !pathInside(share, dir) {
		return errors.New("app-proxy project directory is outside the Umbrel data share")
	}
	var script strings.Builder
	script.WriteString("set -eu\ncd " + shellQuote(dir) + "\n")
	for key, value := range environment {
		if key == "" {
			return errors.New("empty environment variable name")
		}
		for _, r := range key {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_') {
				return fmt.Errorf("invalid environment variable name %q", key)
			}
		}
		script.WriteString("export " + key + "=" + shellQuote(value) + "\n")
	}
	script.WriteString("cid=$(docker-compose --project-name " + shellQuote(projectName) + " --project-directory " + shellQuote(dir))
	for _, file := range files {
		if !filepath.IsAbs(file) {
			file = filepath.Join(dir, file)
		}
		file, err = filepath.Abs(file)
		if err != nil {
			return err
		}
		file, err = filepath.EvalSymlinks(file)
		if err != nil {
			return fmt.Errorf("resolve Compose file for app proxy: %w", err)
		}
		if !pathInside(share, file) {
			return errors.New("Compose file for app proxy is outside the Umbrel data share")
		}
		script.WriteString(" --file " + shellQuote(file))
	}
	script.WriteString(" ps -q " + shellQuote(service) + ")\n")
	script.WriteString("if [ -z \"$cid\" ]; then exit 3; fi\n")
	script.WriteString("ip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' \"$cid\")\n")
	script.WriteString("if [ -z \"$ip\" ]; then exit 4; fi\n")
	script.WriteString("mkdir -p \"$HOME/.local/state/umbrel-vm-lab\"\n")
	script.WriteString("pidfile=\"$HOME/.local/state/umbrel-vm-lab/proxy-" + strconv.Itoa(listenPort) + ".pid\"\n")
	script.WriteString("if [ -f \"$pidfile\" ]; then kill \"$(cat \"$pidfile\")\" 2>/dev/null || true; rm -f \"$pidfile\"; fi\n")
	script.WriteString("nohup socat TCP-LISTEN:" + strconv.Itoa(listenPort) + ",bind=0.0.0.0,reuseaddr,fork TCP:\"$ip\":" + strconv.Itoa(targetPort) + " >/dev/null 2>&1 </dev/null &\n")
	script.WriteString("echo $! > \"$pidfile\"\n")
	_, err = l.runSSHScript(ctx, script.String())
	if err != nil {
		// A service may not have been started yet when Umbrel first starts the
		// optional Tor project; the next Compose up retries this mapping.
		if strings.Contains(err.Error(), "exit status 3") {
			return nil
		}
		return fmt.Errorf("start VM Lab app proxy for service %s: %w", service, err)
	}
	return nil
}

func (l *Lab) StopAppProxy(ctx context.Context, listenPort int) error {
	release, lockErr := l.withProcessLock()
	if lockErr != nil {
		return lockErr
	}
	defer release()
	if listenPort < 1024 || listenPort > 65535 {
		return errors.New("VM Lab app-proxy port is out of range")
	}
	script := "set -eu\n" +
		"pidfile=\"$HOME/.local/state/umbrel-vm-lab/proxy-" + strconv.Itoa(listenPort) + ".pid\"\n" +
		"if [ -f \"$pidfile\" ]; then kill \"$(cat \"$pidfile\")\" 2>/dev/null || true; rm -f \"$pidfile\"; fi\n"
	_, err := l.runSSHScript(ctx, script)
	if err != nil {
		return fmt.Errorf("stop VM Lab app proxy: %w", err)
	}
	return nil
}

func (l *Lab) waitDockerReady(ctx context.Context) error {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		if l.dockerAPIReady() && tcpReady("127.0.0.1:2222", time.Second) {
			return nil
		}
		pid := l.readPID()
		if pid <= 1 || !l.guestProcessAlive(pid) {
			return errors.New("QEMU VM Lab guest exited before Docker became ready; inspect guest-serial.log")
		}
		l.mu.RLock()
		done := l.done
		l.mu.RUnlock()
		select {
		case <-ctx.Done():
			return fmt.Errorf("VM Lab guest did not finish cloud-init and start Docker: %w", ctx.Err())
		case <-done:
			if !l.guestProcessAlive(pid) {
				return errors.New("QEMU VM Lab guest exited before Docker became ready; inspect guest-serial.log")
			}
		case <-ticker.C:
		}
	}
}

func tcpReady(address string, timeout time.Duration) bool {
	conn, err := net.DialTimeout("tcp", address, timeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func (l *Lab) Ready() bool {
	pid := l.readPID()
	return l.guestProcessAlive(pid) && l.dockerAPIReady() && tcpReady("127.0.0.1:2222", time.Second)
}

func (l *Lab) Status() Status {
	l.mu.RLock()
	status := Status{
		Starting: l.starting, Backend: "QEMU ARM64 guest + Docker Engine",
		Guest:     "Debian 13 ARM64",
		DockerAPI: "127.0.0.1:2376 (guest) via 127.0.0.1:2375 (host proxy)",
		SSH:       "127.0.0.1:2222", HomeShare: l.cfg.Home + " -> " + l.cfg.Home,
		StartedAt: l.started,
	}
	if l.lastErr != nil {
		status.LastError = l.lastErr.Error()
	}
	l.mu.RUnlock()
	if status.StartedAt.IsZero() {
		status.StartedAt = l.readStartedAt()
	}
	pid := l.readPID()
	if l.guestProcessAlive(pid) {
		status.PID = pid
		status.Ready = l.dockerAPIReady()
	}
	return status
}

func (l *Lab) Stop(ctx context.Context) error {
	release, err := l.withProcessLock()
	if err != nil {
		return err
	}
	defer release()
	pid := l.readPID()
	if pid <= 1 || !l.guestProcessAlive(pid) {
		if pid > 1 {
			l.clearPID(pid)
		}
		l.mu.Lock()
		l.ready = false
		l.mu.Unlock()
		return nil
	}
	// Keep the PID record and persistent disk until the kernel confirms exit.
	_ = l.qmpCommand("system_powerdown", nil)
	if l.waitGuestExit(ctx, pid, 30*time.Second) {
		l.clearPID(pid)
		l.mu.Lock()
		l.ready = false
		l.mu.Unlock()
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
	if l.waitGuestExit(ctx, pid, 5*time.Second) {
		l.clearPID(pid)
		l.mu.Lock()
		l.ready = false
		l.mu.Unlock()
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	if l.waitGuestExit(ctx, pid, 5*time.Second) {
		l.clearPID(pid)
		l.mu.Lock()
		l.ready = false
		l.mu.Unlock()
		return nil
	}
	return errors.New("VM Lab guest did not exit after QMP, SIGTERM and SIGKILL; PID record and persistent disk were retained")
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func pathInside(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != "." && relative != ".." &&
		!strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative)
}

// RunCompose invokes the actual docker-compose binary inside the persistent
// Debian guest. Project files must reside inside the Umbrel-only 9p share.
func (l *Lab) RunCompose(ctx context.Context, projectDir, projectName string, files []string, environment map[string]string, command []string) ([]byte, error) {
	release, lockErr := l.withProcessLock()
	if lockErr != nil {
		return nil, lockErr
	}
	defer release()
	if !l.Ready() {
		return nil, errors.New("VM Lab Docker guest is not ready")
	}
	if projectName == "" {
		return nil, errors.New("Compose project name is required")
	}
	for _, r := range projectName {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return nil, fmt.Errorf("invalid Compose project name %q", projectName)
		}
	}
	if len(files) == 0 {
		return nil, errors.New("at least one Compose file is required")
	}
	if len(command) == 0 {
		return nil, errors.New("Compose command is required")
	}
	switch command[0] {
	case "up", "down", "ps", "logs", "pull", "config", "rm":
	default:
		return nil, fmt.Errorf("unsupported VM Lab Compose command %q", command[0])
	}

	share, err := filepath.EvalSymlinks(l.cfg.Home)
	if err != nil {
		return nil, fmt.Errorf("resolve VM Lab share: %w", err)
	}
	dir, err := filepath.Abs(projectDir)
	if err != nil {
		return nil, err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	if filepath.Clean(share) != filepath.Clean(dir) && !pathInside(share, dir) {
		return nil, fmt.Errorf("Compose project directory %q is outside the VM Lab Umbrel data share", dir)
	}
	resolved := make([]string, 0, len(files))
	for _, file := range files {
		if !filepath.IsAbs(file) {
			file = filepath.Join(dir, file)
		}
		file, err = filepath.Abs(file)
		if err != nil {
			return nil, err
		}
		file, err = filepath.EvalSymlinks(file)
		if err != nil {
			return nil, fmt.Errorf("resolve Compose file: %w", err)
		}
		if !pathInside(share, file) {
			return nil, fmt.Errorf("Compose file %q is outside the VM Lab Umbrel data share", file)
		}
		resolved = append(resolved, file)
	}
	var script strings.Builder
	script.WriteString("set -eu\ncd " + shellQuote(dir) + "\n")
	for key, value := range environment {
		if key == "" {
			return nil, errors.New("empty environment variable name")
		}
		for _, r := range key {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_') {
				return nil, fmt.Errorf("invalid environment variable name %q", key)
			}
		}
		script.WriteString("export " + key + "=" + shellQuote(value) + "\n")
	}
	script.WriteString("exec docker-compose --project-name " + shellQuote(projectName) + " --project-directory " + shellQuote(dir))
	for _, file := range resolved {
		script.WriteString(" --file " + shellQuote(file))
	}
	for _, arg := range command {
		if strings.ContainsAny(arg, "\r\n\x00") {
			return nil, errors.New("invalid newline or NUL in Compose argument")
		}
		script.WriteString(" " + shellQuote(arg))
	}
	script.WriteString("\n")
	output, err := l.runSSHScript(ctx, script.String())
	if err != nil {
		return output, fmt.Errorf("VM Lab docker-compose %s failed: %w", command[0], err)
	}
	return output, nil
}

func (l *Lab) qmpCommand(execute string, arguments map[string]any) error {
	conn, err := net.DialTimeout("unix", l.qmpPath, 2*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	decoder := json.NewDecoder(bufio.NewReader(conn))
	encoder := json.NewEncoder(conn)
	var greeting map[string]any
	if err := decoder.Decode(&greeting); err != nil {
		return err
	}
	if _, ok := greeting["QMP"]; !ok {
		return errors.New("invalid QMP greeting")
	}
	if err := encoder.Encode(map[string]any{"execute": "qmp_capabilities"}); err != nil {
		return err
	}
	if err := readQMPReply(decoder); err != nil {
		return err
	}
	request := map[string]any{"execute": execute}
	if arguments != nil {
		request["arguments"] = arguments
	}
	if err := encoder.Encode(request); err != nil {
		return err
	}
	return readQMPReply(decoder)
}

func readQMPReply(decoder *json.Decoder) error {
	for {
		var response map[string]any
		if err := decoder.Decode(&response); err != nil {
			return err
		}
		if _, event := response["event"]; event {
			continue
		}
		if value, ok := response["error"]; ok {
			return fmt.Errorf("QMP command failed: %v", value)
		}
		if _, ok := response["return"]; ok {
			return nil
		}
	}
}

func (l *Lab) persistForwardsLocked() error {
	data, err := json.Marshal(l.forwards)
	if err != nil {
		return err
	}
	tmp := l.forwardPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, l.forwardPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (l *Lab) restoreForwards() error {
	l.mu.RLock()
	forwards := make(map[int]int, len(l.forwards))
	for host, guest := range l.forwards {
		forwards[host] = guest
	}
	l.mu.RUnlock()
	for host, guest := range forwards {
		command := fmt.Sprintf("hostfwd_add net0 tcp:127.0.0.1:%d-:%d", host, guest)
		if err := l.qmpCommand("human-monitor-command", map[string]any{"command-line": command}); err != nil {
			return fmt.Errorf("restore VM Lab port forward %d:%d: %w", host, guest, err)
		}
	}
	return nil
}

func (l *Lab) AddForward(hostPort, guestPort int, protocol string) error {
	if hostPort < 1024 || hostPort > 65535 || guestPort < 1 || guestPort > 65535 {
		return errors.New("VM Lab forwarded ports must use host ports 1024-65535 and guest ports 1-65535")
	}
	if protocol == "" {
		protocol = "tcp"
	}
	if protocol != "tcp" && protocol != "udp" {
		return errors.New("VM Lab only supports TCP and UDP port forwarding")
	}
	if protocol != "tcp" {
		return errors.New("persistent VM Lab forwarding currently supports TCP only")
	}
	if hostPort == 2222 || hostPort == 2376 || hostPort == 2375 {
		return errors.New("VM Lab host port is reserved for its control channels")
	}
	release, err := l.withProcessLock()
	if err != nil {
		return err
	}
	defer release()
	if !l.Ready() {
		return errors.New("VM Lab guest is not ready")
	}
	l.mu.RLock()
	existing, ok := l.forwards[hostPort]
	l.mu.RUnlock()
	if ok {
		if existing == guestPort {
			return nil
		}
		return fmt.Errorf("VM Lab host port %d is already forwarded to guest port %d", hostPort, existing)
	}
	command := fmt.Sprintf("hostfwd_add net0 tcp:127.0.0.1:%d-:%d", hostPort, guestPort)
	if err := l.qmpCommand("human-monitor-command", map[string]any{"command-line": command}); err != nil {
		return fmt.Errorf("add VM Lab port forward %d:%d: %w", hostPort, guestPort, err)
	}
	l.mu.Lock()
	l.forwards[hostPort] = guestPort
	persistErr := l.persistForwardsLocked()
	if persistErr != nil {
		delete(l.forwards, hostPort)
	}
	l.mu.Unlock()
	if persistErr != nil {
		_ = l.qmpCommand("human-monitor-command", map[string]any{"command-line": fmt.Sprintf("hostfwd_remove net0 tcp:127.0.0.1:%d", hostPort)})
		return fmt.Errorf("persist VM Lab port forward: %w", persistErr)
	}
	return nil
}

func (l *Lab) RemoveForward(hostPort int) error {
	release, err := l.withProcessLock()
	if err != nil {
		return err
	}
	defer release()
	l.mu.RLock()
	_, exists := l.forwards[hostPort]
	l.mu.RUnlock()
	if !exists {
		return nil
	}
	if !l.Ready() {
		return errors.New("VM Lab guest is not ready")
	}
	command := fmt.Sprintf("hostfwd_remove net0 tcp:127.0.0.1:%d", hostPort)
	if err := l.qmpCommand("human-monitor-command", map[string]any{"command-line": command}); err != nil {
		return fmt.Errorf("remove VM Lab port forward %d: %w", hostPort, err)
	}
	l.mu.Lock()
	delete(l.forwards, hostPort)
	persistErr := l.persistForwardsLocked()
	l.mu.Unlock()
	return persistErr
}

func (l *Lab) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/_ping", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "OK")
	})
	mux.HandleFunc("/vm-lab/ready", func(w http.ResponseWriter, r *http.Request) {
		status := l.Status()
		code := http.StatusOK
		if !status.Ready {
			code = http.StatusServiceUnavailable
		}
		writeJSON(w, code, status)
	})
	mux.HandleFunc("/vm-lab/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, l.Status())
	})
	mux.HandleFunc("/vm-lab/start", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Minute)
		defer cancel()
		if err := l.Start(ctx); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, l.Status())
	})
	mux.HandleFunc("/vm-lab/stop", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		if err := l.Stop(ctx); err != nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, l.Status())
	})
	mux.HandleFunc("/vm-lab/forward", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var input struct {
			HostPort  int    `json:"hostPort"`
			GuestPort int    `json:"guestPort"`
			Protocol  string `json:"protocol"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&input); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := l.AddForward(input.HostPort, input.GuestPort, input.Protocol); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"forwarded": true, "hostPort": input.HostPort, "guestPort": input.GuestPort})
	})
	mux.Handle("/", l.dockerProxy)
	return mux
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
