package testgen

import (
	"strings"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/access"
	"pgregory.net/rapid"
)

// Owner is the owner login used by the access generators.
const Owner = "dhewarya@gmail.com"

var logins = []string{Owner, "someone@example.com", "tagged-devices", "Dhewarya@gmail.com", ""}
var tags = []string{"tag:agentbox", "tag:server", "tag:other"}

// TrustedTags are the trusted tags used by the access generators.
var TrustedTags = []string{"tag:agentbox", "tag:server"}

// DNSName returns tailnet node names with and without the final dot, in
// mixed case.
func DNSName() *rapid.Generator[string] {
	return rapid.Custom(func(t *rapid.T) string {
		host := rapid.SampledFrom([]string{"t490", "dhiwas-macbook-air", "dhiwarya", "iphone", "vps-1", "T490"}).Draw(t, "host")
		n := host + ".tailcbfa77.ts.net"
		if rapid.Bool().Draw(t, "dot") {
			n += "."
		}
		return n
	})
}

// Node returns tailnet nodes with mixed owners and tags.
func Node() *rapid.Generator[access.Node] {
	return rapid.Custom(func(t *rapid.T) access.Node {
		return access.Node{
			DNSName: rapid.OneOf(DNSName(), rapid.Just("")).Draw(t, "dns"),
			Login:   rapid.SampledFrom(logins).Draw(t, "login"),
			Tags:    rapid.SliceOfNDistinct(rapid.SampledFrom(tags), 0, 2, rapid.ID[string]).Draw(t, "tags"),
		}
	})
}

// Tailnet returns 0 to 8 nodes, possibly repeated.
func Tailnet() *rapid.Generator[[]access.Node] { return rapid.SliceOfN(Node(), 0, 8) }

// Origin returns Origin header values: allowed-looking, foreign, http, other
// ports, "null".
func Origin(port int) *rapid.Generator[string] {
	return rapid.Custom(func(t *rapid.T) string {
		name := strings.TrimSuffix(strings.ToLower(DNSName().Draw(t, "name")), ".")
		switch rapid.IntRange(0, 6).Draw(t, "kind") {
		case 0:
			return "https://evil.example.com"
		case 1:
			return "http://" + name + ":" + itoa(port)
		case 2:
			return "https://" + name + ":" + itoa(port+1)
		case 3:
			return "null"
		case 4:
			return "https://" + name
		}
		return "https://" + name + ":" + itoa(port)
	})
}

// AccessRequest returns requests for the access rules.
func AccessRequest(selfHost string, port int) *rapid.Generator[access.Request] {
	return rapid.Custom(func(t *rapid.T) access.Request {
		r := access.Request{
			Method: rapid.SampledFrom([]string{"GET", "POST", "PUT", "DELETE", "OPTIONS"}).Draw(t, "method"),
			Class:  rapid.SampledFrom([]access.Class{access.ClassBrowser, access.ClassPeer, access.ClassStatic}).Draw(t, "class"),
			Caller: access.Caller{Login: rapid.SampledFrom(logins).Draw(t, "login"),
				Tags: rapid.SliceOfNDistinct(rapid.SampledFrom(tags), 0, 2, rapid.ID[string]).Draw(t, "tags")},
		}
		r.Host = rapid.SampledFrom([]string{selfHost + ":" + itoa(port), strings.ToUpper(selfHost) + ":" + itoa(port), selfHost, "100.116.80.3:" + itoa(port), "evil.example.com:" + itoa(port), selfHost + ":" + itoa(port+1)}).Draw(t, "host")
		if rapid.Bool().Draw(t, "hasOrigin") {
			r.HasOrigin = true
			r.Origin = Origin(port).Draw(t, "origin")
		}
		return r
	})
}
