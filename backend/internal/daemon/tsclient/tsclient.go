// Package tsclient is the Tailscale adapter (C5): this machine's name and
// addresses, your machines in the tailnet, WhoIs, and the HTTPS certificate.
package tsclient

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/access"
	"tailscale.com/client/local"
)

// Self is this machine in the tailnet.
type Self struct {
	DNSName     string // without the final dot
	IPs         []netip.Addr
	Login       string // "" for a tagged machine
	Tags        []string
	CertDomains []string
	Version     string
}

// Tailnet is what the daemon needs from Tailscale. The real client and a
// test fake implement it.
type Tailnet interface {
	Self(ctx context.Context) (Self, []access.Node, error)
	WhoIs(ctx context.Context, remoteAddr string) (access.Caller, error)
	Certificate(ctx context.Context, domain string) (*tls.Certificate, error)
}

// Client uses the local Tailscale daemon's LocalAPI.
type Client struct{ lc local.Client }

// New returns the real client.
func New() *Client { return &Client{} }

const taggedLogin = "tagged-devices"

// Self implements Tailnet.
func (c *Client) Self(ctx context.Context) (Self, []access.Node, error) {
	st, err := c.lc.Status(ctx)
	if err != nil {
		return Self{}, nil, err
	}
	if st.Self == nil || len(st.Self.TailscaleIPs) == 0 {
		return Self{}, nil, errors.New("tailscale is not connected (backend state: " + st.BackendState + ")")
	}
	userLogin := func(id int64) string {
		for k, u := range st.User {
			if int64(k) == id {
				return u.LoginName
			}
		}
		return ""
	}
	s := Self{DNSName: strings.TrimSuffix(st.Self.DNSName, "."), IPs: slices.Clone(st.Self.TailscaleIPs),
		CertDomains: slices.Clone(st.CertDomains), Version: st.Version}
	if st.Self.Tags != nil && st.Self.Tags.Len() > 0 {
		s.Tags = st.Self.Tags.AsSlice()
	} else {
		s.Login = userLogin(int64(st.Self.UserID))
	}
	nodes := []access.Node{{DNSName: s.DNSName, Login: orTagged(s.Login, s.Tags), Tags: s.Tags}}
	for _, p := range st.Peer {
		n := access.Node{DNSName: p.DNSName}
		if p.Tags != nil && p.Tags.Len() > 0 {
			n.Tags = p.Tags.AsSlice()
			n.Login = taggedLogin
		} else {
			n.Login = userLogin(int64(p.UserID))
		}
		nodes = append(nodes, n)
	}
	return s, nodes, nil
}

func orTagged(login string, tags []string) string {
	if len(tags) > 0 {
		return taggedLogin
	}
	return login
}

// WhoIs implements Tailnet.
func (c *Client) WhoIs(ctx context.Context, remoteAddr string) (access.Caller, error) {
	w, err := c.lc.WhoIs(ctx, remoteAddr)
	if err != nil {
		return access.Caller{}, err
	}
	caller := access.Caller{}
	if w.Node != nil {
		caller.Node = strings.TrimSuffix(w.Node.Name, ".")
		caller.Tags = slices.Clone(w.Node.Tags)
	}
	if len(caller.Tags) > 0 {
		caller.Login = taggedLogin
	} else if w.UserProfile != nil {
		caller.Login = w.UserProfile.LoginName
	}
	return caller, nil
}

// Certificate implements Tailnet. The first fetch can take more than 30
// seconds (Let's Encrypt), so callers use a long timeout.
func (c *Client) Certificate(ctx context.Context, domain string) (*tls.Certificate, error) {
	certPEM, keyPEM, err := c.lc.CertPair(ctx, domain)
	if err != nil {
		return nil, err
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, err
	}
	if cert.Leaf == nil && len(cert.Certificate) > 0 {
		cert.Leaf, _ = x509.ParseCertificate(cert.Certificate[0])
	}
	return &cert, nil
}

// AddressesChanged reports whether two address lists differ as sets.
func AddressesChanged(a, b []netip.Addr) bool {
	set := func(x []netip.Addr) map[netip.Addr]bool {
		m := map[netip.Addr]bool{}
		for _, v := range x {
			m[v.Unmap()] = true
		}
		return m
	}
	sa, sb := set(a), set(b)
	if len(sa) != len(sb) {
		return true
	}
	for k := range sa {
		if !sb[k] {
			return true
		}
	}
	return false
}

// RenewBefore is how long before expiry the certificate is fetched again.
const RenewBefore = 14 * 24 * time.Hour

// NeedsRenewal reports whether cert expires within RenewBefore of now.
func NeedsRenewal(cert *tls.Certificate, now time.Time) bool {
	if cert == nil || cert.Leaf == nil {
		return true
	}
	return !now.Add(RenewBefore).Before(cert.Leaf.NotAfter)
}
