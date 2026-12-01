package testgen

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/api"
	"github.com/dhiwarya/the-colony/backend/internal/session"
	"pgregory.net/rapid"
)

// Name returns machine and project names at and around the 1 and 64 byte edges.
func Name() *rapid.Generator[string] {
	return rapid.OneOf(
		rapid.SampledFrom([]string{"a", "T490", "Dhiwa's MacBook Air", "日本語のマシン", "👩‍💻 box", strings.Repeat("x", 64), strings.Repeat("é", 32)}),
		rapid.StringOfN(rapid.RuneFrom([]rune("abcXYZ 0-9_'.日é👍")), 1, 20, 64),
	)
}

// AnyName also returns invalid names: empty, 65 bytes, control characters.
func AnyName() *rapid.Generator[string] {
	return rapid.OneOf(Name(), rapid.SampledFrom([]string{"", strings.Repeat("x", 65), "a\nb", "tab\there", "\x00", "bad\xff"}))
}

// ProjectID returns a valid project ID.
func ProjectID() *rapid.Generator[string] {
	return rapid.Map(IDBits(), session.IDFromBits)
}

// Project returns a valid project.
func Project() *rapid.Generator[api.Project] {
	return rapid.Custom(func(t *rapid.T) api.Project {
		return api.Project{ID: ProjectID().Draw(t, "id"), Name: Name().Draw(t, "name"), Path: AbsPath().Draw(t, "path")}
	})
}

