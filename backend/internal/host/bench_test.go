package host_test

import (
	"fmt"
	"net"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/host"
	"github.com/dhiwarya/the-colony/backend/internal/host/buffer"
	"github.com/dhiwarya/the-colony/backend/internal/protocol"
)

// benchClient is a synchronous client for benchmarks.
func benchClient(b *testing.B, addr string) net.Conn {
	c, err := net.Dial("unix", addr)
	if err != nil {
		b.Fatal(err)
	}
	protocol.WriteFrame(c, protocol.Hello{Versions: []int{1}, Role: protocol.RoleClient, Client: "bench"})
	if _, err := protocol.ReadFrame(c); err != nil {
		b.Fatal(err)
	}
	protocol.WriteFrame(c, protocol.Attach{Cols: 120, Rows: 40})
	return c
}

// readUntil reads Output until sub appears.
func readUntil(b *testing.B, c net.Conn, sub string) int {
	var seen strings.Builder
	n := 0
	for {
		m, err := protocol.ReadFrame(c)
		if err != nil {
			b.Fatal(err)
		}
		if o, ok := m.(protocol.Output); ok {
			n += len(o.Data)
			seen.Write(o.Data)
			if strings.Contains(seen.String(), sub) {
				return n
			}
			if s := seen.String(); len(s) > 4096 {
				seen.Reset()
				seen.WriteString(s[len(s)-64:])
			}
		}
	}
}

// BenchmarkRoundTrip: Input frame -> host -> PTY -> stub agent -> PTY -> host
// -> Output frame. It includes both directions and the stub, so it bounds the
// host's own latency from above (design 2.1: under 5 ms p99 each way).
func BenchmarkRoundTrip(b *testing.B) {
	h := startHost(b, hostCfg{spec: nil})
	c := benchClient(b, h.addr)
	defer c.Close()
	readUntil(b, c, "stub ready")
	lat := make([]time.Duration, 0, b.N)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start := time.Now()
		protocol.WriteFrame(c, protocol.Input{Data: []byte(fmt.Sprintf("ping %d\r", i))})
		readUntil(b, c, fmt.Sprintf("pong %d\r", i)) // the PTY turns the stub's "\r\n" into "\r\r\n"
		lat = append(lat, time.Since(start))
	}
	b.StopTimer()
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	p := func(q float64) time.Duration { return lat[min(len(lat)-1, int(q*float64(len(lat))))] }
	b.ReportMetric(float64(p(0.5).Microseconds()), "p50-µs")
	b.ReportMetric(float64(p(0.99).Microseconds()), "p99-µs")
}

// BenchmarkThroughput: the stub writes 64 MiB as fast as it can; one client
// reads it all. Checks that no bytes are lost (design 2.1: 50 MB/s).
func BenchmarkThroughput(b *testing.B) {
	const size = 64 << 20
	h := startHost(b, hostCfg{opts: func(o *host.Options) { o.Buffer = buffer.DefaultConfig() }})
	c := benchClient(b, h.addr)
	defer c.Close()
	readUntil(b, c, "stub ready")
	b.SetBytes(size)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cmd := fmt.Sprintf("bulk %d", size)
		protocol.WriteFrame(c, protocol.Input{Data: []byte(cmd + "\r")})
		// The terminal echoes the command line first; after it, every byte must
		// follow the stub's repeating pattern, with nothing lost or changed.
		const pattern = "0123456789abcdef"
		echo := []byte(cmd + "\r\n")
		skip, got := 0, 0
		for got < size {
			m, err := protocol.ReadFrame(c)
			if err != nil {
				b.Fatal(err)
			}
			o, ok := m.(protocol.Output)
			if !ok {
				continue
			}
			for _, ch := range o.Data {
				if skip < len(echo) {
					if ch != echo[skip] {
						b.Fatalf("echo byte %d is %q", skip, ch)
					}
					skip++
					continue
				}
				if ch != pattern[got%16] {
					b.Fatalf("byte %d is %q, want %q", got, ch, pattern[got%16])
				}
				got++
			}
		}
	}
}
