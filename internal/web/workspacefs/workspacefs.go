// Package workspacefs owns filesystem primitives shared by Git-authored
// application domains. It keeps encoded route IDs, traversal-safe path
// resolution, and durable single-file replacement below the service facade.
package workspacefs

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// EncodePathID creates a URL-safe identifier from a workspace-relative path.
func EncodePathID(value string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(filepath.ToSlash(value)))
}

// DecodePathID decodes a URL-safe workspace path identifier.
func DecodePathID(value string) (string, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return "", err
	}
	return string(decoded), nil
}

// Join resolves a workspace-relative slash path without allowing it to escape
// root, by name or through a symbolic link: the path, or the deepest part of
// it that exists, must resolve to a place inside root. A symbolic link that
// leads nowhere is refused, since writing through it would create its target.
func Join(root, relPath string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(relPath))
	if clean == "." || clean == "" {
		return root, nil
	}
	if filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") {
		return "", fmt.Errorf("invalid path: %s", relPath)
	}
	joined := filepath.Join(root, clean)
	if err := confined(root, joined); err != nil {
		return "", fmt.Errorf("invalid path: %s: %w", relPath, err)
	}
	return joined, nil
}

// errOutside says a path leads out of the workspace through a symbolic link.
var errOutside = errors.New("it leads outside the workspace through a symbolic link")

// confined checks that path, below root, resolves inside root. A root that
// doesn't exist yet has nothing to escape through.
func confined(root, path string) error {
	realRoot, err := filepath.EvalSymlinks(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for at := path; ; {
		real, err := filepath.EvalSymlinks(at)
		if err == nil {
			if !within(realRoot, real) {
				return errOutside
			}
			return nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if info, lerr := os.Lstat(at); lerr == nil && info.Mode()&fs.ModeSymlink != 0 {
			return errors.New("it goes through a symbolic link that leads nowhere")
		}
		// Root exists, so walking up from below it ends there at the latest.
		parent := filepath.Dir(at)
		if parent == at {
			return nil
		}
		at = parent
	}
}

// within reports whether path is root or below it.
func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// WriteFileAtomic writes content to a sibling temporary file, syncs it, and
// renames it into place. Callers retain ownership of multi-file transactions;
// this function guarantees only one-file replacement.
func WriteFileAtomic(path string, content []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".renart-write-*")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	cleanup := func() {
		_ = temp.Close()
		_ = os.Remove(tempPath)
	}
	if _, err := temp.Write(content); err != nil {
		cleanup()
		return err
	}
	if err := temp.Chmod(mode); err != nil {
		cleanup()
		return err
	}
	if err := temp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := temp.Close(); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	if err := os.Rename(tempPath, path); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	return nil
}
