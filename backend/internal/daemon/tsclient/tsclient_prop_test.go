package tsclient_test

import (
	"crypto/tls"
	"crypto/x509"
	"net/netip"
	"testing"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/tsclient"
	"pgregory.net/rapid"
)

var pool = []netip.Addr{
	netip.MustParseAddr("100.116.80.3"), netip.MustParseAddr("100.91.56.8"), netip.MustParseAddr("fd7a:115c:a1e0::9b32:5004"),
	netip.MustParseAddr("fd7a:115c:a1e0::7f32:3809"), netip.MustParseAddr("::ffff:100.116.80.3"),
}

// D20: "changed" is reported exactly when the lists differ as sets
// (IPv4-mapped IPv6 counts as the IPv4 address).
func TestPropAddressesChanged(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		a := rapid.SliceOfN(rapid.SampledFrom(pool), 0, 5).Draw(t, "a")
		var b []netip.Addr
		switch rapid.IntRange(0, 3).Draw(t, "kind") {
		case 0: // reorder and duplicate
			b = append(b, a...)
			for i := range b {
				j := rapid.IntRange(0, len(b)-1).Draw(t, "j")
				b[i], b[j] = b[j], b[i]
			}
			if len(a) > 0 {
				b = append(b, a[0])
			}
		default:
			b = rapid.SliceOfN(rapid.SampledFrom(pool), 0, 5).Draw(t, "b")
		}
		set := func(x []netip.Addr) map[netip.Addr]bool {
			m := map[netip.Addr]bool{}
			for _, v := range x {
				m[v.Unmap()] = true
			}
			return m
		}
		sa, sb := set(a), set(b)
		want := len(sa) != len(sb)
		for k := range sa {
			want = want || !sb[k]
		}
		if got := tsclient.AddressesChanged(a, b); got != want {
			t.Fatalf("AddressesChanged(%v, %v) = %v, model %v", a, b, got, want)
		}
	})
}

func TestNeedsRenewal(t *testing.T) {
	now := time.Now()
	c := &tls.Certificate{Leaf: &x509.Certificate{NotAfter: now.Add(15 * 24 * time.Hour)}}
	if tsclient.NeedsRenewal(c, now) {
		t.Fatal("15 days left")
	}
	c.Leaf.NotAfter = now.Add(14 * 24 * time.Hour)
	if !tsclient.NeedsRenewal(c, now) || !tsclient.NeedsRenewal(nil, now) {
		t.Fatal("14 days left or no certificate")
	}
}
