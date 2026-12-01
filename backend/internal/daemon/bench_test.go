package daemon_test

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/protocol"
)

// BenchmarkTerminalRoundTrip: browser WebSocket -> daemon -> host -> stub
// agent and back. Compared with the host-only round trip (unit 1), the
// difference is the daemon's bridge (design 2.1: under 1 ms p99 per frame).
func BenchmarkTerminalRoundTrip(b *testing.B) {
	m := newMachine(b, "bench.tailnet.ts.net", nil)
	s := m.startSession("shell")
	tm := m.attach(s.ID, 0)
	tm.wait("stub ready")
	lat := make([]time.Duration, 0, b.N)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		want := fmt.Sprintf("pong %d\r", i)
		start := time.Now()
		tm.send(protocol.Input{Data: []byte(fmt.Sprintf("ping %d\r", i))})
		for {
			tm.mu.Lock()
			ok := strings.Contains(tm.sb.String(), want)
			tm.mu.Unlock()
			if ok {
				break
			}
			time.Sleep(20 * time.Microsecond)
		}
		lat = append(lat, time.Since(start))
		if i%200 == 199 {
			tm.mu.Lock()
			tm.sb.Reset()
			tm.mu.Unlock()
		}
	}
	b.StopTimer()
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	b.ReportMetric(float64(lat[len(lat)/2].Microseconds()), "p50-µs")
	b.ReportMetric(float64(lat[min(len(lat)-1, len(lat)*99/100)].Microseconds()), "p99-µs")
}
