package tsclient

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/dhiwarya/the-colony/backend/internal/daemon/access"
)

// Fake is a Tailnet for tests: a fixed self, nodes and WhoIs answers, and a
// self-signed certificate for the DNS name.
type Fake struct {
	mu      sync.Mutex
	self    Self
	nodes   []access.Node
	callers map[string]access.Caller // by IP
	Default *access.Caller           // answer for unknown IPs (nil: error)
	cert    *tls.Certificate
	Pool    *x509.CertPool    // trusts the fake certificate
	Leaf    *x509.Certificate // the fake certificate
}

// SetDefault sets the WhoIs answer for unknown addresses (nil: error).
func (f *Fake) SetDefault(c *access.Caller) {
	f.mu.Lock()
	f.Default = c
	f.mu.Unlock()
}

// NewFake returns a fake for dnsName on the given addresses.
func NewFake(dnsName string, login string, ips ...netip.Addr) *Fake {
	f := &Fake{self: Self{DNSName: dnsName, IPs: ips, Login: login, CertDomains: []string{dnsName}}, callers: map[string]access.Caller{}}
	f.nodes = []access.Node{{DNSName: dnsName + ".", Login: login}}
	cert, pool := selfSigned(dnsName, ips)
	f.cert, f.Pool, f.Leaf = cert, pool, cert.Leaf
	return f
}

// SetIPs changes this machine's addresses.
func (f *Fake) SetIPs(ips ...netip.Addr) {
	f.mu.Lock()
	f.self.IPs = ips
	f.mu.Unlock()
}

// AddNode adds a tailnet node.
func (f *Fake) AddNode(n access.Node) {
	f.mu.Lock()
	f.nodes = append(f.nodes, n)
	f.mu.Unlock()
}

// SetCaller sets the WhoIs answer for an IP.
func (f *Fake) SetCaller(ip string, c access.Caller) {
	f.mu.Lock()
	f.callers[ip] = c
	f.mu.Unlock()
}

// Self implements Tailnet.
func (f *Fake) Self(context.Context) (Self, []access.Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.self, append([]access.Node(nil), f.nodes...), nil
}

// WhoIs implements Tailnet.
func (f *Fake) WhoIs(_ context.Context, remoteAddr string) (access.Caller, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	if c, ok := f.callers[host]; ok {
		return c, nil
	}
	if f.Default != nil {
		return *f.Default, nil
	}
	return access.Caller{}, errors.New("no such peer")
}

// Certificate implements Tailnet.
func (f *Fake) Certificate(context.Context, string) (*tls.Certificate, error) { return f.cert, nil }

func selfSigned(dns string, ips []netip.Addr) (*tls.Certificate, *x509.CertPool) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: dns}, DNSNames: []string{dns},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(90 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	for _, ip := range ips {
		tmpl.IPAddresses = append(tmpl.IPAddresses, ip.AsSlice())
	}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	leaf, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool
}
