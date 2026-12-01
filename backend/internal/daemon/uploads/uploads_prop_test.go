package uploads_test

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/uploads"
	"github.com/dhiwarya/the-colony/backend/internal/testgen"
	"pgregory.net/rapid"
)

func inside(dir, name string) bool {
	p := filepath.Join(dir, name)
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel == name && !strings.HasPrefix(rel, "..") && filepath.Dir(p) == dir
}

// D8: cleaned names are safe, and cleaning twice changes nothing.
func TestPropCleanName(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		in := testgen.UploadName().Draw(t, "name")
		c := uploads.CleanName(in)
		if c == "" || len(c) > uploads.MaxName || !utf8.ValidString(c) || strings.ContainsAny(c, "/\\:") || strings.HasPrefix(c, ".") {
			t.Fatalf("CleanName(%q) = %q", in, c)
		}
		for _, r := range c {
			if r < 0x20 || r == 0x7f {
				t.Fatalf("control character in %q", c)
			}
		}
		if !inside("/u/abcde23456", c) {
			t.Fatalf("%q escapes the folder", c)
		}
		if again := uploads.CleanName(c); again != c {
			t.Fatalf("not idempotent: %q -> %q", c, again)
		}
	})
}

// D14: the stored name is new in the folder, at most 100 bytes, valid UTF-8, inside.
func TestPropUnique(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		c := uploads.CleanName(testgen.UploadName().Draw(t, "name"))
		taken := testgen.TakenNames(c).Draw(t, "taken")
		got := uploads.Unique(c, func(n string) bool { return slices.Contains(taken, n) })
		if slices.Contains(taken, got) || len(got) > uploads.MaxName || !utf8.ValidString(got) || !inside("/u/x", got) {
			t.Fatalf("Unique(%q, %q) = %q", c, taken, got)
		}
		if !slices.Contains(taken, c) && got != c {
			t.Fatalf("a free name changed: %q -> %q", c, got)
		}
	})
}

// D15: the deleted set equals the model; live sessions are never deleted.
func TestPropSweep(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		now := testgen.Clock()
		var folders []uploads.Folder
		var want []string
		for i, kind := range rapid.SliceOfN(rapid.IntRange(0, 2), 0, 10).Draw(t, "kinds") {
			f := uploads.Folder{ID: testgen.ProjectID().Draw(t, "id") + itoa(i)}
			age := testgen.SweepAge().Draw(t, "age")
			switch kind {
			case 0: // live
				f.Live = true
				if rapid.Bool().Draw(t, "inHistory") {
					f.EndedAt = now.Add(-age)
				}
			case 1: // ended
				f.EndedAt = now.Add(-age)
				if age >= 168*time.Hour {
					want = append(want, f.ID)
				}
			case 2: // unknown
				want = append(want, f.ID)
			}
			folders = append(folders, f)
		}
		got := uploads.ToDelete(folders, now)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) && !(len(got) == 0 && len(want) == 0) {
			t.Fatalf("deleted %v, model %v", got, want)
		}
	})
}

func itoa(i int) string { return string(rune('a' + i%26)) }

func TestSaveAndSweep(t *testing.T) {
	root := t.TempDir()
	s, _ := uploads.New(root)
	p1, err := s.Save("abcde23456", "../shot.png", bytes.NewReader([]byte("one")))
	if err != nil || filepath.Base(p1) != "shot.png" || filepath.Dir(p1) != filepath.Join(root, "abcde23456") {
		t.Fatalf("%s %v", p1, err)
	}
	p2, _ := s.Save("abcde23456", "shot.png", bytes.NewReader([]byte("two")))
	if filepath.Base(p2) != "shot (2).png" {
		t.Fatalf("collision: %s", p2)
	}
	if b, _ := os.ReadFile(p1); string(b) != "one" {
		t.Fatal("first file overwritten")
	}
	if _, err := s.Save("../evil", "x", bytes.NewReader(nil)); err == nil {
		t.Fatal("bad session id accepted")
	}
	s.Dir("aaaaaaaaaa")
	s.Dir("bbbbbbbbbb")
	now := time.Now()
	del, _ := s.Sweep(map[string]bool{"bbbbbbbbbb": true}, map[string]time.Time{"abcde23456": now.Add(-8 * 24 * time.Hour)}, now)
	slices.Sort(del)
	if !slices.Equal(del, []string{"aaaaaaaaaa", "abcde23456"}) {
		t.Fatalf("swept %v", del)
	}
	if _, err := os.Stat(filepath.Join(root, "bbbbbbbbbb")); err != nil {
		t.Fatal("live folder deleted")
	}
}
