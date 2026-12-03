package framework

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// ManagedBaselinePath retains the legacy cache key outside the dev store.
// In the store, include the build inputs copied into the guest snapshot.
func ManagedBaselinePath(legacy, image string, extraFiles ...string) (string, error) {
	if os.Getenv("YANET_QEMU_TEMPLATE_DIR") == "" {
		return legacy, nil
	}
	root, err := findProjectRoot()
	if err != nil {
		return "", err
	}
	for _, dir := range []string{"dataplane", "controlplane"} {
		libs, err := filepath.Glob(filepath.Join(root, "build", dir, "*.so.*"))
		if err != nil {
			return "", err
		}
		extraFiles = append(extraFiles, libs...)
	}
	key, err := baselineFingerprint(root, image, "", "", "", "", extraFiles, false, DefaultVMSize())
	if err != nil {
		return "", err
	}
	return SnapshotImagePath(legacy, key[:16]), nil
}

// EnsureManagedTemplate serializes legacy-style template builders and publishes
// the completed snapshot atomically when using the dev store.
func EnsureManagedTemplate(path, snapshot string, build func(string) error) error {
	if os.Getenv("YANET_QEMU_TEMPLATE_DIR") == "" {
		return build(path)
	}
	lock, err := acquireBaselineLock(path)
	if err != nil {
		return err
	}
	defer lock.Close()
	if OverlayHasSnapshot(path, snapshot) {
		return nil
	}
	dir, err := os.MkdirTemp(filepath.Dir(path), ".baseline-")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, filepath.Base(path))
	defer os.Remove(dir)
	defer os.Remove(tmp)
	if err := build(tmp); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// TemplateSeed returns a naming seed, not a backing file. A managed cache
// separates worktrees, base generations and host/guest QEMU environments.
func TemplateSeed(root, image string) (string, error) {
	cache := os.Getenv("YANET_QEMU_TEMPLATE_DIR")
	if cache == "" {
		return image, nil
	}
	if !filepath.IsAbs(cache) || !filepath.IsAbs(image) {
		return "", fmt.Errorf("managed QEMU cache and base paths must be absolute")
	}
	var err error
	if root == "" {
		root, err = findProjectRoot()
		if err != nil {
			return "", err
		}
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	image, err = filepath.EvalSymlinks(image)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(image)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("QEMU base %q is not a regular file", image)
	}
	key := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%s\x00%s\x00%d\x00%d", runtime.GOOS, runtime.GOARCH, root, image, info.Size(), info.ModTime().UnixNano()))
	dir := filepath.Join(cache, fmt.Sprintf("%x", key))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return filepath.Join(dir, filepath.Base(image)), nil
}
