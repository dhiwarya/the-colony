package events_test

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/events"
	"pgregory.net/rapid"
)

// D17: formatting then parsing gives the same boot and number; other text
// doesn't parse.
func TestPropEventIDs(t *testing.T) {
	h := events.New(4)
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.OneOf(rapid.Uint64Range(0, 1000), rapid.Uint64()).Draw(t, "n")
		boot, got, ok := events.ParseID(events.FormatID(h.Boot(), n))
		if !ok || boot != h.Boot() || got != n {
			t.Fatalf("round trip of %d: %s %d %v", n, boot, got, ok)
		}
		bad := rapid.SampledFrom([]string{"", "-", "abcdefgh", "abcdefgh-", "abcdef-gh-1", "abcd-efgh-1", "ABCDEFGH-1", "abcdefg1-1", "abcdefgh-01", "abcdefgh--1", "abcdefgh-1x",
			"abcdefgh-99999999999999999999", "abcdefghi-1", "abcdefgh-+1", "abcdefgh- 1"}).Draw(t, "bad")
		if _, _, ok := events.ParseID(bad); ok {
			t.Fatalf("%q parsed", bad)
		}
		// Generated text parses exactly when it has the form <8 alphabet chars>-<decimal without leading zero>.
		junk := rapid.OneOf(rapid.String(), rapid.StringMatching(`[a-z2-7]{6,10}-[0-9]{0,4}`), rapid.StringMatching(`[a-zA-Z0-9-]{0,14}`)).Draw(t, "junk")
		_, _, ok = events.ParseID(junk)
		if want := modelIDForm(junk); ok != want {
			t.Fatalf("ParseID(%q) = %v, model %v", junk, ok, want)
		}
	})
}

func modelIDForm(s string) bool {
	i := strings.IndexByte(s, '-')
	if i != 8 {
		return false
	}
	for _, c := range s[:8] {
		if !(c >= 'a' && c <= 'z' || c >= '2' && c <= '7') {
			return false
		}
	}
	num := s[9:]
	if num == "" || (len(num) > 1 && num[0] == '0') || len(num) > 19 {
		return false
	}
	for _, c := range num {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// D7: for any published sequence and any Last-Event-ID, Since replays exactly
// the events after it, or resets (model: the full list and the ring size).
func TestPropReplay(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		size := rapid.IntRange(1, 8).Draw(t, "size")
		h := events.New(size)
		total := rapid.IntRange(0, 3*size).Draw(t, "total")
		var all []string
		for i := range total {
			all = append(all, h.Publish("x", i).ID)
		}
		other := events.New(1).Boot()
		var last string
		switch rapid.IntRange(0, 6).Draw(t, "kind") {
		case 0:
			last = ""
		case 1:
			last = events.FormatID(other, uint64(rapid.IntRange(0, total+1).Draw(t, "n")))
		case 2:
			last = rapid.SampledFrom([]string{"garbage", "-", h.Boot()}).Draw(t, "garbage")
		case 3:
			last = events.FormatID(h.Boot(), uint64(total+rapid.IntRange(1, 3).Draw(t, "ahead")))
		default:
			last = events.FormatID(h.Boot(), uint64(rapid.IntRange(0, total).Draw(t, "n")))
		}
		got, reset := h.Since(last)
		// model
		var want []string
		wantReset := false
		if last != "" {
			boot, n, ok := events.ParseID(last)
			oldest := total - min(total, size) + 1 // number of the oldest kept event
			switch {
			case !ok || boot != h.Boot() || n > uint64(total):
				wantReset = true
			case int(n)+1 < oldest:
				wantReset = true
			default:
				want = all[n:]
			}
		}
		ids := make([]string, len(got))
		for i, e := range got {
			ids[i] = e.ID
		}
		if reset != wantReset || (!reset && !slices.Equal(ids, want) && !(len(ids) == 0 && len(want) == 0)) {
			t.Fatalf("Since(%q) with %d events, ring %d: %v reset=%v; model %v reset=%v", last, total, size, ids, reset, want, wantReset)
		}
	})
}

func TestSSEReconnect(t *testing.T) {
	events.KeepAlive = 50 * time.Millisecond
	h := events.New(16)
	srv := httptest.NewServer(http.HandlerFunc(h.ServeSSE))
	defer srv.Close()
	read := func(last string, n int) []string {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL, nil)
		if last != "" {
			req.Header.Set("Last-Event-ID", last)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var ids []string
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() && len(ids) < n {
			if id, ok := strings.CutPrefix(sc.Text(), "id: "); ok {
				ids = append(ids, id)
			}
		}
		return ids
	}
	e1 := h.Publish(events.SessionCreated, map[string]string{"id": "a"})
	e2 := h.Publish(events.SessionState, map[string]string{"id": "a"})
	go func() { time.Sleep(200 * time.Millisecond); h.Publish(events.SessionEnded, nil) }()
	got := read(e1.ID, 2)
	if len(got) != 2 || got[0] != e2.ID {
		t.Fatalf("replay %v", got)
	}
	reset := read("zzzzzzzz-5", 1)
	if len(reset) != 1 || !strings.HasSuffix(reset[0], "-0") {
		t.Fatalf("expected a reset event, got %v", reset)
	}
}

func TestSlowSubscriberDropped(t *testing.T) {
	h := events.New(4)
	_, _, ch, cancel := h.Subscribe("")
	defer cancel()
	for i := range 100 {
		h.Publish("x", i)
	}
	n := 0
	for range ch {
		n++
	}
	if n == 0 || n > 64 {
		t.Fatalf("received %d before the drop", n)
	}
}
