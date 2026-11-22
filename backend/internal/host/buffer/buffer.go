package buffer

import (
	"sort"
	"sync"
)

// Defaults (design 1.6).
const (
	DefaultChunkSize = 1 << 20  // 1 MiB
	DefaultMaxChunks = 32       // 32 MiB
	DefaultMaxGap    = 64 << 10 // at most this far between clean points when possible
	DefaultLineGap   = 512      // line-feed clean points closer than this are skipped
)

// Config sizes a buffer. Tests use small values.
type Config struct {
	ChunkSize int
	MaxChunks int
	MaxGap    int // record a clean point at the first boundary this far past the last one
	LineGap   int // minimum distance between line-feed clean points
}

// DefaultConfig is the production configuration.
func DefaultConfig() Config {
	return Config{ChunkSize: DefaultChunkSize, MaxChunks: DefaultMaxChunks, MaxGap: DefaultMaxGap, LineGap: DefaultLineGap}
}

// Buffer is a bounded window of a session's output, addressed by absolute
// offsets. One goroutine appends; any number read from their own cursors.
type Buffer struct {
	cfg Config

	mu      sync.Mutex
	chunks  [][]byte // each has capacity ChunkSize; only the last may be partly filled
	start   uint64   // offset of chunks[0][0]
	end     uint64   // total bytes appended
	points  []uint64 // clean points in [start, end], ascending
	lastPt  uint64   // most recent clean point (kept even when trimmed)
	parser  Parser
	changed chan struct{} // closed and replaced on every append
}

// New returns an empty buffer. Offset 0 is a clean point.
func New(cfg Config) *Buffer {
	if cfg.ChunkSize <= 0 || cfg.MaxChunks <= 0 {
		cfg = DefaultConfig()
	}
	return &Buffer{cfg: cfg, points: []uint64{0}, changed: make(chan struct{})}
}

// Capacity is the largest window size.
func (b *Buffer) Capacity() int { return b.cfg.ChunkSize * b.cfg.MaxChunks }

// Append adds output. It returns the number of desktop notifications that the
// data completed.
func (b *Buffer) Append(p []byte) (notifications int) {
	if len(p) == 0 {
		return 0
	}
	b.mu.Lock()
	for i, c := range p {
		lf, n := b.parser.Step(c)
		if n {
			notifications++
		}
		pos := b.end + uint64(i) + 1
		if !b.parser.AtBoundary() {
			continue
		}
		if (lf && pos-b.lastPt >= uint64(b.cfg.LineGap)) || pos-b.lastPt >= uint64(b.cfg.MaxGap) {
			b.points = append(b.points, pos)
			b.lastPt = pos
		}
	}
	for len(p) > 0 {
		if len(b.chunks) == 0 || len(b.chunks[len(b.chunks)-1]) == b.cfg.ChunkSize {
			b.chunks = append(b.chunks, make([]byte, 0, b.cfg.ChunkSize))
		}
		last := &b.chunks[len(b.chunks)-1]
		n := min(len(p), b.cfg.ChunkSize-len(*last))
		*last = append(*last, p[:n]...)
		p = p[n:]
		b.end += uint64(n)
	}
	for len(b.chunks) > b.cfg.MaxChunks {
		b.chunks[0] = nil
		b.chunks = b.chunks[1:]
		b.start += uint64(b.cfg.ChunkSize)
	}
	i := sort.Search(len(b.points), func(i int) bool { return b.points[i] >= b.start })
	b.points = b.points[i:]
	close(b.changed)
	b.changed = make(chan struct{})
	b.mu.Unlock()
	return notifications
}

// Window returns the current [start, end).
func (b *Buffer) Window() (start, end uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.start, b.end
}

// Changed returns a channel that is closed at the next Append.
func (b *Buffer) Changed() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.changed
}

// CleanPoints returns a copy of the clean points in the window.
func (b *Buffer) CleanPoints() []uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]uint64(nil), b.points...)
}

// Read returns up to max bytes starting at from. If from is outside the
// window, reset is true and the data starts at the first clean point at or
// after the window start (or at the window start if the window holds no
// clean point, which needs a whole window of output without one). at is the
// offset of the returned data.
func (b *Buffer) Read(from uint64, max int) (data []byte, at uint64, reset bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if from < b.start || from > b.end {
		reset = true
		from = b.start
		if len(b.points) > 0 {
			from = b.points[0] // points are trimmed to >= start
		}
	}
	at = from
	n := int(min(uint64(max), b.end-from))
	data = make([]byte, 0, n)
	pos := b.start
	for _, c := range b.chunks {
		cend := pos + uint64(len(c))
		if from < cend && len(data) < n {
			lo := from - pos
			if from < pos {
				lo = 0
			}
			take := min(uint64(n-len(data)), uint64(len(c))-lo)
			data = append(data, c[lo:lo+take]...)
			from = pos + lo + take
		}
		pos = cend
	}
	return data, at, reset
}

// ReadFrom returns everything from from to the end (see Read).
func (b *Buffer) ReadFrom(from uint64) (data []byte, at uint64, reset bool) {
	return b.Read(from, b.Capacity())
}
