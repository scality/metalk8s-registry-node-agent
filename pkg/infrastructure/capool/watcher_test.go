package capool

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scality/go-errors"

	"github.com/scality/metalk8s-registry-node-agent/pkg/domain"
	"github.com/scality/metalk8s-registry-node-agent/pkg/service"
)

const (
	testInterval = 20 * time.Millisecond
	testTimeout  = 5 * time.Second
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

var serialNumber atomic.Int64

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return key
}

func newCA(t *testing.T, name string) *testCA {
	t.Helper()
	key := newKey(t)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(serialNumber.Add(1)),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create CA: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse CA: %v", err)
	}
	return &testCA{
		cert: cert,
		key:  key,
		pem:  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
}

// leaf returns a key pair signed by ca, for a client or a server on 127.0.0.1.
func (ca *testCA) leaf(t *testing.T, usage x509.ExtKeyUsage) tls.Certificate {
	t.Helper()
	return ca.leafFor(t, usage, "127.0.0.1")
}

// leafFor returns a key pair signed by ca, for a client or a server on ip.
func (ca *testCA) leafFor(t *testing.T, usage x509.ExtKeyUsage, ip string) tls.Certificate {
	t.Helper()
	key := newKey(t)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serialNumber.Add(1)),
		Subject:      pkix.Name{CommonName: "leaf"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
		IPAddresses:  []net.IP{net.ParseIP(ip)},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatalf("create leaf: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse leaf: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: cert}
}

func writeFile(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func newWatcher(t *testing.T, path string) *Watcher {
	t.Helper()
	w, err := New(path, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return w.WithInterval(testInterval)
}

// startWatcher runs w until the end of the test.
func startWatcher(t *testing.T, w *Watcher) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Start: %v", err)
		}
	})
}

func clientState(cert tls.Certificate) tls.ConnectionState {
	return tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert.Leaf}}
}

func eventually(t *testing.T, condition func() bool, message string) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal(message)
		}
		time.Sleep(testInterval)
	}
}

func TestNewErrors(t *testing.T) {
	dir := t.TempDir()

	missing := filepath.Join(dir, "missing.crt")
	if _, err := New(missing, slog.New(slog.DiscardHandler)); !errors.Is(err, domain.ErrCAPoolLoad) {
		t.Errorf("missing file: got %v, want ErrCAPoolLoad", err)
	}

	invalid := filepath.Join(dir, "invalid.crt")
	writeFile(t, invalid, []byte("not a certificate"))
	if _, err := New(invalid, slog.New(slog.DiscardHandler)); !errors.Is(err, domain.ErrCAPoolLoad) {
		t.Errorf("invalid file: got %v, want ErrCAPoolLoad", err)
	}
}

// opensslText mimics the output of "openssl x509 -text -noout" put before a certificate.
const opensslText = `Certificate:
    Data:
        Version: 3 (0x2)
        Issuer: CN = registry-ca
        Validity
            Not Before: Apr 19 00:00:00 1975 GMT
            Not After : Apr 19 23:59:59 1975 GMT
        X509v3 extensions:
            X509v3 Basic Constraints: critical
                CA:TRUE
`

func TestParseBundle(t *testing.T) {
	caV1, caV2 := newCA(t, "v1"), newCA(t, "v2")
	keyDER, err := x509.MarshalECPrivateKey(newKey(t))
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	notCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not DER")})
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

	accepted := map[string][]byte{
		"text before the certificate": join([]byte(opensslText), caV1.pem),
		"private key block":           join(caV1.pem, keyPEM),
	}
	for name, content := range accepted {
		pool, err := parseBundle(content)
		if err != nil {
			t.Errorf("%s: got %v, want no error", name, err)
			continue
		}
		if _, err := caV1.cert.Verify(x509.VerifyOptions{Roots: pool}); err != nil {
			t.Errorf("%s: CA not in the pool: %v", name, err)
		}
	}

	rejected := map[string][]byte{
		"broken base64 in the middle": join(caV1.pem,
			[]byte("-----BEGIN CERTIFICATE-----\n!!!\n-----END CERTIFICATE-----\n"), caV2.pem),
		"truncated block":        join(caV1.pem, caV2.pem[:len(caV2.pem)/2]),
		"invalid certificate":    join(caV1.pem, notCertPEM),
		"only a private key":     keyPEM,
		"text without any block": []byte(opensslText),
	}
	for name, content := range rejected {
		if _, err := parseBundle(content); !errors.Is(err, domain.ErrCAPoolLoad) {
			t.Errorf("%s: got %v, want ErrCAPoolLoad", name, err)
		}
	}
}

