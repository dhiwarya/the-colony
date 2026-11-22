package testgen

import "pgregory.net/rapid"

// TermPiece returns one piece of terminal output: text, multi-byte UTF-8,
// line ends, CSI, OSC (BEL and ST endings, OSC 9 with and without
// sub-commands, OSC 777), DCS, cancelled and incomplete sequences, or raw bytes.
func TermPiece() *rapid.Generator[[]byte] {
	str := func(s string) []byte { return []byte(s) }
	osc := rapid.Custom(func(t *rapid.T) []byte {
		body := rapid.SampledFrom([]string{
			"9;Build finished", "9;Approval needed: run `ls`?", "9;", "9;4;1;50", "9;4;0", "9;12", "9;3;x", "9;5 files",
			"777;notify;Codex;Done", "777;notify", "777;preexec", "0;window title", "2;t", "8;;https://x.y", "52;c;aGk=", "1337;x",
			"9;héllo 👋",
		}).Draw(t, "body")
		end := rapid.SampledFrom([]string{"\a", "\x1b\\", "", "\x1b[0m", "\x18"}).Draw(t, "end")
		return str("\x1b]" + body + end)
	})
	csi := rapid.Custom(func(t *rapid.T) []byte {
		params := rapid.StringOfN(rapid.SampledFrom([]rune("0123456789;?<=> ")), 0, 8, -1).Draw(t, "params")
		final := rapid.SampledFrom([]string{"m", "H", "J", "K", "h", "l", "A", "r", "~", "q", ""}).Draw(t, "final")
		return str("\x1b[" + params + final)
	})
	return rapid.OneOf(
		rapid.Map(rapid.StringOfN(rapid.RuneFrom([]rune(" abcdefghijklmnopqrstuvwxyzABCDEFXYZ0123456789.,:;!?-_=+*/()[]{}<>|~#$%&@^`'\\\"")), 1, 40, -1), str),
		rapid.Map(rapid.SampledFrom([]string{"é", "日本語", "👩‍💻", "e\u0301", "✓", "𝄞", "\u200d"}), str),
		rapid.Map(rapid.SampledFrom([]string{"\n", "\r\n", "\r", "\t", "\b", "\a"}), str),
		csi, osc,
		rapid.Map(rapid.SampledFrom([]string{"\x1bP1$r0m\x1b\\", "\x1b_apc\x1b\\", "\x1b(B", "\x1b7", "\x1b8", "\x1b=", "\x1b#8", "\x1b\x1b[1m"}), str),
		rapid.Map(rapid.SampledFrom([]string{"\x1b", "\x1b[", "\x1b]", "\x1b]9;cut", "\xe2\x9c", "\xf0\x9f", "\xc3", "\x80", "\xff", "\x18", "\x1a"}), str),
		rapid.SliceOfN(rapid.Byte(), 1, 8),
	)
}

// TermStream returns a stream of terminal output of up to about n pieces.
func TermStream(n int) *rapid.Generator[[]byte] {
	return rapid.Custom(func(t *rapid.T) []byte {
		pieces := rapid.SliceOfN(TermPiece(), 0, n).Draw(t, "pieces")
		var b []byte
		for _, p := range pieces {
			b = append(b, p...)
		}
		return b
	})
}
