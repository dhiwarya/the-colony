package folders_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/api"
	"github.com/dhiwarya/the-colony/backend/internal/daemon/folders"
	"pgregory.net/rapid"
)

// model of design 1.12: by the first path element below home.
func modelGrant(home, path string) string {
	h := strings.TrimSuffix(home, "/")
	p := filepath.Clean(path)
	if !strings.HasPrefix(p, h+"/") {
		return "Full Disk Access"
	}
	first := strings.SplitN(strings.TrimPrefix(p, h+"/"), "/", 2)[0]
	switch first {
	case "Documents", "Desktop", "Downloads":
		return first
	}
	return "Full Disk Access"
}

// D12: the reported grant equals the model for any path.
func TestPropGrant(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		home := rapid.SampledFrom([]string{"/Users/me", "/Users/me/", "/home/agent"}).Draw(t, "home")
		h := strings.TrimSuffix(home, "/")
		first := rapid.SampledFrom([]string{"Documents", "Desktop", "Downloads", "Documents2", "documents", "Library", "My Documents", "..", "."}).Draw(t, "first")
		rest := rapid.SliceOfN(rapid.SampledFrom([]string{"project", "a b", "..", "Documents", "日本"}), 0, 3).Draw(t, "rest")
		var path string
		switch rapid.IntRange(0, 3).Draw(t, "where") {
		case 0:
			path = "/" + strings.Join(append([]string{"tmp", first}, rest...), "/")
		case 1:
			path = h
		default:
			path = h + "/" + strings.Join(append([]string{first}, rest...), "/")
		}
		if got, want := folders.GrantFor(home, path), modelGrant(home, path); got != want {
			t.Fatalf("GrantFor(%q, %q) = %q, model %q", home, path, got, want)
		}
	})
}

type deniedDir struct{}

func (deniedDir) Stat() (fs.FileInfo, error) { return nil, syscall.EPERM }
func (deniedDir) Read([]byte) (int, error)   { return 0, syscall.EPERM }
func (deniedDir) Close() error               { return nil }
func (deniedDir) ReadDir(int) ([]fs.DirEntry, error) {
	return nil, &fs.PathError{Op: "readdirent", Err: syscall.EPERM}
}

func TestCheck(t *testing.T) {
	dir := t.TempDir()
	c := folders.New(dir, true)
	if err := c.Check(dir); err != nil {
		t.Fatalf("readable folder: %v", err)
	}
	if e := api.AsError(c.Check(filepath.Join(dir, "missing"))); e.Code != api.CodeFolderNotFound {
		t.Fatalf("%+v", e)
	}
	f := filepath.Join(dir, "file")
	os.WriteFile(f, nil, 0o600)
	if e := api.AsError(c.Check(f)); e.Code != api.CodeFolderNotFound {
		t.Fatalf("a file: %+v", e)
	}
	docs := filepath.Join(dir, "Documents", "proj")
	os.MkdirAll(docs, 0o700)
	c.Open = func(string) (fs.ReadDirFile, error) { return deniedDir{}, nil } // what macOS does without the grant
	if e := api.AsError(c.Check(docs)); e.Code != api.CodeFolderPermission || e.Grant != "Documents" {
		t.Fatalf("%+v", e)
	}
	c.MacOS = false
	if e := api.AsError(c.Check(docs)); e.Code != api.CodeFolderUnreadable {
		t.Fatalf("linux: %+v", e)
	}
}