func TestBundleTrustsEveryCA(t *testing.T) {
	caV1, caV2 := newCA(t, "v1"), newCA(t, "v2")
	path := filepath.Join(t.TempDir(), "ca.crt")
	writeFile(t, path, append(append([]byte{}, caV1.pem...), caV2.pem...))

	w := newWatcher(t, path)
	for name, ca := range map[string]*testCA{"v1": caV1, "v2": caV2} {
		if err := w.VerifyClientConnection(clientState(ca.leaf(t, x509.ExtKeyUsageClientAuth))); err != nil {
			t.Errorf("client signed by %s rejected: %v", name, err)
		}
	}
}

func TestVerifyClientConnectionRejects(t *testing.T) {
	ca, other := newCA(t, "ca"), newCA(t, "other")
	path := filepath.Join(t.TempDir(), "ca.crt")
	writeFile(t, path, ca.pem)
	w := newWatcher(t, path)

	cases := map[string]tls.ConnectionState{
		"no certificate":    {},
		"unknown CA":        clientState(other.leaf(t, x509.ExtKeyUsageClientAuth)),
		"server-only usage": clientState(ca.leaf(t, x509.ExtKeyUsageServerAuth)),
	}
	for name, state := range cases {
		if err := w.VerifyClientConnection(state); !errors.Is(err, domain.ErrCAPoolVerify) {
			t.Errorf("%s: got %v, want ErrCAPoolVerify", name, err)
		}
	}
}

// serveTLS starts an HTTPS server on 127.0.0.1 with cert and returns its URL.
func serveTLS(t *testing.T, cert tls.Certificate) string {
	t.Helper()
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}),
		ErrorLog:          log.New(io.Discard, "", 0),
		ReadHeaderTimeout: testTimeout,
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return "https://" + listener.Addr().String()
}

// getStatus sends a GET to url with client and drains the response.
func getStatus(client *http.Client, url string) error {
	response, err := client.Get(url)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, response.Body)
	return response.Body.Close()
}

func TestDialTLSContextChecksHostName(t *testing.T) {
	ca, other := newCA(t, "ca"), newCA(t, "other")
	path := filepath.Join(t.TempDir(), "ca.crt")
	writeFile(t, path, ca.pem)
	w := newWatcher(t, path)

	client := &http.Client{Transport: &http.Transport{
		DialTLSContext:    w.DialTLSContext(&tls.Config{MinVersion: tls.VersionTLS12}),
		DisableKeepAlives: true,
	}}

	if err := getStatus(client, serveTLS(t, ca.leaf(t, x509.ExtKeyUsageServerAuth))); err != nil {
		t.Errorf("valid server rejected: %v", err)
	}

	cases := map[string]tls.Certificate{
		"wrong IP":    ca.leafFor(t, x509.ExtKeyUsageServerAuth, "10.0.0.1"),
		"unknown CA":  other.leaf(t, x509.ExtKeyUsageServerAuth),
		"client-only": ca.leaf(t, x509.ExtKeyUsageClientAuth),
	}
	for name, cert := range cases {
		if err := getStatus(client, serveTLS(t, cert)); !errors.Is(err, domain.ErrCAPoolVerify) {
			t.Errorf("%s: got %v, want ErrCAPoolVerify", name, err)
		}
	}
}

// TestDialTLSContextIgnoresBaseServerName checks that SNI and the host name
// check both use the dialed host, even when base sets another ServerName.
func TestDialTLSContextIgnoresBaseServerName(t *testing.T) {
	ca := newCA(t, "ca")
	path := filepath.Join(t.TempDir(), "ca.crt")
	writeFile(t, path, ca.pem)
	w := newWatcher(t, path)

	serverCert := ca.leaf(t, x509.ExtKeyUsageServerAuth)
	sni := make(chan string, 1)
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			sni <- hello.ServerName
			return &serverCert, nil
		},
	})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}),
		ErrorLog:          log.New(io.Discard, "", 0),
		ReadHeaderTimeout: testTimeout,
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	client := &http.Client{Transport: &http.Transport{
		DialTLSContext: w.DialTLSContext(&tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: "other.example",
		}),
		DisableKeepAlives: true,
	}}
	if err := getStatus(client, "https://"+listener.Addr().String()); err != nil {
		t.Fatalf("valid server rejected: %v", err)
	}
	// Go sends no SNI for an IP address, so the base ServerName must not be sent.
	if got := <-sni; got != "" {
		t.Errorf("SNI: got %q, want none for an IP address", got)
	}
}

func TestDialTLSContextRejectsBadAddress(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ca.crt")
	writeFile(t, path, newCA(t, "ca").pem)
	dial := newWatcher(t, path).DialTLSContext(&tls.Config{MinVersion: tls.VersionTLS12})

	if _, err := dial(context.Background(), "tcp", "no-port"); !errors.Is(err, domain.ErrCAPoolVerify) {
		t.Errorf("got %v, want ErrCAPoolVerify", err)
	}
}

