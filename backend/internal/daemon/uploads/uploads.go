// Package uploads stores files and pasted images per session, outside your
// projects (C11, design 1.10).
package uploads

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/api"
	"github.com/dhiwarya/the-colony/backend/internal/session"
)

// MaxName is the longest stored file name in bytes.
const MaxName = 100

// Retention is how long a session's uploads are kept after it ends (Q5 = A).
const Retention = 7 * 24 * time.Hour

// CleanName makes an uploaded name safe: base name only, no separators or
// control characters, no leading dot, at most 100 bytes on a UTF-8 boundary,
// "upload" if nothing is left.
func CleanName(name string) string {
	name = strings.ToValidUTF8(name, "_")
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r == '/' || r == '\\' || r == ':' || unicode.IsControl(r) || r == utf8.RuneError:
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	name = strings.TrimSpace(b.String())
	if name == "" || name == "." || name == ".." {
		return "upload"
	}
	if strings.HasPrefix(name, ".") {
		name = "_" + name
	}
	return truncate(name, MaxName)
}

// truncate cuts s to at most n bytes on a rune boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// Unique returns name, or "stem (k).ext" for the first k >= 2 that isn't
// taken, shortening the stem so the result stays within 100 bytes.
func Unique(name string, taken func(string) bool) string {
	if !taken(name) {
		return name
	}
	ext := filepath.Ext(name)
	if len(ext) > 20 || ext == name {
		ext = ""
	}
	stem := strings.TrimSuffix(name, ext)
	for k := 2; ; k++ {
		suffix := fmt.Sprintf(" (%d)", k)
		cand := truncate(stem, MaxName-len(suffix)-len(ext)) + suffix + ext
		if !taken(cand) {
			return cand
		}
	}
}

// Store saves uploads under root/<session id>/.
type Store struct{ root string }

// New uses root (created 0700).
func New(root string) (*Store, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	return &Store{root: root}, nil
}

// Dir returns (and creates) the folder for a session.
func (s *Store) Dir(id string) (string, error) {
	if !session.ValidID(id) {
		return "", errors.New("bad session id")
	}
	d := filepath.Join(s.root, id)
	return d, os.MkdirAll(d, 0o700)
}

// Save writes r as a new file in the session's folder and returns its
// absolute path. At most api.MaxUpload bytes are accepted.
func (s *Store) Save(id, name string, r io.Reader) (string, error) {
	dir, err := s.Dir(id)
	if err != nil {
		return "", err
	}
	final := Unique(CleanName(name), func(n string) bool {
		_, err := os.Lstat(filepath.Join(dir, n))
		return err == nil
	})
	tmp, err := os.CreateTemp(dir, ".upload-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, io.LimitReader(r, api.MaxUpload+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	if n > api.MaxUpload {
		return "", api.Errorf(413, api.CodeTooLarge, "uploads are limited to %d MiB", api.MaxUpload>>20)
	}
	dst := filepath.Join(dir, final)
	if err := os.Link(tmp.Name(), dst); err != nil { // fails if the name was taken meanwhile
		return "", err
	}
	return dst, nil
}

// Folder is one session folder for the sweep.
type Folder struct {
	ID      string
	Live    bool      // the session is running or lingering on this machine
	EndedAt time.Time // zero if the session isn't in the history
}

// ToDelete returns the folders the sweep removes at now: ended 7 days ago or
// more, or neither live nor in the history. Live folders are never removed.
func ToDelete(folders []Folder, now time.Time) []string {
	var out []string
	for _, f := range folders {
		switch {
		case f.Live:
		case f.EndedAt.IsZero():
			out = append(out, f.ID)
		case !now.Before(f.EndedAt.Add(Retention)):
			out = append(out, f.ID)
		}
	}
	return out
}

// Sweep deletes old folders. live and ended describe the sessions known now.
func (s *Store) Sweep(live map[string]bool, ended map[string]time.Time, now time.Time) ([]string, error) {
	ents, err := os.ReadDir(s.root)
	if err != nil {
		return nil, err
	}
	var folders []Folder
	for _, e := range ents {
		if !e.IsDir() || !session.ValidID(e.Name()) {
			continue
		}
		folders = append(folders, Folder{ID: e.Name(), Live: live[e.Name()], EndedAt: ended[e.Name()]})
	}
	del := ToDelete(folders, now)
	for _, id := range del {
		os.RemoveAll(filepath.Join(s.root, id))
	}
	return del, nil
}
