package puppetapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testCA is a certificate authority minted for one test. Puppet's CA is a
// two-level chain (a self-signed root and an intermediate that signs every
// node and server certificate), so the fixtures are too.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

var serialCounter atomic.Int64

func nextSerial() *big.Int { return big.NewInt(serialCounter.Add(1) + 1) }

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func sign(t *testing.T, tmpl, parent *x509.Certificate, pub *ecdsa.PublicKey, priv *ecdsa.PrivateKey) *x509.Certificate {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func caTemplate(cn string) *x509.Certificate {
	return &x509.Certificate{
		SerialNumber:          nextSerial(),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
}

func newRootCA(t *testing.T, cn string) *testCA {
	t.Helper()
	k := newKey(t)
	tmpl := caTemplate(cn)
	return &testCA{cert: sign(t, tmpl, tmpl, &k.PublicKey, k), key: k}
}

func (ca *testCA) newIntermediate(t *testing.T, cn string) *testCA {
	t.Helper()
	k := newKey(t)
	return &testCA{cert: sign(t, caTemplate(cn), ca.cert, &k.PublicKey, ca.key), key: k}
}

// leaf issues an end-entity certificate usable for both server and client
// authentication, as Puppet's CA issues them.
func (ca *testCA) leaf(t *testing.T, cn string, dns []string, ips []net.IP) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	k := newKey(t)
	tmpl := &x509.Certificate{
		SerialNumber: nextSerial(),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     dns,
		IPAddresses:  ips,
	}
	return sign(t, tmpl, ca.cert, &k.PublicKey, ca.key), k
}

// crl returns a PEM CRL signed by ca revoking serials, valid from thisUpdate to
// nextUpdate.
func (ca *testCA) crl(t *testing.T, thisUpdate, nextUpdate time.Time, serials ...*big.Int) []byte {
	t.Helper()
	return signedCRL(t, ca.cert, ca.key, thisUpdate, nextUpdate, serials...)
}

func signedCRL(t *testing.T, issuer *x509.Certificate, key *ecdsa.PrivateKey, thisUpdate, nextUpdate time.Time, serials ...*big.Int) []byte {
	t.Helper()
	var entries []x509.RevocationListEntry
	for _, s := range serials {
		entries = append(entries, x509.RevocationListEntry{SerialNumber: s, RevocationTime: thisUpdate})
	}
	der, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number:                    big.NewInt(1),
		ThisUpdate:                thisUpdate,
		NextUpdate:                nextUpdate,
		RevokedCertificateEntries: entries,
	}, issuer, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: der})
}

func certPEM(certs ...*x509.Certificate) []byte {
	var out []byte
	for _, c := range certs {
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
	}
	return out
}

func tlsCert(key *ecdsa.PrivateKey, chain ...*x509.Certificate) tls.Certificate {
	tc := tls.Certificate{PrivateKey: key, Leaf: chain[0]}
	for _, c := range chain {
		tc.Certificate = append(tc.Certificate, c.Raw)
	}
	return tc
}

// pki is the default fixture: root -> intermediate -> server and node leaves,
// with an empty CRL per CA.
type pki struct {
	root, inter    *testCA
	server, node   *x509.Certificate
	serverKey      *ecdsa.PrivateKey
	nodeKey        *ecdsa.PrivateKey
	caPEM, crlPEM  []byte
	serverTLSChain []*x509.Certificate
}

func newPKI(t *testing.T) *pki {
	t.Helper()
	p := &pki{root: newRootCA(t, "Puppet Root CA: test")}
	p.inter = p.root.newIntermediate(t, "Puppet CA generated on puppet")
	p.server, p.serverKey = p.inter.leaf(t, "puppet", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})
	p.node, p.nodeKey = p.inter.leaf(t, "agent1.example.test", []string{"agent1.example.test"}, nil)
	p.caPEM = certPEM(p.root.cert, p.inter.cert)
	now := time.Now()
	p.crlPEM = append(p.root.crl(t, now.Add(-time.Hour), now.Add(time.Hour)), p.inter.crl(t, now.Add(-time.Hour), now.Add(time.Hour))...)
	p.serverTLSChain = []*x509.Certificate{p.server, p.inter.cert}
	return p
}