func TestStartReloadsRenewedCA(t *testing.T) {
	caV1, caV2 := newCA(t, "v1"), newCA(t, "v2")
	path := filepath.Join(t.TempDir(), "ca.crt")
	writeFile(t, path, caV1.pem)

	w := newWatcher(t, path)
	startWatcher(t, w)

	clientV1 := clientState(caV1.leaf(t, x509.ExtKeyUsageClientAuth))
	clientV2 := clientState(caV2.leaf(t, x509.ExtKeyUsageClientAuth))
	if err := w.VerifyClientConnection(clientV2); err == nil {
		t.Fatal("client v2 accepted before the renewal")
	}

	writeFile(t, path, caV2.pem)
	eventually(t, func() bool { return w.VerifyClientConnection(clientV2) == nil },
		"client v2 still rejected after the renewal")
	if err := w.VerifyClientConnection(clientV1); err == nil {
		t.Error("client v1 still accepted after the renewal")
	}
}

func TestStartKeepsPoolOnInvalidContent(t *testing.T) {
	ca := newCA(t, "ca")
	path := filepath.Join(t.TempDir(), "ca.crt")
	writeFile(t, path, ca.pem)

	w := newWatcher(t, path)
	startWatcher(t, w)

	for _, content := range [][]byte{
		[]byte("broken"),
		append(append([]byte{}, ca.pem...), newCA(t, "v2").pem[:100]...),
	} {
		writeFile(t, path, content)
		time.Sleep(5 * testInterval)
	}

	if err := w.VerifyClientConnection(clientState(ca.leaf(t, x509.ExtKeyUsageClientAuth))); err != nil {
		t.Errorf("previous pool lost after an invalid update: %v", err)
	}
}

// failureRecorder keeps the last CA reload state it receives.
type failureRecorder struct {
	service.MetricsRecorder

	ca     atomic.Value
	failed atomic.Bool
}

// SetCAReloadFailed records the label and the last state.
func (r *failureRecorder) SetCAReloadFailed(ca string, failed bool) {
	r.ca.Store(ca)
	r.failed.Store(failed)
}

func TestStartReportsReloadFailure(t *testing.T) {
	ca := newCA(t, "ca")
	path := filepath.Join(t.TempDir(), "ca.crt")
	writeFile(t, path, ca.pem)

	recorder := &failureRecorder{}
	recorder.failed.Store(true)
	w := newWatcher(t, path).WithFailureRecorder(recorder, "internal_server_ca")
	if recorder.failed.Load() {
		t.Fatal("failure reported before the first reload")
	}
	if got := recorder.ca.Load(); got != "internal_server_ca" {
		t.Errorf("ca label: got %v, want internal_server_ca", got)
	}
	startWatcher(t, w)

	writeFile(t, path, []byte("broken"))
	eventually(t, recorder.failed.Load, "reload failure not reported")

	writeFile(t, path, ca.pem)
	eventually(t, func() bool { return !recorder.failed.Load() }, "failure still reported with a valid file")
}

func TestWithFailureRecorderAcceptsNil(t *testing.T) {
	ca := newCA(t, "ca")
	path := filepath.Join(t.TempDir(), "ca.crt")
	writeFile(t, path, ca.pem)

	w := newWatcher(t, path).WithFailureRecorder(nil, "internal_server_ca")
	startWatcher(t, w)

	writeFile(t, path, []byte("broken"))
	time.Sleep(5 * testInterval)
	if w.Pool() == nil {
		t.Fatal("pool lost after a failed reload")
	}
}

// recordHandler keeps the log records it receives.
type recordHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

// Enabled accepts every level.
func (h *recordHandler) Enabled(context.Context, slog.Level) bool { return true }

// Handle keeps a copy of r.
func (h *recordHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r.Clone())
	return nil
}

