// Package images keeps the list of pulled images (name -> OCI pull result) so
// termux-compose and the Docker-compatible API see the same thing.
package images

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/moby/moby/v2/platforms/android-termux/oci"
)

// Entry is one image known to the store.
type Entry struct {
	Ref    string         `json:"ref"`    // normalized request, e.g. "busybox:1.36"
	Result oci.PullResult `json:"result"` // manifest, config and layers in the OCI layout
}

// ID is the Docker-style image ID (digest of the image config).
func (e Entry) ID() string { return e.Result.Config.Digest }

// ManifestDigest is the digest pinned by the pull.
func (e Entry) ManifestDigest() string { return e.Result.Manifest.Digest }

type Store struct {
	Data   string
	layout *oci.Layout
	reg    *oci.Registry
}

// Open uses the default registry options for the platform ("linux/arm64").
func Open(data, platform string) (*Store, error) { return OpenWith(data, platform, oci.PullOptions{}) }

// OpenWith lets tests point the registry at a fake server.
func OpenWith(data, platform string, po oci.PullOptions) (*Store, error) {
	parts := strings.SplitN(platform, "/", 2)
	if len(parts) != 2 {
		return nil, fmt.Errorf("images: platform must be OS/ARCH, got %q", platform)
	}
	l, err := oci.OpenLayout(filepath.Join(data, "oci"))
	if err != nil {
		return nil, err
	}
	po.PlatformOS, po.PlatformArchitecture = parts[0], parts[1]
	if po.MaxBlobBytes == 0 {
		po.MaxBlobBytes = 2 << 30
	}
	if po.MaxTotalBytes == 0 {
		po.MaxTotalBytes = 6 << 30
	}
	reg, err := oci.NewRegistry(l, po)
	if err != nil {
		return nil, err
	}
	return &Store{Data: data, layout: l, reg: reg}, nil
}

func (s *Store) Layout() *oci.Layout { return s.layout }

// Normalize adds ":latest" when the reference has no tag and no digest.
func Normalize(ref string) string {
	ref = strings.TrimSpace(ref)
	if strings.Contains(ref, "@") {
		return ref
	}
	last := ref[strings.LastIndex(ref, "/")+1:]
	if !strings.Contains(last, ":") {
		return ref + ":latest"
	}
	return ref
}

// DisplayName is how Docker would print the reference (no docker.io prefix).
func DisplayName(ref string) string {
	ref = strings.TrimPrefix(ref, "docker.io/library/")
	return strings.TrimPrefix(ref, "docker.io/")
}

func safeName(s string) string {
	return strings.NewReplacer("/", "_", ":", "_", "@", "_").Replace(s)
}

func (s *Store) file(ref string) string {
	return filepath.Join(s.Data, "images", safeName(Normalize(ref))+".json")
}

// RootfsDir is where the unpacked layers of this image live.
func (s *Store) RootfsDir(ref string) string {
	return filepath.Join(s.Data, "rootfs", safeName(Normalize(ref)))
}

func (s *Store) read(path string) (Entry, error) {
	var e Entry
	b, err := os.ReadFile(path)
	if err != nil {
		return e, err
	}
	if err := json.Unmarshal(b, &e); err != nil {
		return e, err
	}
	if len(e.Result.Layers) == 0 { // older format: the file held the PullResult itself
		var r oci.PullResult
		if json.Unmarshal(b, &r) != nil || len(r.Layers) == 0 {
			return e, fmt.Errorf("images: unreadable entry %s", path)
		}
		e = Entry{Result: r}
	}
	if e.Ref == "" {
		e.Ref = e.Result.Reference
	}
	return e, nil
}

func (s *Store) write(e Entry) error {
	p := s.file(e.Ref)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	b, _ := json.Marshal(e)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// Add records an already pulled image (used by tests and importers).
func (s *Store) Add(ref string, r oci.PullResult) error {
	return s.write(Entry{Ref: Normalize(ref), Result: r})
}

// Ensure returns the image, pulling it when missing or when force is set.
func (s *Store) Ensure(ctx context.Context, ref string, force bool) (Entry, error) {
	ref = Normalize(ref)
	if !force {
		if e, err := s.read(s.file(ref)); err == nil {
			return e, nil
		}
	}
	res, err := s.reg.Pull(ctx, ref)
	if err != nil {
		return Entry{}, fmt.Errorf("pull %s: %w", ref, err)
	}
	e := Entry{Ref: ref, Result: res}
	return e, s.write(e)
}

// Entries lists every image, sorted by name.
func (s *Store) Entries() ([]Entry, error) {
	files, _ := filepath.Glob(filepath.Join(s.Data, "images", "*.json"))
	var out []Entry
	for _, f := range files {
		if e, err := s.read(f); err == nil {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ref < out[j].Ref })
	return out, nil
}

// Lookup finds an image by name (with or without tag), full ID or ID prefix.
func (s *Store) Lookup(name string) (Entry, bool) {
	all, _ := s.Entries()
	n := strings.TrimPrefix(name, "sha256:")
	for _, e := range all {
		if e.Ref == Normalize(name) || DisplayName(e.Ref) == DisplayName(Normalize(name)) {
			return e, true
		}
	}
	if len(n) >= 4 {
		for _, e := range all {
			if strings.HasPrefix(strings.TrimPrefix(e.ID(), "sha256:"), n) {
				return e, true
			}
		}
	}
	return Entry{}, false
}

// Remove forgets the image and deletes its unpacked rootfs. Blobs stay in the
// OCI layout because other images may share layers.
func (s *Store) Remove(ref string) error {
	e, ok := s.Lookup(ref)
	if !ok {
		return os.ErrNotExist
	}
	if err := os.Remove(s.file(e.Ref)); err != nil {
		return err
	}
	return os.RemoveAll(s.RootfsDir(e.Ref))
}