func (p *pki) nodeCert() *tls.Certificate {
	c := tlsCert(p.nodeKey, p.node, p.inter.cert)
	return &c
}

// startTLS serves h over TLS with the given server chain and records the
// client certificate the peer presented, if any.
func startTLS(t *testing.T, h http.Handler, key *ecdsa.PrivateKey, chain []*x509.Certificate, cfg func(*tls.Config)) (*httptest.Server, int) {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{tlsCert(key, chain...)},
		ClientAuth:   tls.RequestClientCert,
	}
	if cfg != nil {
		cfg(srv.TLS)
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	_, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	return srv, port
}

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"agent1.example.test","environment":"production"}`))
	})
}

// nodeRequest makes one mTLS request through c.
func nodeRequest(c *Client) error {
	_, err := c.Node(context.Background(), "agent1.example.test", "production", "uuid")
	return err
}

func TestAcceptsServerFromBundle(t *testing.T) {
	p := newPKI(t)
	_, port := startTLS(t, okHandler(), p.serverKey, p.serverTLSChain, nil)
	c, err := New("127.0.0.1", port, p.caPEM, p.crlPEM, p.nodeCert())
	if err != nil {
		t.Fatal(err)
	}
	if err := nodeRequest(c); err != nil {
		t.Fatalf("request against a valid server failed: %v", err)
	}
}

// Puppet's server may send only its leaf; the intermediate comes from the
// agent's own CA bundle, and its revocation must still be checked.
func TestServerSendingOnlyLeafIsVerifiedThroughBundle(t *testing.T) {
	p := newPKI(t)
	_, port := startTLS(t, okHandler(), p.serverKey, []*x509.Certificate{p.server}, nil)
	c, err := New("127.0.0.1", port, p.caPEM, p.crlPEM, p.nodeCert())
	if err != nil {
		t.Fatal(err)
	}
	if err := nodeRequest(c); err != nil {
		t.Fatalf("leaf-only server rejected: %v", err)
	}
	now := time.Now()
	revoked := append(p.root.crl(t, now.Add(-time.Hour), now.Add(time.Hour), p.inter.cert.SerialNumber),
		p.inter.crl(t, now.Add(-time.Hour), now.Add(time.Hour))...)
	c, err = New("127.0.0.1", port, p.caPEM, revoked, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := nodeRequest(c); err == nil {
		t.Fatal("revoked intermediate taken from the bundle was accepted")
	}
}

func TestRejectsServerFromOtherCA(t *testing.T) {
	p := newPKI(t)
	other := newRootCA(t, "Other Root").newIntermediate(t, "Other CA")
	srvCert, srvKey := other.leaf(t, "puppet", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})
	_, port := startTLS(t, okHandler(), srvKey, []*x509.Certificate{srvCert, other.cert}, nil)
	c, err := New("127.0.0.1", port, p.caPEM, p.crlPEM, p.nodeCert())
	if err != nil {
		t.Fatal(err)
	}
	if err := nodeRequest(c); err == nil {
		t.Fatal("server certificate from a foreign CA was accepted")
	}
}

func TestRejectsWrongHostname(t *testing.T) {
	p := newPKI(t)
	srvCert, srvKey := p.inter.leaf(t, "elsewhere", []string{"elsewhere.example.test"}, nil)
	_, port := startTLS(t, okHandler(), srvKey, []*x509.Certificate{srvCert, p.inter.cert}, nil)
	c, err := New("127.0.0.1", port, p.caPEM, p.crlPEM, p.nodeCert())
	if err != nil {
		t.Fatal(err)
	}
	err = nodeRequest(c)
	var hostErr x509.HostnameError
	if !errors.As(err, &hostErr) {
		t.Fatalf("want a hostname error, got %v", err)
	}
}

func TestRejectsExpiredServerCert(t *testing.T) {
	p := newPKI(t)
	k := newKey(t)
	expired := sign(t, &x509.Certificate{
		SerialNumber: nextSerial(),
		Subject:      pkix.Name{CommonName: "puppet"},
		NotBefore:    time.Now().Add(-48 * time.Hour),
		NotAfter:     time.Now().Add(-24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}, p.inter.cert, &k.PublicKey, p.inter.key)
	_, port := startTLS(t, okHandler(), k, []*x509.Certificate{expired, p.inter.cert}, nil)
	c, err := New("127.0.0.1", port, p.caPEM, p.crlPEM, p.nodeCert())
	if err != nil {
		t.Fatal(err)
	}
	err = nodeRequest(c)
	var invalid x509.CertificateInvalidError
	if !errors.As(err, &invalid) || invalid.Reason != x509.Expired {
		t.Fatalf("want an expired-certificate error, got %v", err)
	}
}

func TestRejectsRevokedServerCert(t *testing.T) {
	p := newPKI(t)
	now := time.Now()
	crls := append(p.root.crl(t, now.Add(-time.Hour), now.Add(time.Hour)),
		p.inter.crl(t, now.Add(-time.Hour), now.Add(time.Hour), p.server.SerialNumber)...)
	_, port := startTLS(t, okHandler(), p.serverKey, p.serverTLSChain, nil)
	c, err := New("127.0.0.1", port, p.caPEM, crls, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = nodeRequest(c)
	if err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("want a revocation error, got %v", err)
	}
}

func TestRevokedIntermediateRejected(t *testing.T) {
	p := newPKI(t)
	now := time.Now()
	crls := append(p.root.crl(t, now.Add(-time.Hour), now.Add(time.Hour), p.inter.cert.SerialNumber),
		p.inter.crl(t, now.Add(-time.Hour), now.Add(time.Hour))...)
	_, port := startTLS(t, okHandler(), p.serverKey, p.serverTLSChain, nil)
	c, err := New("127.0.0.1", port, p.caPEM, crls, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = nodeRequest(c)
	if err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("want a revocation error for the intermediate, got %v", err)
	}
}

func TestRejectsExpiredCRL(t *testing.T) {
	p := newPKI(t)
	now := time.Now()
	crls := append(p.root.crl(t, now.Add(-time.Hour), now.Add(time.Hour)),
		p.inter.crl(t, now.Add(-2*time.Hour), now.Add(-time.Hour))...)
	_, port := startTLS(t, okHandler(), p.serverKey, p.serverTLSChain, nil)
	c, err := New("127.0.0.1", port, p.caPEM, crls, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = nodeRequest(c)
	if err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("want an expired-CRL error, got %v", err)
	}
}

// Revocation mode chain: every CA in the chain must have a CRL, so a bundle
// holding only the intermediate's CRL fails closed.
func TestMissingCRLForChainCAFails(t *testing.T) {
	p := newPKI(t)
	now := time.Now()
	onlyInter := p.inter.crl(t, now.Add(-time.Hour), now.Add(time.Hour))
	_, port := startTLS(t, okHandler(), p.serverKey, p.serverTLSChain, nil)
	c, err := New("127.0.0.1", port, p.caPEM, onlyInter, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = nodeRequest(c)
	if err == nil || !strings.Contains(err.Error(), "no CRL") {
		t.Fatalf("want a missing-CRL error, got %v", err)
	}
}

// A CRL that names the intermediate as issuer but was signed by another key
// must not be trusted, even though it revokes nothing.
func TestBadlySignedCRLFails(t *testing.T) {
	p := newPKI(t)
	now := time.Now()
	forged := signedCRL(t, p.inter.cert, newKey(t), now.Add(-time.Hour), now.Add(time.Hour))
	crls := append(p.root.crl(t, now.Add(-time.Hour), now.Add(time.Hour)), forged...)
	_, port := startTLS(t, okHandler(), p.serverKey, p.serverTLSChain, nil)
	c, err := New("127.0.0.1", port, p.caPEM, crls, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = nodeRequest(c)
	if err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("want a CRL signature error, got %v", err)
	}
}

func TestNewRequiresCRLWithClientCert(t *testing.T) {
	p := newPKI(t)
	if _, err := New("puppet", 8140, p.caPEM, nil, p.nodeCert()); err == nil {
		t.Fatal("New accepted a client certificate without a CRL bundle")
	}
	if _, err := New("puppet", 8140, p.caPEM, nil, nil); err != nil {
		t.Fatalf("bootstrap client (no CRL, no cert) refused: %v", err)
	}
}

func TestNewRejectsBadMaterial(t *testing.T) {
	p := newPKI(t)
	cases := map[string]struct {
		ca, crl []byte
	}{
		"empty CA bundle":         {nil, p.crlPEM},
		"garbage CA bundle":       {[]byte("not pem"), p.crlPEM},
		"bundle without a root":   {certPEM(p.inter.cert), p.crlPEM},
		"non-CA cert in bundle":   {certPEM(p.root.cert, p.inter.cert, p.server), p.crlPEM},
		"CRL bundle without CRLs": {p.caPEM, []byte("not pem")},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := New("puppet", 8140, tc.ca, tc.crl, nil); err == nil {
				t.Fatal("New accepted bad TLS material")
			}
		})
	}
}

// The node's own chain is checked against the CRLs too.
func TestNewRejectsRevokedClientCert(t *testing.T) {
	p := newPKI(t)
	now := time.Now()
	crls := append(p.root.crl(t, now.Add(-time.Hour), now.Add(time.Hour)),
		p.inter.crl(t, now.Add(-time.Hour), now.Add(time.Hour), p.node.SerialNumber)...)
	_, err := New("puppet", 8140, p.caPEM, crls, p.nodeCert())
	if err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("want a revocation error for the node certificate, got %v", err)
	}
	other := newRootCA(t, "Other Root").newIntermediate(t, "Other CA")
	foreign, foreignKey := other.leaf(t, "agent1.example.test", nil, nil)
	fc := tlsCert(foreignKey, foreign, other.cert)
	if _, err := New("puppet", 8140, p.caPEM, p.crlPEM, &fc); err == nil {
		t.Fatal("New accepted a node certificate from a foreign CA")
	}
}

func TestPresentsClientCert(t *testing.T) {
	p := newPKI(t)
	var got atomic.Value
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.TLS.PeerCertificates) > 0 {
			got.Store(r.TLS.PeerCertificates[0].Subject.CommonName)
		}
		okHandler().ServeHTTP(w, r)
	})
	_, port := startTLS(t, h, p.serverKey, p.serverTLSChain, nil)
	c, err := New("127.0.0.1", port, p.caPEM, p.crlPEM, p.nodeCert())
	if err != nil {
		t.Fatal(err)
	}
	if err := nodeRequest(c); err != nil {
		t.Fatal(err)
	}
	if got.Load() != "agent1.example.test" {
		t.Fatalf("server saw client cert CN %v, want agent1.example.test", got.Load())
	}
}

func TestRejectsTLSBelow12(t *testing.T) {
	p := newPKI(t)
	_, port := startTLS(t, okHandler(), p.serverKey, p.serverTLSChain, func(c *tls.Config) {
		c.MinVersion = tls.VersionTLS10
		c.MaxVersion = tls.VersionTLS11
	})
	c, err := New("127.0.0.1", port, p.caPEM, p.crlPEM, p.nodeCert())
	if err != nil {
		t.Fatal(err)
	}
	if err := nodeRequest(c); err == nil {
		t.Fatal("TLS 1.1 server was accepted")
	}
}

// FetchCA is the only unverified request: it accepts any
// server certificate and never presents a client certificate.
func TestFetchCAIsUnverifiedAndAnonymous(t *testing.T) {
	other := newRootCA(t, "Unknown Root")
	srvCert, srvKey := other.leaf(t, "puppet", nil, []net.IP{net.ParseIP("127.0.0.1")})
	var sawClientCert atomic.Bool
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawClientCert.Store(len(r.TLS.PeerCertificates) > 0)
		_, _ = w.Write([]byte("PEM"))
	})
	_, port := startTLS(t, h, srvKey, []*x509.Certificate{srvCert}, nil)
	body, err := FetchCA(context.Background(), "127.0.0.1", port)
	if err != nil || string(body) != "PEM" {
		t.Fatalf("FetchCA = %q, %v", body, err)
	}
	if sawClientCert.Load() {
		t.Fatal("FetchCA presented a client certificate")
	}

	p := newPKI(t)
	c, err := New("127.0.0.1", port, p.caPEM, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.CRL(context.Background(), time.Time{}); err == nil {
		t.Fatal("the verified client accepted a server from an unknown CA")
	}
}

// Proxy environment variables are ignored, on both the
// verified client and the first-contact CA fetch. Go's environment proxy
// skips loopback targets, so the requests go to a name under .invalid (RFC
// 6761): honouring the proxy would show up as a CONNECT at the fake proxy;
// ignoring it is a direct dial that fails to resolve.
func TestNoProxyFromEnvironment(t *testing.T) {
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(proxy.Close)
	for _, v := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY"} {
		t.Setenv(v, proxy.URL)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const host = "puppet.voxagent-test.invalid"
	p := newPKI(t)
	c, err := New(host, 8140, p.caPEM, p.crlPEM, p.nodeCert())
	if err != nil {
		t.Fatal(err)
	}
	if tr := c.hc.Transport.(*http.Transport); tr.Proxy != nil {
		t.Fatal("Transport.Proxy is set")
	}
	if _, err := c.Node(ctx, "agent1.example.test", "production", "uuid"); err == nil {
		t.Fatal("request to an unresolvable host succeeded")
	}
	if _, err := FetchCA(ctx, host, 8140); err == nil {
		t.Fatal("FetchCA to an unresolvable host succeeded")
	}
	if n := proxied.Load(); n != 0 {
		t.Fatalf("%d requests went through the environment's proxy", n)
	}
}

// statusServer answers /status/v1/simple/* with codes[path] (404 when absent),
// recording each request path and whether it carried a client certificate.
type statusServer struct {
	mu        sync.Mutex
	paths     []string
	sawClient bool
}

func (s *statusServer) handler(codes map[string]int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.paths = append(s.paths, r.URL.Path)
		s.sawClient = s.sawClient || len(r.TLS.PeerCertificates) > 0
		s.mu.Unlock()
		code, ok := codes[r.URL.Path]
		if !ok {
			code = http.StatusNotFound
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte("running"))
	})
}

const (
	statusServerPath = "/status/v1/simple/server"
	statusMasterPath = "/status/v1/simple/master"
)

func TestProbeServerPath(t *testing.T) {
	p := newPKI(t)
	var s statusServer
	_, port := startTLS(t, s.handler(map[string]int{statusServerPath: 200}), p.serverKey, p.serverTLSChain, nil)
	if err := Probe(context.Background(), "127.0.0.1", port, p.caPEM); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if len(s.paths) != 1 || s.paths[0] != statusServerPath {
		t.Errorf("requests = %v, want [%s]", s.paths, statusServerPath)
	}
	if s.sawClient {
		t.Error("Probe presented a client certificate")
	}
}

func TestProbeServerPath204(t *testing.T) {
	p := newPKI(t)
	var s statusServer
	_, port := startTLS(t, s.handler(map[string]int{statusServerPath: 204}), p.serverKey, p.serverTLSChain, nil)
	if err := Probe(context.Background(), "127.0.0.1", port, p.caPEM); err != nil {
		t.Fatalf("Probe rejected a 204: %v", err)
	}
	if len(s.paths) != 1 {
		t.Errorf("requests = %v, want one", s.paths)
	}
}

func TestProbeFallsBackToMaster(t *testing.T) {
	p := newPKI(t)
	var s statusServer
	_, port := startTLS(t, s.handler(map[string]int{statusMasterPath: 200}), p.serverKey, p.serverTLSChain, nil)
	if err := Probe(context.Background(), "127.0.0.1", port, p.caPEM); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if want := []string{statusServerPath, statusMasterPath}; !slices.Equal(s.paths, want) {
		t.Errorf("requests = %v, want %v", s.paths, want)
	}
}

func TestProbeNon2xxIsHTTPError(t *testing.T) {
	p := newPKI(t)
	for _, tc := range []struct {
		name   string
		codes  map[string]int
		status int
		paths  []string
	}{
		{"500 on server path", map[string]int{statusServerPath: 500}, 500, []string{statusServerPath}},
		{"401 on server path", map[string]int{statusServerPath: 401}, 401, []string{statusServerPath}},
		{"404 on both paths", nil, 404, []string{statusServerPath, statusMasterPath}},
		{"500 on master fallback", map[string]int{statusMasterPath: 500}, 500, []string{statusServerPath, statusMasterPath}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var s statusServer
			_, port := startTLS(t, s.handler(tc.codes), p.serverKey, p.serverTLSChain, nil)
			err := Probe(context.Background(), "127.0.0.1", port, p.caPEM)
			var he *HTTPError
			if !errors.As(err, &he) || he.Status != tc.status {
				t.Fatalf("Probe = %v, want *HTTPError with status %d", err, tc.status)
			}
			if !slices.Equal(s.paths, tc.paths) {
				t.Errorf("requests = %v, want %v", s.paths, tc.paths)
			}
		})
	}
}

func TestProbeRedirectIsHTTPErrorNotFollowed(t *testing.T) {
	p := newPKI(t)
	var target statusServer
	_, targetPort := startTLS(t, target.handler(map[string]int{"/elsewhere": 200}), p.serverKey, p.serverTLSChain, nil)
	var s statusServer
	h := s.handler(nil)
	_, port := startTLS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(httptest.NewRecorder(), r) // record the request
		http.Redirect(w, r, "https://127.0.0.1:"+strconv.Itoa(targetPort)+"/elsewhere", http.StatusFound)
	}), p.serverKey, p.serverTLSChain, nil)
	err := Probe(context.Background(), "127.0.0.1", port, p.caPEM)
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != http.StatusFound {
		t.Fatalf("Probe = %v, want *HTTPError with status 302", err)
	}
	if !slices.Equal(s.paths, []string{statusServerPath}) {
		t.Errorf("redirecting server requests = %v, want [%s]", s.paths, statusServerPath)
	}
	if len(target.paths) != 0 {
		t.Errorf("redirect target requests = %v, want none (redirect followed)", target.paths)
	}
}

func TestProbeVerifiesWhenGivenCA(t *testing.T) {
	p := newPKI(t)
	other := newRootCA(t, "Other Root").newIntermediate(t, "Other CA")
	srvCert, srvKey := other.leaf(t, "puppet", nil, []net.IP{net.ParseIP("127.0.0.1")})
	var s statusServer
	_, port := startTLS(t, s.handler(map[string]int{statusServerPath: 200}), srvKey, []*x509.Certificate{srvCert, other.cert}, nil)
	if err := Probe(context.Background(), "127.0.0.1", port, p.caPEM); err == nil {
		t.Error("Probe accepted a server from a foreign CA")
	}
	if err := Probe(context.Background(), "127.0.0.1", port, nil); err != nil {
		t.Errorf("Probe without a CA bundle (first run): %v", err)
	}
	if s.sawClient {
		t.Error("Probe presented a client certificate")
	}
}

func TestProbeRejectsBadCABundle(t *testing.T) {
	for name, caPEM := range map[string][]byte{
		"garbage":        []byte("not pem"),
		"empty non-nil":  {},
		"wrong PEM type": []byte("-----BEGIN X509 CRL-----\nAAAA\n-----END X509 CRL-----\n"),
	} {
		t.Run(name, func(t *testing.T) {
			if err := Probe(context.Background(), "127.0.0.1", 1, caPEM); err == nil {
				t.Error("Probe accepted a CA bundle that does not parse")
			}
		})
	}
}

func TestProbeHostnameChecked(t *testing.T) {
	p := newPKI(t)
	srvCert, srvKey := p.inter.leaf(t, "elsewhere", []string{"elsewhere.example.test"}, nil)
	var s statusServer
	_, port := startTLS(t, s.handler(map[string]int{statusServerPath: 200}), srvKey, []*x509.Certificate{srvCert, p.inter.cert}, nil)
	err := Probe(context.Background(), "127.0.0.1", port, p.caPEM)
	var hostErr x509.HostnameError
	if !errors.As(err, &hostErr) {
		t.Fatalf("Probe = %v, want a hostname error", err)
	}
	if len(s.paths) != 0 {
		t.Errorf("a request reached the server despite the failed handshake: %v", s.paths)
	}
}

func TestClientAtKeepsRevocationCheck(t *testing.T) {
	p := newPKI(t)
	now := time.Now()
	crls := append(p.root.crl(t, now.Add(-time.Hour), now.Add(time.Hour)),
		p.inter.crl(t, now.Add(-time.Hour), now.Add(time.Hour), p.server.SerialNumber)...)
	var revoked statusServer
	_, port := startTLS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		revoked.mu.Lock()
		revoked.paths = append(revoked.paths, r.Method+" "+r.URL.Path)
		revoked.mu.Unlock()
		_, _ = w.Write([]byte("{}"))
	}), p.serverKey, p.serverTLSChain, nil)
	c, err := New("127.0.0.1", port, p.caPEM, crls, p.nodeCert())
	if err != nil {
		t.Fatal(err)
	}
	err = c.At("127.0.0.1", port).Report(context.Background(), "agent1.example.test", "production", []byte("{}"))
	if err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("Report via At to a revoked server certificate = %v, want a revocation error", err)
	}
	if len(revoked.paths) != 0 {
		t.Errorf("a request reached the revoked server: %v", revoked.paths)
	}
}

func TestClientAtVerifiesNewHost(t *testing.T) {
	p := newPKI(t)
	var a, b, bad statusServer
	report := func(s *statusServer) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.mu.Lock()
			s.paths = append(s.paths, r.Method+" "+r.URL.Path)
			s.sawClient = len(r.TLS.PeerCertificates) > 0
			s.mu.Unlock()
			_, _ = w.Write([]byte("{}"))
		})
	}
	_, portA := startTLS(t, report(&a), p.serverKey, p.serverTLSChain, nil)
	_, portB := startTLS(t, report(&b), p.serverKey, p.serverTLSChain, nil)
	elsewhere, elsewhereKey := p.inter.leaf(t, "elsewhere", []string{"elsewhere.example.test"}, nil)
	_, portBad := startTLS(t, report(&bad), elsewhereKey, []*x509.Certificate{elsewhere, p.inter.cert}, nil)

	c, err := New("127.0.0.1", portA, p.caPEM, p.crlPEM, p.nodeCert())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	atB := c.At("127.0.0.1", portB)
	if err := atB.Report(ctx, "agent1.example.test", "production", []byte("{}")); err != nil {
		t.Fatalf("Report via At: %v", err)
	}
	if want := []string{"PUT /puppet/v3/report/agent1.example.test"}; !slices.Equal(b.paths, want) || !b.sawClient {
		t.Errorf("B saw %v (client cert %v), want %v with the node certificate", b.paths, b.sawClient, want)
	}

	err = c.At("127.0.0.1", portBad).Report(ctx, "agent1.example.test", "production", []byte("{}"))
	var hostErr x509.HostnameError
	if !errors.As(err, &hostErr) {
		t.Errorf("Report to a server whose certificate names another host = %v, want a hostname error", err)
	}
	if len(bad.paths) != 0 {
		t.Errorf("a request reached the mismatched server: %v", bad.paths)
	}
	if err := c.At("wrong.example", portB).Report(ctx, "agent1.example.test", "production", []byte("{}")); err == nil {
		t.Error("At(wrong.example) reached a server")
	}

	if err := c.Report(ctx, "agent1.example.test", "production", []byte("{}")); err != nil {
		t.Fatalf("original client after At: %v", err)
	}
	if len(a.paths) != 1 {
		t.Errorf("A saw %v, want exactly the original client's request", a.paths)
	}
}
