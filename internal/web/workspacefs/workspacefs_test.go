package workspacefs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPathIDRoundTrip(t *testing.T) {
	path := "pipelines/orders/assets/orders.sql"
	decoded, err := DecodePathID(EncodePathID(path))
	if err != nil {
		t.Fatal(err)
	}
	if decoded != path {
		t.Fatalf("decoded path = %q, want %q", decoded, path)
	}
}

func TestJoinRejectsEscapesAndAbsolutePaths(t *testing.T) {
	root := t.TempDir()
	for _, path := range []string{"../outside", "../../outside", filepath.Join(root, "outside")} {
		if joined, err := Join(root, path); err == nil {
			t.Fatalf("Join(%q) = %q without an error", path, joined)
		}
	}

	joined, err := Join(root, "pipelines/orders")
	if err != nil {
		t.Fatal(err)
	}
	if joined != filepath.Join(root, "pipelines", "orders") {
		t.Fatalf("joined path = %q", joined)
	}
}

func TestWriteFileAtomicCreatesParentAndLeavesFinalMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dashboards", "sales.dashboard.yml")
	if err := WriteFileAtomic(path, []byte("title: Sales\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "title: Sales\n" {
		t.Fatalf("content = %q", content)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %o, want 640", info.Mode().Perm())
	}
}

func TestJoinRefusesSymbolicLinksOutOfTheWorkspace(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The workspace root may itself be reached through a link, as /tmp is on macOS.
	realRoot := t.TempDir()
	root := filepath.Join(t.TempDir(), "workspace")
	if err := os.Symlink(realRoot, root); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(realRoot, "pipelines", "orders"), 0o755); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		"linked-dir":       outside,
		"linked-file.sql":  filepath.Join(outside, "secret.txt"),
		"dangling.sql":     filepath.Join(outside, "missing.sql"),
		"pipelines/shared": "orders", // inside, relative
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(realRoot, filepath.FromSlash(name))); err != nil {
			t.Fatal(err)
		}
	}

	for _, path := range []string{"linked-dir", "linked-dir/secret.txt", "linked-dir/new/file.sql", "linked-file.sql", "dangling.sql"} {
		if joined, err := Join(root, path); err == nil {
			t.Errorf("Join(%q) = %q without an error", path, joined)
		}
	}
	for _, path := range []string{"pipelines/orders", "pipelines/shared/asset.sql", "pipelines/new/deep/asset.sql", "new.sql"} {
		if _, err := Join(root, path); err != nil {
			t.Errorf("Join(%q): %v", path, err)
		}
	}
}