// Settings returns settings with edge ports, names and tag lists.
func Settings() *rapid.Generator[api.Settings] {
	return rapid.Custom(func(t *rapid.T) api.Settings {
		return api.Settings{
			Name:          Name().Draw(t, "name"),
			Port:          rapid.OneOf(rapid.SampledFrom([]int{1, 443, 8443, 65535}), rapid.IntRange(1, 65535)).Draw(t, "port"),
			Owner:         rapid.SampledFrom([]string{"dhewarya@gmail.com", "someone@example.com", ""}).Draw(t, "owner"),
			TrustedTags:   rapid.SliceOfN(rapid.SampledFrom([]string{"tag:agentbox", "tag:server", "tag:x-y_z"}), 0, 3).Draw(t, "tags"),
			LidClosedMode: rapid.Bool().Draw(t, "lid"),
		}
	})
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// PushKeys returns a real P-256 key pair (generated per draw).
func PushKeys() *rapid.Generator[api.PushKeys] {
	return rapid.Custom(func(t *rapid.T) api.PushKeys {
		k, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return api.PushKeys{PublicKey: b64(k.PublicKey().Bytes()), PrivateKey: b64(k.Bytes()), CreatedAt: Time().Draw(t, "at"),
			Source: rapid.SampledFrom([]string{"dhiwas-macbook-air.tailcbfa77.ts.net", "t490.tailcbfa77.ts.net"}).Draw(t, "src")}
	})
}

// Subscription returns a push subscription with long and short endpoints.
func Subscription() *rapid.Generator[api.Subscription] {
	return rapid.Custom(func(t *rapid.T) api.Subscription {
		host := rapid.SampledFrom([]string{"https://web.push.apple.com/", "https://fcm.googleapis.com/fcm/send/", "https://updates.push.services.mozilla.com/wpush/v2/"}).Draw(t, "host")
		return api.Subscription{
			DeviceID:  rapid.StringMatching(`[a-z0-9-]{1,36}`).Draw(t, "dev"),
			Endpoint:  host + rapid.StringMatching(`[A-Za-z0-9_-]{1,400}`).Draw(t, "path"),
			Keys:      api.SubscriptionKeys{P256dh: b64(rapid.SliceOfN(rapid.Byte(), 65, 65).Draw(t, "p")), Auth: b64(rapid.SliceOfN(rapid.Byte(), 16, 16).Draw(t, "a"))},
			CreatedAt: Time().Draw(t, "c"),
			LastOKAt:  OptionalTime().Draw(t, "ok"),
		}
	})
}

// Notified returns maps of 0 to 50 sessions to a state.
func Notified() *rapid.Generator[map[string]string] {
	return rapid.MapOfN(ProjectID(), rapid.SampledFrom([]string{"waiting", "done", "failed", "running"}), 0, 50)
}

// SessionSummary returns API session summaries.
func SessionSummary() *rapid.Generator[api.SessionSummary] {
	return rapid.Custom(func(t *rapid.T) api.SessionSummary {
		s := api.SessionSummary{
			ID: ProjectID().Draw(t, "id"), Agent: rapid.SampledFrom([]string{"claude", "codex", "shell"}).Draw(t, "agent"),
			Folder: AbsPath().Draw(t, "folder"), Owner: rapid.SampledFrom([]string{"", "dhewarya@gmail.com"}).Draw(t, "owner"),
			State:  rapid.SampledFrom([]string{"starting", "running", "waiting", "done", "exited", "failed"}).Draw(t, "state"),
			Prev:   rapid.SampledFrom([]string{"", "starting", "running", "waiting", "done"}).Draw(t, "prev"),
			Reason: rapid.SampledFrom([]string{"", "output", "idle", "hook:stop", "stopped", "exit"}).Draw(t, "reason"),
			Turns:  rapid.IntRange(0, 1000).Draw(t, "turns"), Clients: rapid.IntRange(0, 20).Draw(t, "clients"),
			LastInputAt: OptionalTime().Draw(t, "li"), StartedAt: Time().Draw(t, "st"), ChangedAt: Time().Draw(t, "ch"),
			EndedAt: OptionalTime().Draw(t, "end"), Signal: rapid.SampledFrom([]string{"", "SIGKILL"}).Draw(t, "sig"),
		}
		if rapid.Bool().Draw(t, "hasCode") {
			c := rapid.IntRange(-1, 255).Draw(t, "code")
			s.Code = &c
		}
		return s
	})
}

// MachineInfo returns machine info values.
func MachineInfo() *rapid.Generator[api.MachineInfo] {
	return rapid.Custom(func(t *rapid.T) api.MachineInfo {
		return api.MachineInfo{
			Name: Name().Draw(t, "name"), DNSName: rapid.SampledFrom([]string{"t490.tailcbfa77.ts.net", "dhiwas-macbook-air.tailcbfa77.ts.net"}).Draw(t, "dns"),
			OS: rapid.SampledFrom([]string{"darwin", "linux"}).Draw(t, "os"), Arch: rapid.SampledFrom([]string{"arm64", "amd64"}).Draw(t, "arch"),
			Version: rapid.StringMatching(`[0-9]\.[0-9]{1,2}\.[0-9]{1,2}(-dev)?`).Draw(t, "v"), APIVersions: []int{1}, ProtocolVersions: []int{1},
			Port: rapid.IntRange(1, 65535).Draw(t, "port"), Owner: "dhewarya@gmail.com",
			Agents: rapid.SliceOfN(rapid.Custom(func(t *rapid.T) api.AgentStatus {
				return api.AgentStatus{Kind: rapid.SampledFrom([]string{"claude", "codex"}).Draw(t, "k"), Installed: rapid.Bool().Draw(t, "i"),
					Path: AbsPath().Draw(t, "p"), SignedIn: rapid.SampledFrom([]string{"yes", "no", "unknown"}).Draw(t, "s"), LoginCommand: "claude auth login"}
			}), 0, 2).Draw(t, "agents"),
			Shells: rapid.SliceOfN(rapid.Custom(func(t *rapid.T) api.Shell {
				return api.Shell{Path: AbsPath().Draw(t, "p"), Name: Name().Draw(t, "n"), Default: rapid.Bool().Draw(t, "d")}
			}), 0, 4).Draw(t, "shells"),
			Power: api.PowerStatus{Supported: rapid.Bool().Draw(t, "ps"), IdleSleepHeld: rapid.Bool().Draw(t, "ih"), LidClosedAvailable: rapid.Bool().Draw(t, "la"),
				LidClosedMode: rapid.Bool().Draw(t, "lm"), LidClosedActive: rapid.Bool().Draw(t, "lac")},
		}
	})
}

// SessionSpecInput returns API session specs, valid and not.
func SessionSpecInput() *rapid.Generator[api.SessionSpec] {
	return rapid.Custom(func(t *rapid.T) api.SessionSpec {
		s := api.SessionSpec{Agent: rapid.SampledFrom([]string{"claude", "codex", "shell", "vim", ""}).Draw(t, "agent")}
		switch rapid.IntRange(0, 3).Draw(t, "where") {
		case 0:
			s.Folder = AbsPath().Draw(t, "folder")
		case 1:
			s.ProjectID = rapid.OneOf(ProjectID(), rapid.SampledFrom([]string{"short", "ABCDEFGHIJ"})).Draw(t, "project")
		case 2:
			s.Folder = rapid.SampledFrom([]string{"relative/dir", "~/x", "/a/../b", "//double//slash/"}).Draw(t, "folder")
		}
		if rapid.Bool().Draw(t, "hasPrompt") {
			s.Prompt = UTF8Text().Draw(t, "prompt")
		}
		s.Cols, s.Rows = Size().Draw(t, "cols"), Size().Draw(t, "rows")
		return s
	})
}

// LimitText returns history limit texts around the rules.
func LimitText() *rapid.Generator[string] {
	return rapid.OneOf(
		rapid.SampledFrom([]string{"", "0", "-1", "1", "50", "500", "501", "1e3", "x", " 5", "5 ", "+7", "99999999999999999999", "-99999999999999999999", "0x10"}),
		rapid.Map(rapid.IntRange(-1000, 2000), func(n int) string { return strings.TrimSpace(strings.Repeat(" ", 0)) + itoa(n) }),
	)
}

func itoa(n int) string {
	neg := n < 0
	if neg {
		n = -n
	}
	var b [24]byte
	i := len(b)
	for {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
		if n == 0 {
			break
		}
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// RecordSequence returns history operations: appends (true) mixed with
// reloads (false), with totals around the limit.
func HistoryOps(limit int) *rapid.Generator[[]bool] {
	return rapid.Custom(func(t *rapid.T) []bool {
		total := rapid.OneOf(rapid.SampledFrom([]int{0, 1, limit - 1, limit, limit + 1, 2*limit + 3}), rapid.IntRange(0, 3*limit)).Draw(t, "total")
		var ops []bool
		for range total {
			ops = append(ops, true)
			if rapid.IntRange(0, 9).Draw(t, "reload") == 0 {
				ops = append(ops, false)
			}
		}
		return ops
	})
}

// Clock returns a start time for fake clocks.
func Clock() time.Time { return time.Date(2026, 11, 23, 8, 0, 0, 0, time.UTC) }
