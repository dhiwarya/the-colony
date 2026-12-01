package testgen

import (
	"strings"
	"time"

	"pgregory.net/rapid"
)

// UploadName returns hostile and ordinary uploaded file names.
func UploadName() *rapid.Generator[string] {
	return rapid.OneOf(
		rapid.SampledFrom([]string{"", ".", "..", "../../x", "a/b", `C:\x\y.png`, ".bashrc", "...", " ", "screenshot.png", "Screen Shot 2026-11-23 at 10.00.00.png",
			"tab\there", "nl\nx", "\x00", "bad\xff\xfe.txt", strings.Repeat("a", 300) + ".png", strings.Repeat("é", 120), "👩‍💻.jpg", "e\u0301.txt", "con:nul", "a:b"}),
		rapid.StringOfN(rapid.RuneFrom([]rune("ab.-_ /\\:\x01é👍")), 0, 40, -1),
		rapid.String(),
		// long names, with and without an extension, around the 100-byte limit
		rapid.Custom(func(t *rapid.T) string {
			stem := strings.Repeat(rapid.SampledFrom([]string{"a", "é", "日"}).Draw(t, "ch"), rapid.IntRange(30, 120).Draw(t, "n"))
			return stem + rapid.SampledFrom([]string{"", ".png", ".tar.gz"}).Draw(t, "ext")
		}),
	)
}

// TakenNames returns existing names that collide with the cleaned name and its " (k)" forms.
func TakenNames(clean string) *rapid.Generator[[]string] {
	return rapid.Custom(func(t *rapid.T) []string {
		var out []string
		if rapid.IntRange(0, 3).Draw(t, "base") > 0 { // usually taken
			out = append(out, clean)
		}
		ext := ""
		if i := strings.LastIndex(clean, "."); i > 0 {
			ext = clean[i:]
		}
		stem := strings.TrimSuffix(clean, ext)
		for k := 2; k <= rapid.IntRange(2, 9).Draw(t, "upto"); k++ {
			if rapid.Bool().Draw(t, "k") {
				suffix := " (" + itoa(k) + ")"
				s := stem
				if len(s)+len(suffix)+len(ext) > 100 {
					s = s[:max(0, 100-len(suffix)-len(ext))]
				}
				out = append(out, s+suffix+ext)
			}
		}
		return out
	})
}

// SweepAge returns session ages around the 168-hour edge.
func SweepAge() *rapid.Generator[time.Duration] {
	return rapid.OneOf(
		rapid.SampledFrom([]time.Duration{0, 167*time.Hour + 54*time.Minute, 168 * time.Hour, 168*time.Hour + 6*time.Minute, 30 * 24 * time.Hour}),
		rapid.Map(rapid.Int64Range(0, int64(400*time.Hour)), func(n int64) time.Duration { return time.Duration(n) }),
	)
}

// ServicePath returns paths for service files: spaces, quotes, backslashes,
// %, $, &, <, ]]> and non-ASCII.
func ServicePath() *rapid.Generator[string] {
	return rapid.OneOf(
		rapid.SampledFrom([]string{"/home/agent/.agent-workspace/bin/agent-workspace", "/Users/My Name/.agent-workspace/bin/agent-workspace",
			`/tmp/it's "q"/a\b`, "/opt/100%/$HOME/x", "/a&b<c>/]]>/d", "/home/日本/é", "/x/%h %%"}),
		rapid.Map(rapid.StringOfN(rapid.RuneFrom([]rune(`ab /'"\%$&<>]é日-_.`)), 1, 30, -1), func(s string) string { return "/" + s }),
	)
}
