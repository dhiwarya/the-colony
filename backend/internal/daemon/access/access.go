// Package access decides who may call the daemon (design 1.3, C4).
package access

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Node is one machine in the tailnet.
type Node struct {
	DNSName string   // with or without the final dot
	Login   string   // the node's user login; "tagged-devices" for tagged nodes
	Tags    []string // e.g. tag:agentbox
}

// Caller is who is on the other end of a request (from WhoIs).
type Caller struct {
	Login string
	Node  string
	Tags  []string
}

// Policy is the owner and the trusted tags.
type Policy struct {
	Owner       string
	TrustedTags []string
}

// IsOwner reports whether the caller is the owner's login.
func (p Policy) IsOwner(c Caller) bool { return p.Owner != "" && c.Login == p.Owner }

// IsMine reports whether a node or caller belongs to you: the owner's login,
// or a trusted tag.
func (p Policy) IsMine(login string, tags []string) bool {
	if p.Owner != "" && login == p.Owner {
		return true
	}
	for _, t := range tags {
		if slices.Contains(p.TrustedTags, t) {
			return true
		}
	}
	return false
}

// Origins returns the allowed origins: https://<name>:<port> for each of your
// nodes, sorted, without duplicates.
func Origins(p Policy, nodes []Node, port int) []string {
	set := map[string]bool{}
	for _, n := range nodes {
		name := strings.ToLower(strings.TrimSuffix(n.DNSName, "."))
		if name == "" || !p.IsMine(n.Login, n.Tags) {
			continue
		}
		set["https://"+name+":"+strconv.Itoa(port)] = true
	}
	out := make([]string, 0, len(set))
	for o := range set {
		out = append(out, o)
	}
	slices.Sort(out)
	return out
}

// Class is the kind of endpoint (design 1.3 table).
type Class int

const (
	ClassBrowser Class = iota // /api/v1/... except peers
	ClassPeer                 // /api/v1/peers/key
	ClassStatic               // the web UI files
)

// ClassOf maps a request path to its class.
func ClassOf(path string) Class {
	switch {
	case path == "/api/v1/peers/key":
		return ClassPeer
	case strings.HasPrefix(path, "/api/"):
		return ClassBrowser
	}
	return ClassStatic
}

// Request is what the decision needs to know about a request.
type Request struct {
	Host      string // the Host header
	Origin    string // "" if absent
	HasOrigin bool
	Method    string
	Class     Class
	Caller    Caller
}

// Decision is the result.
type Decision int

const (
	Deny Decision = iota
	Allow
	Preflight // answer the CORS preflight without the identity check
)

// Guard holds the policy and the current allowed origins.
type Guard struct {
	mu      sync.RWMutex
	policy  Policy
	self    string // this machine's DNS name, without the final dot
	port    int
	origins map[string]bool
}

// NewGuard returns a guard for this machine.
func NewGuard(p Policy, selfDNS string, port int) *Guard {
	g := &Guard{policy: p, port: port}
	g.SetSelf(selfDNS)
	return g
}

// SetSelf updates this machine's DNS name.
func (g *Guard) SetSelf(dns string) {
	g.mu.Lock()
	g.self = strings.ToLower(strings.TrimSuffix(dns, "."))
	g.mu.Unlock()
}

// SetNodes recomputes the allowed origins from the tailnet's nodes.
func (g *Guard) SetNodes(nodes []Node) {
	os := Origins(g.policy, nodes, g.port)
	m := make(map[string]bool, len(os))
	for _, o := range os {
		m[o] = true
	}
	g.mu.Lock()
	g.origins = m
	g.mu.Unlock()
}

// AllowedOrigins returns the current list.
func (g *Guard) AllowedOrigins() []string {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]string, 0, len(g.origins))
	for o := range g.origins {
		out = append(out, o)
	}
	slices.Sort(out)
	return out
}

// OriginAllowed reports whether o is one of your machines' origins.
func (g *Guard) OriginAllowed(o string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.origins[o]
}

// Policy returns the policy.
func (g *Guard) Policy() Policy { return g.policy }

// Decide applies the rules of design 1.3 in order.
func (g *Guard) Decide(r Request) Decision {
	g.mu.RLock()
	self, port := g.self, g.port
	g.mu.RUnlock()
	if !strings.EqualFold(r.Host, self+":"+strconv.Itoa(port)) {
		return Deny
	}
	originOK := !r.HasOrigin || g.OriginAllowed(r.Origin)
	if r.Method == http.MethodOptions {
		if r.HasOrigin && g.OriginAllowed(r.Origin) && r.Class == ClassBrowser {
			return Preflight
		}
		return Deny
	}
	switch r.Class {
	case ClassPeer:
		if !r.HasOrigin && g.policy.IsMine(r.Caller.Login, r.Caller.Tags) {
			return Allow
		}
	case ClassBrowser, ClassStatic:
		if g.policy.IsOwner(r.Caller) && originOK {
			return Allow
		}
	}
	return Deny
}
