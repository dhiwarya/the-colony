// Package install installs and removes the daemon (C15, design section 4):
// a LaunchAgent on macOS, a systemd user service on Linux.
package install

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// Names.
const (
	LaunchLabel = "dev.agent-workspace.daemon"
	UnitName    = "agent-workspace.service"
	SignName    = "agent-workspace local signing"
	RulePath    = "/etc/sudoers.d/agent-workspace"
)

func xmlText(s string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

// Plist returns the LaunchAgent property list (design 4.1).
func Plist(args []string, logPath string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + LaunchLabel + `</string>
	<key>ProgramArguments</key>
	<array>
`)
	for _, a := range args {
		b.WriteString("\t\t<string>" + xmlText(a) + "</string>\n")
	}
	b.WriteString(`	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>AbandonProcessGroup</key>
	<true/>
	<key>ProcessType</key>
	<string>Interactive</string>
	<key>StandardOutPath</key>
	<string>` + xmlText(logPath) + `</string>
	<key>StandardErrorPath</key>
	<string>` + xmlText(logPath) + `</string>
</dict>
</plist>
`)
	return b.String()
}

// SystemdQuote quotes one ExecStart argument: double quotes, with `\` and
// `"` escaped, `%` doubled (specifiers) and `$` doubled (variables).
func SystemdQuote(s string) (string, error) {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == '"':
			b.WriteString(`\"`)
		case r == '%':
			b.WriteString("%%")
		case r == '$':
			b.WriteString("$$")
		case unicode.IsControl(r):
			return "", fmt.Errorf("control character in %q", s)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String(), nil
}

// Unit returns the systemd user service (design 4.2).
func Unit(args []string) (string, error) {
	var q []string
	for _, a := range args {
		s, err := SystemdQuote(a)
		if err != nil {
			return "", err
		}
		q = append(q, s)
	}
	return `[Unit]
Description=agent-workspace daemon
After=network-online.target

[Service]
ExecStart=` + strings.Join(q, " ") + `
Restart=on-failure
RestartSec=2

[Install]
WantedBy=default.target
`, nil
}

// SudoRule is the lid-closed admin rule (design 1.11): only the two pmset commands.
func SudoRule(user string) (string, error) {
	if user == "" || strings.ContainsFunc(user, func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.')
	}) {
		return "", errors.New("unexpected user name for the admin rule")
	}
	return "# Written by agent-workspace install --lid-closed-rule. Allows only these two commands.\n" +
		user + " ALL=(root) NOPASSWD: /usr/bin/pmset -a disablesleep 0, /usr/bin/pmset -a disablesleep 1\n", nil
}
