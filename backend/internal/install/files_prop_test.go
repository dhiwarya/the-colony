package install_test

import (
	"encoding/xml"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/dhiwarya/the-colony/backend/internal/install"
	"github.com/dhiwarya/the-colony/backend/internal/testgen"
	"pgregory.net/rapid"
)

// plistArgs reads ProgramArguments back with encoding/xml (the oracle).
func plistArgs(t *rapid.T, doc string) []string {
	type node struct {
		XMLName xml.Name
		Text    string `xml:",chardata"`
		Nodes   []node `xml:",any"`
	}
	var root struct {
		Dict node `xml:"dict"`
	}
	if err := xml.Unmarshal([]byte(doc), &root); err != nil {
		t.Fatalf("plist does not parse: %v", err)
	}
	ns := root.Dict.Nodes
	for i := 0; i+1 < len(ns); i++ {
		if ns[i].XMLName.Local == "key" && ns[i].Text == "ProgramArguments" {
			var out []string
			for _, s := range ns[i+1].Nodes {
				out = append(out, s.Text)
			}
			return out
		}
	}
	t.Fatal("no ProgramArguments")
	return nil
}

// unquoteSystemd is a reference parser for systemd's command-line rules for
// double-quoted words: backslash escapes (\\ and \"), %% for %, $$ for $.
func unquoteSystemd(line string) ([]string, error) {
	var out []string
	i := 0
	for i < len(line) {
		for i < len(line) && line[i] == ' ' {
			i++
		}
		if i >= len(line) {
			break
		}
		if line[i] != '"' {
			return nil, errors.New("unquoted word")
		}
		i++
		var w strings.Builder
		for {
			if i >= len(line) {
				return nil, errors.New("unterminated quote")
			}
			c := line[i]
			switch {
			case c == '"':
				i++
				out = append(out, w.String())
				goto next
			case c == '\\' && i+1 < len(line):
				w.WriteByte(line[i+1])
				i += 2
			case c == '%' && i+1 < len(line) && line[i+1] == '%':
				w.WriteByte('%')
				i += 2
			case c == '$' && i+1 < len(line) && line[i+1] == '$':
				w.WriteByte('$')
				i += 2
			case c == '%' || c == '$':
				return nil, errors.New("unescaped specifier or variable")
			default:
				w.WriteByte(c)
				i++
			}
		}
	next:
	}
	return out, nil
}

// D13: the plist and the systemd ExecStart line read back to the same arguments.
func TestPropServiceFiles(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		bin := testgen.ServicePath().Draw(t, "bin")
		args := []string{bin, "daemon"}
		if rapid.Bool().Draw(t, "extra") {
			args = append(args, "--owner", testgen.ServicePath().Draw(t, "owner"))
		}
		log := testgen.ServicePath().Draw(t, "log")
		if got := plistArgs(t, install.Plist(args, log)); !slices.Equal(got, args) {
			t.Fatalf("plist arguments %q, want %q", got, args)
		}
		unit, err := install.Unit(args)
		if err != nil {
			t.Fatal(err)
		}
		var exec string
		for _, l := range strings.Split(unit, "\n") {
			if v, ok := strings.CutPrefix(l, "ExecStart="); ok {
				exec = v
			}
		}
		got, err := unquoteSystemd(exec)
		if err != nil || !slices.Equal(got, args) {
			t.Fatalf("ExecStart %q reads back as %q (%v), want %q", exec, got, err, args)
		}
	})
}

func TestUnitAndRule(t *testing.T) {
	u, _ := install.Unit([]string{"/home/agent/.agent-workspace/bin/agent-workspace", "daemon"})
	for _, want := range []string{`ExecStart="/home/agent/.agent-workspace/bin/agent-workspace" "daemon"`, "Restart=on-failure", "WantedBy=default.target"} {
		if !strings.Contains(u, want) {
			t.Errorf("unit lacks %q:\n%s", want, u)
		}
	}
	if strings.Contains(u, "KillMode") {
		t.Error("KillMode must stay the default; hosts are in their own scopes")
	}
	if _, err := install.Unit([]string{"a\nb"}); err == nil {
		t.Error("newline accepted")
	}
	r, err := install.SudoRule("dhiwakusumah")
	if err != nil || !strings.Contains(r, "dhiwakusumah ALL=(root) NOPASSWD: /usr/bin/pmset -a disablesleep 0, /usr/bin/pmset -a disablesleep 1") {
		t.Fatalf("%q %v", r, err)
	}
	if _, err := install.SudoRule("x ALL=(ALL) ALL #"); err == nil {
		t.Fatal("injection accepted")
	}
}
