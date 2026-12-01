package access_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/access"
	"github.com/dhiwarya/the-colony/backend/internal/testgen"
	"pgregory.net/rapid"
)

var policy = access.Policy{Owner: testgen.Owner, TrustedTags: testgen.TrustedTags}

// modelOrigins is a direct set comprehension over the nodes.
func modelOrigins(nodes []access.Node, port int) []string {
	var out []string
	for _, n := range nodes {
		name := strings.ToLower(strings.TrimSuffix(n.DNSName, "."))
		mine := n.Login == testgen.Owner
		for _, tg := range n.Tags {
			if tg == "tag:agentbox" || tg == "tag:server" {
				mine = true
			}
		}
		if name != "" && mine {
			o := "https://" + name + ":" + strconv.Itoa(port)
			if !slices.Contains(out, o) {
				out = append(out, o)
			}
		}
	}
	slices.Sort(out)
	return out
}

// D1: the allowed origins are exactly your nodes' https://name:port.
func TestPropOrigins(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		nodes := testgen.Tailnet().Draw(t, "nodes")
		port := rapid.SampledFrom([]int{8443, 443, 1}).Draw(t, "port")
		got := access.Origins(policy, nodes, port)
		want := modelOrigins(nodes, port)
		if !slices.Equal(got, want) && !(len(got) == 0 && len(want) == 0) {
			t.Fatalf("origins %v, model %v", got, want)
		}
	})
}

// modelDecide is the table in design 1.3.
func modelDecide(r access.Request, self string, port int, origins []string) access.Decision {
	if !strings.EqualFold(r.Host, self+":"+strconv.Itoa(port)) {
		return access.Deny
	}
	allowedOrigin := r.HasOrigin && slices.Contains(origins, r.Origin)
	owner := r.Caller.Login == testgen.Owner
	mine := owner || slices.ContainsFunc(r.Caller.Tags, func(s string) bool { return slices.Contains(testgen.TrustedTags, s) })
	if r.Method == "OPTIONS" {
		if allowedOrigin && r.Class == access.ClassBrowser {
			return access.Preflight
		}
		return access.Deny
	}
	switch r.Class {
	case access.ClassPeer:
		if !r.HasOrigin && mine {
			return access.Allow
		}
	default:
		if owner && (!r.HasOrigin || allowedOrigin) {
			return access.Allow
		}
	}
	return access.Deny
}

// D2: every request's decision equals the table.
func TestPropDecide(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		const port = 8443
		self := "t490.tailcbfa77.ts.net"
		nodes := testgen.Tailnet().Draw(t, "nodes")
		g := access.NewGuard(policy, self+".", port)
		g.SetNodes(nodes)
		r := testgen.AccessRequest(self, port).Draw(t, "req")
		got := g.Decide(r)
		if want := modelDecide(r, self, port, modelOrigins(nodes, port)); got != want {
			t.Fatalf("decision %v, model %v for %+v (origins %v)", got, want, r, g.AllowedOrigins())
		}
	})
}

func TestExamples(t *testing.T) {
	g := access.NewGuard(policy, "dhiwas-macbook-air.tailcbfa77.ts.net.", 8443)
	g.SetNodes([]access.Node{
		{DNSName: "dhiwas-macbook-air.tailcbfa77.ts.net.", Login: testgen.Owner},
		{DNSName: "t490.tailcbfa77.ts.net.", Login: "tagged-devices", Tags: []string{"tag:agentbox"}},
		{DNSName: "stranger.tailcbfa77.ts.net.", Login: "someone@example.com"},
	})
	if want := []string{"https://dhiwas-macbook-air.tailcbfa77.ts.net:8443", "https://t490.tailcbfa77.ts.net:8443"}; !slices.Equal(g.AllowedOrigins(), want) {
		t.Fatalf("origins %v", g.AllowedOrigins())
	}
	host := "dhiwas-macbook-air.tailcbfa77.ts.net:8443"
	me := access.Caller{Login: testgen.Owner}
	t490 := access.Caller{Login: "tagged-devices", Tags: []string{"tag:agentbox"}}
	cases := []struct {
		name string
		r    access.Request
		want access.Decision
	}{
		{"owner, no origin", access.Request{Host: host, Method: "GET", Class: access.ClassBrowser, Caller: me}, access.Allow},
		{"owner from the T490's web app", access.Request{Host: host, Method: "POST", Class: access.ClassBrowser, Caller: me, HasOrigin: true, Origin: "https://t490.tailcbfa77.ts.net:8443"}, access.Allow},
		{"owner on a foreign page", access.Request{Host: host, Method: "POST", Class: access.ClassBrowser, Caller: me, HasOrigin: true, Origin: "https://evil.example.com"}, access.Deny},
		{"T490 daemon fetching the key", access.Request{Host: host, Method: "GET", Class: access.ClassPeer, Caller: t490}, access.Allow},
		{"T490 daemon using the browser API", access.Request{Host: host, Method: "GET", Class: access.ClassBrowser, Caller: t490}, access.Deny},
		{"key fetch from a page", access.Request{Host: host, Method: "GET", Class: access.ClassPeer, Caller: me, HasOrigin: true, Origin: "https://t490.tailcbfa77.ts.net:8443"}, access.Deny},
		{"DNS rebinding", access.Request{Host: "evil.example.com:8443", Method: "GET", Class: access.ClassBrowser, Caller: me}, access.Deny},
		{"preflight", access.Request{Host: host, Method: "OPTIONS", Class: access.ClassBrowser, HasOrigin: true, Origin: "https://t490.tailcbfa77.ts.net:8443"}, access.Preflight},
	}
	for _, c := range cases {
		if got := g.Decide(c.r); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if access.ClassOf("/api/v1/peers/key") != access.ClassPeer || access.ClassOf("/api/v1/sessions") != access.ClassBrowser || access.ClassOf("/") != access.ClassStatic {
		t.Fatal("ClassOf")
	}
}