// WithAttrs returns h: the tests do not check attributes.
func (h *recordHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

// WithGroup returns h: the tests do not check groups.
func (h *recordHandler) WithGroup(string) slog.Handler { return h }

// count returns the number of records with level and message.
func (h *recordHandler) count(level slog.Level, message string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	count := 0
	for _, r := range h.records {
		if r.Level == level && r.Message == message {
			count++
		}
	}
	return count
}

func TestStartLogsFailureChangesOnly(t *testing.T) {
	ca := newCA(t, "ca")
	path := filepath.Join(t.TempDir(), "ca.crt")
	writeFile(t, path, ca.pem)

	handler := &recordHandler{}
	w, err := New(path, slog.New(handler))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	startWatcher(t, w.WithInterval(testInterval))

	const failed, recovered = "failed to reload CA pool, keeping the previous one", "CA pool reloaded after a failure"
	errorLogs := func() int { return handler.count(slog.LevelError, failed) }

	writeFile(t, path, []byte("broken"))
	eventually(t, func() bool { return errorLogs() == 1 }, "first failure not logged")
	time.Sleep(5 * testInterval)
	if got := errorLogs(); got != 1 {
		t.Errorf("same failure: got %d error logs, want 1", got)
	}

	writeFile(t, path, append(append([]byte{}, ca.pem...), ca.pem[:100]...))
	eventually(t, func() bool { return errorLogs() == 2 }, "new failure not logged")

	// The previous valid content comes back: the pool is not updated, but the recovery is logged.
	writeFile(t, path, ca.pem)
	eventually(t, func() bool { return handler.count(slog.LevelInfo, recovered) == 1 }, "recovery not logged")
	if got := handler.count(slog.LevelInfo, "CA pool updated"); got != 0 {
		t.Errorf("same content: got %d update logs, want 0", got)
	}
}

// TestStartFollowsKubeletSymlinkSwap mimics a Secret volume update: ca.crt is a
// link to ..data/ca.crt, and ..data is a link that the kubelet swaps at once.
func TestStartFollowsKubeletSymlinkSwap(t *testing.T) {
	caV1, caV2 := newCA(t, "v1"), newCA(t, "v2")
	dir := t.TempDir()
	for name, ca := range map[string]*testCA{"v1": caV1, "v2": caV2} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, name, "ca.crt"), ca.pem)
	}
	if err := os.Symlink("v1", filepath.Join(dir, "..data")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ca.crt")
	if err := os.Symlink(filepath.Join("..data", "ca.crt"), path); err != nil {
		t.Fatal(err)
	}

	w := newWatcher(t, path)
	startWatcher(t, w)

	if err := os.Symlink("v2", filepath.Join(dir, "..data_tmp")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "..data_tmp"), filepath.Join(dir, "..data")); err != nil {
		t.Fatal(err)
	}

	clientV2 := clientState(caV2.leaf(t, x509.ExtKeyUsageClientAuth))
	eventually(t, func() bool { return w.VerifyClientConnection(clientV2) == nil },
		"CA v2 not loaded after the symlink swap")
}

// TestMutualTLSAfterRenewal runs real handshakes with the TLS configs used by
// the agent, before and after both CAs and all leaves are renewed.
func TestMutualTLSAfterRenewal(t *testing.T) {
	dir := t.TempDir()
	clientCAPath := filepath.Join(dir, "client-ca.crt")
	serverCAPath := filepath.Join(dir, "server-ca.crt")

	caV1, caV2 := newCA(t, "v1"), newCA(t, "v2")
	writeFile(t, clientCAPath, caV1.pem)
	writeFile(t, serverCAPath, caV1.pem)

	clientCAWatcher := newWatcher(t, clientCAPath)
	serverCAWatcher := newWatcher(t, serverCAPath)
	startWatcher(t, clientCAWatcher)
	startWatcher(t, serverCAWatcher)

	var serverCert, clientCert atomic.Pointer[tls.Certificate]
	storeLeaves := func(ca *testCA) {
		server := ca.leaf(t, x509.ExtKeyUsageServerAuth)
		client := ca.leaf(t, x509.ExtKeyUsageClientAuth)
		serverCert.Store(&server)
		clientCert.Store(&client)
	}
	storeLeaves(caV1)

	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return serverCert.Load(), nil
		},
		ClientAuth:       tls.RequireAnyClientCert,
		VerifyConnection: clientCAWatcher.VerifyClientConnection,
	})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}),
		ErrorLog:          log.New(io.Discard, "", 0),
		ReadHeaderTimeout: testTimeout,
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	serverURL := "https://" + listener.Addr().String()

	newClient := func(withCert bool) *http.Client {
		config := &tls.Config{MinVersion: tls.VersionTLS12}
		if withCert {
			config.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				return clientCert.Load(), nil
			}
		}
		return &http.Client{Transport: &http.Transport{
			DialTLSContext:    serverCAWatcher.DialTLSContext(config),
			DisableKeepAlives: true,
		}}
	}
	get := func(client *http.Client) error { return getStatus(client, serverURL) }

	client := newClient(true)
	if err := get(client); err != nil {
		t.Fatalf("handshake with v1: %v", err)
	}
	if err := get(newClient(false)); err == nil {
		t.Error("client without certificate accepted")
	}

	// Renewal: new CA files and new leaves, without a restart of the server or client.
	writeFile(t, clientCAPath, caV2.pem)
	writeFile(t, serverCAPath, caV2.pem)
	storeLeaves(caV2)

	eventually(t, func() bool { return get(client) == nil }, "handshake still fails after the renewal")

	stale := caV1.leaf(t, x509.ExtKeyUsageClientAuth)
	clientCert.Store(&stale)
	if err := get(client); err == nil {
		t.Error("client signed by the old CA accepted after the renewal")
	}
}
