package api_test

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/api"
	"github.com/dhiwarya/the-colony/backend/internal/testgen"
	"pgregory.net/rapid"
)

func roundTrip[T any](t *rapid.T, v T, norm func(*T)) {
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var got T
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if norm != nil {
		norm(&v)
		norm(&got)
	}
	if !reflect.DeepEqual(v, got) {
		t.Fatalf("round trip changed the value:\n in  %#v\n out %#v", v, got)
	}
}

func utc(t *time.Time) {
	if !t.IsZero() {
		*t = t.UTC()
	}
}

// D10: the API types decode back to the same value.
func TestPropAPITypesRoundTrip(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		roundTrip(t, testgen.MachineInfo().Draw(t, "machine"), func(m *api.MachineInfo) {
			if len(m.Agents) == 0 {
				m.Agents = nil
			}
			if len(m.Shells) == 0 {
				m.Shells = nil
			}
		})
		roundTrip(t, testgen.SessionSummary().Draw(t, "summary"), func(s *api.SessionSummary) {
			utc(&s.LastInputAt)
			utc(&s.StartedAt)
			utc(&s.ChangedAt)
			utc(&s.EndedAt)
		})
		roundTrip(t, testgen.SessionSpecInput().Draw(t, "spec"), nil)
		roundTrip(t, testgen.Project().Draw(t, "project"), nil)
		roundTrip(t, api.PowerStatus{Supported: rapid.Bool().Draw(t, "a"), IdleSleepHeld: rapid.Bool().Draw(t, "b"), LidClosedMode: rapid.Bool().Draw(t, "c")}, nil)
		e := api.ErrorBody{Error: api.Error{Code: rapid.SampledFrom([]string{api.CodeBadRequest, api.CodeFolderPermission}).Draw(t, "code"),
			Message: testgen.UTF8Text().Draw(t, "msg"), Grant: rapid.SampledFrom([]string{"", "Documents", "Full Disk Access"}).Draw(t, "grant")}}
		roundTrip(t, e, nil)
		roundTrip(t, testgen.ExitRecord().Draw(t, "record"), func(r *api.SessionRecord) { utc(&r.StartedAt); utc(&r.EndedAt) })
	})
}

// D16: validation results equal the rules in design 1.4.
func TestPropValidation(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		// limit
		text := testgen.LimitText().Draw(t, "limit")
		got, err := api.ParseLimit(text)
		want, wantErr := modelLimit(text)
		if (err != nil) != wantErr || (!wantErr && got != want) {
			t.Fatalf("ParseLimit(%q) = %d, %v; model %d, err %v", text, got, err, want, wantErr)
		}
		// body size
		n := rapid.OneOf(rapid.SampledFrom([]int{api.MaxBody - 1, api.MaxBody, api.MaxBody + 1}), rapid.IntRange(2, 2*api.MaxBody)).Draw(t, "body")
		body := `{"x":"` + strings.Repeat("a", max(n-8, 0)) + `"}`
		var v map[string]any
		derr := api.DecodeBody(bytes.NewReader([]byte(body)), &v)
		tooLarge := derr != nil && api.AsError(derr).Code == api.CodeTooLarge
		if (len(body) > api.MaxBody) != tooLarge || (len(body) <= api.MaxBody && derr != nil) {
			t.Fatalf("body of %d bytes: %v", len(body), derr)
		}
		// project id
		id := rapid.OneOf(testgen.ProjectID(), rapid.StringN(0, 12, -1)).Draw(t, "id")
		if api.ValidProjectID(id) != modelID(id) {
			t.Fatalf("ValidProjectID(%q)", id)
		}
		// path
		p := rapid.OneOf(testgen.AbsPath(), rapid.SampledFrom([]string{"", "rel", "./x", "/a/../b", "//x//y/", "/"})).Draw(t, "path")
		cp, perr := api.CleanPath(p)
		if filepath.IsAbs(p) && utf8.ValidString(p) && !strings.ContainsRune(p, 0) {
			if perr != nil || cp != filepath.Clean(p) {
				t.Fatalf("CleanPath(%q) = %q, %v", p, cp, perr)
			}
		} else if perr == nil {
			t.Fatalf("CleanPath(%q) accepted", p)
		}
		// name
		name := testgen.AnyName().Draw(t, "name")
		if api.ValidName(name) != modelName(name) {
			t.Fatalf("ValidName(%q)", name)
		}
	})
}

func modelLimit(s string) (int, bool) {
	if s == "" {
		return 50, false
	}
	body := strings.TrimPrefix(strings.TrimPrefix(s, "+"), "-")
	if body == "" || strings.Trim(body, "0123456789") != "" || (len(s) > len(body)+1) {
		return 0, true
	}
	if strings.HasPrefix(s, "-") {
		return 1, false
	}
	n, err := strconv.ParseUint(body, 10, 64)
	if err != nil || n > 500 {
		return 500, false
	}
	return max(int(n), 1), false
}

func modelID(s string) bool {
	if len(s) != 10 {
		return false
	}
	return strings.Trim(s, "abcdefghijklmnopqrstuvwxyz234567") == ""
}

func modelName(s string) bool {
	if s == "" || len(s) > 64 || !utf8.ValidString(s) {
		return false
	}
	return !strings.ContainsFunc(s, unicode.IsControl)
}

func TestValidateSpec(t *testing.T) {
	ok := api.SessionSpec{Agent: "claude", Folder: "/tmp//x/", Prompt: "hi"}
	if err := api.ValidateSpec(&ok); err != nil || ok.Folder != "/tmp/x" || ok.Cols != 120 || ok.Rows != 40 {
		t.Fatalf("%+v %v", ok, err)
	}
	bad := []api.SessionSpec{
		{Agent: "vim", Folder: "/tmp"},
		{Agent: "claude"},
		{Agent: "claude", Folder: "/tmp", ProjectID: "abcde23456"},
		{Agent: "claude", Folder: "tmp"},
		{Agent: "shell", Folder: "/tmp", Prompt: "x"},
		{Agent: "claude", ProjectID: "ABC"},
		{Agent: "shell", Folder: "/tmp", Shell: "zsh"},
	}
	for _, b := range bad {
		if api.ValidateSpec(&b) == nil {
			t.Errorf("accepted %+v", b)
		}
	}
	big := api.SessionSpec{Agent: "codex", Folder: "/tmp", Cols: 5000, Rows: 1}
	api.ValidateSpec(&big)
	if big.Cols != 1000 || big.Rows != 2 {
		t.Fatalf("not clamped: %+v", big)
	}
}
