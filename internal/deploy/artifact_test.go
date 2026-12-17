package deploy

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestGenerateReleaseID(t *testing.T) {
	// Create a temp tarball file for hashing.
	dir := t.TempDir()
	tarball := filepath.Join(dir, "app.tar.gz")
	if err := os.WriteFile(tarball, []byte("tarball-content"), 0644); err != nil {
		t.Fatal(err)
	}

	ts := time.Date(2026, 3, 7, 12, 1, 2, 0, time.UTC)

	id, err := GenerateReleaseID(ts, tarball)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Should start with timestamp.
	if !strings.HasPrefix(id, "20260307T120102Z-") {
		t.Errorf("expected timestamp prefix 20260307T120102Z-, got %s", id)
	}

	// Hash suffix should be 12 hex chars.
	parts := strings.SplitN(id, "-", 2)
	if len(parts) != 2 {
		t.Fatalf("expected timestamp-hash format, got %s", id)
	}
	if len(parts[1]) != 12 {
		t.Errorf("expected 12-char hash suffix, got %d chars: %s", len(parts[1]), parts[1])
	}
}

func TestGenerateReleaseID_SameFileSameHash(t *testing.T) {
	dir := t.TempDir()
	tarball := filepath.Join(dir, "app.tar.gz")
	if err := os.WriteFile(tarball, []byte("same-content"), 0644); err != nil {
		t.Fatal(err)
	}

	ts := time.Date(2026, 3, 7, 12, 1, 2, 0, time.UTC)

	id1, err := GenerateReleaseID(ts, tarball)
	if err != nil {
		t.Fatal(err)
	}
	id2, err := GenerateReleaseID(ts, tarball)
	if err != nil {
		t.Fatal(err)
	}

	if id1 != id2 {
		t.Errorf("same file should produce same ID: %s vs %s", id1, id2)
	}
}

func TestGenerateReleaseID_DifferentFilesDifferentHash(t *testing.T) {
	dir := t.TempDir()
	tarball1 := filepath.Join(dir, "a.tar.gz")
	tarball2 := filepath.Join(dir, "b.tar.gz")
	if err := os.WriteFile(tarball1, []byte("content-a"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tarball2, []byte("content-b"), 0644); err != nil {
		t.Fatal(err)
	}

	ts := time.Date(2026, 3, 7, 12, 1, 2, 0, time.UTC)

	id1, err := GenerateReleaseID(ts, tarball1)
	if err != nil {
		t.Fatal(err)
	}
	id2, err := GenerateReleaseID(ts, tarball2)
	if err != nil {
		t.Fatal(err)
	}

	if id1 == id2 {
		t.Errorf("different files should produce different IDs: both %s", id1)
	}
}

func TestGenerateReleaseID_NonexistentFile(t *testing.T) {
	ts := time.Date(2026, 3, 7, 12, 1, 2, 0, time.UTC)
	_, err := GenerateReleaseID(ts, "/nonexistent/file.tar.gz")
	if err == nil {
		t.Fatal("expected error for nonexistent file")
	}
}

// Exercise the Ubuntu extraction script without requiring root. The server
// integration test checks the actual root:root ownership and app-user access.
func TestUnpackRelease(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("remote script uses GNU utilities")
	}
	for _, tc := range []struct {
		name, link, wantError string
	}{
		{"internal link", "bin/app", ""},
		{"staging name", "../release/bin/app", "realpath:"},
		{"outside link", "../artifact.tar.gz", "outside release"},
		{"absolute link", "/tmp", "absolute symlink"},
		{"metadata", "", "reserved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			dest := filepath.Join(parent, "app's new release")
			var buf bytes.Buffer
			gz := gzip.NewWriter(&buf)
			tw := tar.NewWriter(gz)
			entries := []tar.Header{
				{Name: "./", Typeflag: tar.TypeDir, Mode: 0777},
				{Name: "bin/", Typeflag: tar.TypeDir, Mode: 0700},
				{Name: "bin/app", Mode: 0700},
				{Name: "bin/alias", Typeflag: tar.TypeSymlink, Linkname: "../bin/app"},
				{Name: "private", Mode: 0600},
				{Name: "public", Mode: 0666},
				{Name: "executable", Mode: 06777},
			}
			if tc.link == "" {
				entries = append(entries, tar.Header{Name: ".verna/", Typeflag: tar.TypeDir, Mode: 0755})
			} else {
				entries = append(entries, tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: tc.link})
			}
			for _, h := range entries {
				if err := tw.WriteHeader(&h); err != nil {
					t.Fatal(err)
				}
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}

			owner := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
			run := func() (string, error) {
				cmd := exec.Command("sh", "-c", unpackReleaseCommand(dest, owner))
				cmd.Stdin = bytes.NewReader(buf.Bytes())
				out, err := cmd.CombinedOutput()
				return string(out), err
			}
			out, err := run()
			if tc.wantError != "" {
				if err == nil || !strings.Contains(out, tc.wantError) {
					t.Fatalf("expected %q, got %v: %s", tc.wantError, err, out)
				}
				if files, err := os.ReadDir(parent); err != nil || len(files) != 0 {
					t.Fatalf("failed unpack left files: %v, %v", files, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unpack: %v: %s", err, out)
			}
			for path, want := range map[string]os.FileMode{
				".": 0755, "bin": 0755, "bin/app": 0755, "link": 0755, "bin/alias": 0755,
				"private": 0644, "public": 0644, "executable": 0755,
			} {
				info, err := os.Stat(filepath.Join(dest, path))
				if err != nil {
					t.Fatal(err)
				}
				if got := info.Mode() &^ os.ModeDir; got != want {
					t.Errorf("%s mode = %v, want %v", path, got, want)
				}
			}
			if out, err := run(); err == nil || !strings.Contains(out, "already exists") {
				t.Fatalf("expected release collision, got %v: %s", err, out)
			}
		})
	}
}
