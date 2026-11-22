// Package buffer holds a session's recent terminal output and the small
// terminal parser that finds clean points and desktop-notification escapes.
package buffer

import "bytes"

type pstate uint8

const (
	sGround   pstate = iota
	sEsc             // after ESC
	sEscInter        // ESC + intermediate bytes
	sCSI
	sOSC
	sOSCEsc // ESC inside OSC, expecting '\'
	sStr    // DCS, SOS, PM, APC
	sStrEsc
)

const (
	esc = 0x1b
	bel = 0x07
	can = 0x18
	sub = 0x1a
)

// maxOSCKeep is how much of an OSC payload is kept to classify it.
const maxOSCKeep = 256

// Parser follows a terminal byte stream across chunk boundaries.
//
// A position is a boundary when the parser is in ground state and not inside a
// UTF-8 sequence. Only boundary positions are used as clean points.
type Parser struct {
	st   pstate
	need int // UTF-8 continuation bytes still expected
	osc  []byte
	oscN int // full OSC payload length (osc may be truncated)
}

// AtBoundary reports whether the current position is a boundary.
func (p *Parser) AtBoundary() bool { return p.st == sGround && p.need == 0 }

// Step consumes one byte. It reports whether that byte was a line feed
// in ground state and whether it completed a desktop notification.
func (p *Parser) Step(b byte) (lineFeed, notify bool) {
	switch p.st {
	case sGround:
		if p.need > 0 {
			if b >= 0x80 && b <= 0xbf {
				p.need--
				return false, false
			}
			p.need = 0 // invalid sequence: this byte starts fresh
		}
		switch {
		case b == esc:
			p.st = sEsc
		case b == '\n':
			return true, false
		case b >= 0xc2 && b <= 0xdf:
			p.need = 1
		case b >= 0xe0 && b <= 0xef:
			p.need = 2
		case b >= 0xf0 && b <= 0xf4:
			p.need = 3
		}
	case sEsc:
		p.escByte(b)
	case sEscInter:
		switch {
		case b == esc:
			p.st = sEsc
		case b == can || b == sub:
			p.st = sGround
		case b >= 0x30 && b <= 0x7e:
			p.st = sGround
		}
	case sCSI:
		switch {
		case b == esc:
			p.st = sEsc
		case b == can || b == sub:
			p.st = sGround
		case b >= 0x40 && b <= 0x7e:
			p.st = sGround
		}
	case sOSC:
		switch b {
		case bel:
			p.st = sGround
			return false, p.finishOSC()
		case esc:
			p.st = sOSCEsc
		case can, sub:
			p.st = sGround
		default:
			if len(p.osc) < maxOSCKeep {
				p.osc = append(p.osc, b)
			}
			p.oscN++
		}
	case sOSCEsc:
		if b == '\\' {
			p.st = sGround
			return false, p.finishOSC()
		}
		p.escByte(b) // the OSC was cut off; this ESC starts a new sequence
	case sStr:
		switch b {
		case esc:
			p.st = sStrEsc
		case can, sub:
			p.st = sGround
		}
	case sStrEsc:
		if b == '\\' {
			p.st = sGround
		} else {
			p.escByte(b)
		}
	}
	return false, false
}

// escByte handles the byte after ESC.
func (p *Parser) escByte(b byte) {
	switch {
	case b == '[':
		p.st = sCSI
	case b == ']':
		p.st = sOSC
		p.osc = p.osc[:0]
		p.oscN = 0
	case b == 'P' || b == 'X' || b == '^' || b == '_':
		p.st = sStr
	case b == esc:
		p.st = sEsc
	case b == can || b == sub:
		p.st = sGround
	case b >= 0x20 && b <= 0x2f:
		p.st = sEscInter
	default:
		p.st = sGround
	}
}

func (p *Parser) finishOSC() bool { return IsNotification(p.osc) }

// IsNotification reports whether an OSC payload is a desktop notification:
// OSC 9 with text (not a ConEmu sub-command such as "9;4;..."), or
// OSC 777 "notify".
func IsNotification(payload []byte) bool {
	if rest, ok := bytes.CutPrefix(payload, []byte("9;")); ok {
		return len(rest) > 0 && !isSubcommand(rest)
	}
	if rest, ok := bytes.CutPrefix(payload, []byte("777;")); ok {
		return bytes.Equal(rest, []byte("notify")) || bytes.HasPrefix(rest, []byte("notify;"))
	}
	return false
}

// isSubcommand matches digits followed by ';' or the end.
func isSubcommand(s []byte) bool {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return i > 0 && (i == len(s) || s[i] == ';')
}
