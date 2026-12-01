// Package folders checks that a session's folder can be opened and, on
// macOS, names the missing privacy grant (C13, design 1.12).
package folders

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/api"
)

// Grants on macOS.
const (
	GrantDocuments      = "Documents"
	GrantDesktop        = "Desktop"
	GrantDownloads      = "Downloads"
	GrantFullDiskAccess = "Full Disk Access"
)

// GrantFor returns the macOS grant that covers path under home: the first
// folder below home if it is Documents, Desktop or Downloads, otherwise Full
// Disk Access.
func GrantFor(home, path string) string {
	rel, err := filepath.Rel(filepath.Clean(home), filepath.Clean(path))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || filepath.IsAbs(rel) {
		return GrantFullDiskAccess
	}
	first, _, _ := strings.Cut(rel, string(filepath.Separator))
	switch first {
	case "Documents":
		return GrantDocuments
	case "Desktop":
		return GrantDesktop
	case "Downloads":
		return GrantDownloads
	}
	return GrantFullDiskAccess
}

// Checker checks folders.
type Checker struct {
	Home  string
	MacOS bool
	// Open opens a folder (tests replace it).
	Open func(string) (fs.ReadDirFile, error)
}

// New returns a checker for this system.
func New(home string, macOS bool) *Checker {
	return &Checker{Home: home, MacOS: macOS, Open: func(p string) (fs.ReadDirFile, error) { return os.Open(p) }}
}

// Check opens folder and reads one entry. Errors are API errors:
// folder_not_found, folder_permission (macOS, with the grant), or
// folder_unreadable.
func (c *Checker) Check(folder string) error {
	fi, err := os.Stat(folder)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return api.Errorf(400, api.CodeFolderNotFound, "%s does not exist", folder)
	case err == nil && !fi.IsDir():
		return api.Errorf(400, api.CodeFolderNotFound, "%s is not a folder", folder)
	}
	f, oerr := c.Open(folder)
	if oerr == nil {
		_, oerr = f.ReadDir(1)
		f.Close()
		if errors.Is(oerr, io.EOF) {
			oerr = nil
		}
	}
	if err == nil && oerr == nil {
		return nil
	}
	if err == nil {
		err = oerr
	}
	if c.MacOS && (errors.Is(err, syscall.EPERM) || errors.Is(err, fs.ErrPermission)) {
		g := GrantFor(c.Home, folder)
		e := api.Errorf(403, api.CodeFolderPermission, "macOS needs the %s permission for agent-workspace to open %s", g, folder)
		e.Grant = g
		return e
	}
	return api.Errorf(403, api.CodeFolderUnreadable, "%s can't be opened: %v", folder, err)
}
