package runner

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Bind is one host path exposed inside the rootfs.
type Bind struct {
	Host, Guest string
	ReadOnly    bool
}

// ParseVolume turns "src:dst[:ro]" into a Bind. A src that is not an
// absolute path is a named volume stored under dataDir/volumes.
func ParseVolume(spec, dataDir string) (Bind, error) {
	parts := strings.Split(spec, ":")
	if len(parts) < 2 || parts[0] == "" || !strings.HasPrefix(parts[1], "/") {
		return Bind{}, fmt.Errorf("runner: unsupported volume %q", spec)
	}
	b := Bind{Host: parts[0], Guest: parts[1]}
	if len(parts) > 2 {
		for _, o := range strings.Split(parts[2], ",") {
			if o == "ro" {
				b.ReadOnly = true
			}
		}
	}
	if !filepath.IsAbs(b.Host) {
		if strings.ContainsAny(b.Host, `/\`) || b.Host == "." || b.Host == ".." {
			return Bind{}, fmt.Errorf("runner: bad named volume %q", b.Host)
		}
		b.Host = filepath.Join(dataDir, "volumes", b.Host)
	}
	return b, nil
}

// Options describes one PRoot launch.
type Options struct {
	ProotPath  string // default "proot"
	Rootfs     string
	Binds      []Bind
	WorkingDir string
	FakeRoot   bool   // -0: pretend to be uid 0 (files stay owned by the app user)
	QemuUser   string // e.g. "qemu-x86_64" for x86 images; empty = native
	Features   Features
	Argv       []string
}

// Command builds the full argv for PRoot. It creates host bind directories.
func Command(o Options) ([]string, error) {
	if o.Rootfs == "" || len(o.Argv) == 0 {
		return nil, fmt.Errorf("runner: rootfs and argv are required")
	}
	p := o.ProotPath
	if p == "" {
		p = "proot"
	}
	args := []string{p}
	if o.Features.KillOnExit {
		args = append(args, "--kill-on-exit")
	}
	if o.Features.Link2Symlink {
		args = append(args, "--link2symlink")
	}
	args = append(args, "-r", o.Rootfs)
	if o.FakeRoot {
		args = append(args, "-0")
	}
	if o.QemuUser != "" {
		args = append(args, "-q", o.QemuUser)
	}
	root, err := checkRoot(o.Rootfs)
	if err != nil {
		return nil, err
	}
	for _, d := range []string{"/dev", "/proc", "/sys"} {
		if err := EnsureGuestDir(root, d); err != nil {
			return nil, err
		}
		args = append(args, "-b", d)
	}
	for _, b := range o.Binds {
		guest, err := cleanGuest(b.Guest)
		if err != nil {
			return nil, err
		}
		if fi, err := os.Stat(b.Host); err == nil && !fi.IsDir() { // single-file bind (config, /etc/hosts)
			if err := EnsureGuestFile(root, guest); err != nil {
				return nil, err
			}
		} else {
			if err := os.MkdirAll(b.Host, 0o755); err != nil {
				return nil, err
			}
			if err := EnsureGuestDir(root, guest); err != nil {
				return nil, err
			}
		}
		args = append(args, "-b", b.Host+":"+guest)
	}
	wd := o.WorkingDir
	if wd == "" {
		wd = "/"
	}
	args = append(args, "-w", wd)
	return append(args, o.Argv...), nil
}

// Features lists optional PRoot flags. Old builds (5.1.0) lack them.
type Features struct{ KillOnExit, Link2Symlink bool }

// Detect asks the proot binary which optional flags it understands.
func Detect(proot string) (Features, error) {
	if proot == "" {
		proot = "proot"
	}
	out, err := exec.Command(proot, "--help").CombinedOutput()
	if err != nil && len(out) == 0 {
		return Features{}, fmt.Errorf("runner: cannot run %s: %w", proot, err)
	}
	h := string(out)
	return Features{
		KillOnExit:   strings.Contains(h, "--kill-on-exit"),
		Link2Symlink: strings.Contains(h, "--link2symlink"),
	}, nil
}

// EnsureGuestDir creates a directory mount point inside rootfs. Some PRoot
// builds refuse to bind onto a path the image does not contain. It never
// follows a symlink (an image could point one outside the rootfs): at the
// first symlink it stops and leaves the rest to PRoot.
func EnsureGuestDir(rootfs, guest string) error { return ensureGuest(rootfs, guest, false) }

// EnsureGuestFile does the same for a single-file mount point (empty file).
func EnsureGuestFile(rootfs, guest string) error { return ensureGuest(rootfs, guest, true) }

func ensureGuest(rootfs, guest string, file bool) error {
	parts := strings.Split(strings.Trim(filepath.Clean("/"+guest), "/"), "/")
	cur := rootfs
	for i, part := range parts {
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		last := i == len(parts)-1
		fi, err := os.Lstat(cur)
		switch {
		case err == nil && fi.Mode()&os.ModeSymlink != 0:
			return nil
		case err == nil && last && file:
			if fi.IsDir() {
				return fmt.Errorf("runner: mount point %s is a directory, expected a file", guest)
			}
			return nil
		case err == nil && !fi.IsDir():
			return fmt.Errorf("runner: mount point %s exists and is not a directory", guest)
		case err == nil:
		case os.IsNotExist(err):
			if last && file {
				f, err := os.OpenFile(cur, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644) // O_EXCL: never follow a raced symlink
				if err != nil {
					return err
				}
				return f.Close()
			}
			if err := os.Mkdir(cur, 0o755); err != nil {
				return err
			}
		default:
			return err
		}
	}
	return nil
}

// checkRoot makes sure the rootfs is a real directory (never a symlink), creating it if absent.
func checkRoot(rootfs string) (string, error) {
	root, err := filepath.Abs(rootfs)
	if err != nil {
		return "", err
	}
	st, err := os.Lstat(root)
	switch {
	case err == nil && (st.Mode()&os.ModeSymlink != 0 || !st.IsDir()):
		return "", fmt.Errorf("runner: rootfs must be a real directory: %q", root)
	case err == nil:
	case os.IsNotExist(err):
		if err := os.MkdirAll(root, 0o755); err != nil {
			return "", err
		}
	default:
		return "", err
	}
	return root, nil
}

// cleanGuest validates a bind destination: absolute, not "/", no escape.
func cleanGuest(g string) (string, error) {
	if !filepath.IsAbs(g) {
		return "", fmt.Errorf("runner: guest bind path must be absolute: %q", g)
	}
	for _, part := range strings.Split(g, "/") {
		if part == ".." {
			return "", fmt.Errorf("runner: unsafe guest bind path %q", g)
		}
	}
	c := filepath.Clean(g)
	if c == "/" {
		return "", fmt.Errorf("runner: unsafe guest bind path %q", g)
	}
	return c, nil
}
