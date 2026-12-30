package di

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/scality/metalk8s-registry-node-agent/cmd/config"
	"github.com/scality/metalk8s-registry-node-agent/pkg/infrastructure/capool/capooltest"
)

const testTimeout = 5 * time.Second

// testPKI holds one CA per role, so that a CA wired to the wrong place is seen.
type testPKI struct {
	externClient, internClient, internServer, other *capooltest.CA
}

// newTestContainer writes every TLS file of the agent and returns a container
// that reads them.
func newTestContainer(t *testing.T) (*Container, *testPKI) {
	t.Helper()
	pki := &testPKI{
		externClient: capooltest.NewCA(t, "extern-client"),
		internClient: capooltest.NewCA(t, "intern-client"),
		internServer: capooltest.NewCA(t, "intern-server"),
		other:        capooltest.NewCA(t, "other"),
	}
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }

	capooltest.WriteFile(t, path("extern-client-ca.crt"), pki.externClient.PEM)
	capooltest.WriteFile(t, path("intern-client-ca.crt"), pki.internClient.PEM)
	capooltest.WriteFile(t, path("intern-server-ca.crt"), pki.internServer.PEM)
	capooltest.WriteKeyPair(t, pki.other.Leaf(t, x509.ExtKeyUsageServerAuth),
		path("extern-server.crt"), path("extern-server.key"))
	capooltest.WriteKeyPair(t, pki.internServer.Leaf(t, x509.ExtKeyUsageServerAuth),
		path("intern-server.crt"), path("intern-server.key"))
	capooltest.WriteKeyPair(t, pki.internClient.Leaf(t, x509.ExtKeyUsageClientAuth),
		path("intern-client.crt"), path("intern-client.key"))

	cfg := &config.Environment{}
	cfg.Logger.LogLevel = "error"
	cfg.SolutionArchivesLocation = t.TempDir()
	cfg.SolutionsLocation = t.TempDir()
	cfg.Extern.ServerTLS.CertFilePath = path("extern-server.crt")
	cfg.Extern.ServerTLS.KeyFilePath = path("extern-server.key")
	cfg.Extern.ServerAuthN.CACertFilePath = path("extern-client-ca.crt")
	cfg.Intern.ServerTLS.CertFilePath = path("intern-server.crt")
	cfg.Intern.ServerTLS.KeyFilePath = path("intern-server.key")
	cfg.Intern.ServerAuthN.CACertFilePath = path("intern-client-ca.crt")
	cfg.Intern.ClientTLS.CACertFilePath = path("intern-server-ca.crt")
	cfg.Intern.ClientAuthN.CertFilePath = path("intern-client.crt")
	cfg.Intern.ClientAuthN.KeyFilePath = path("intern-client.key")

	return NewContainer(context.Background(), cfg, nil, nil), pki
}

// serve starts an HTTPS server on 127.0.0.1 with tlsConfig and returns its URL.
func serve(t *testing.T, tlsConfig *tls.Config) string {
	t.Helper()
	listener, err := tls.Listen("tcp", "127.0.0.1:0", tlsConfig)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			// Without a body, the client can put the connection back in its pool before
			// it returns the response: closing idle connections would fail the request.
			_, _ = io.WriteString(w, "ok")
		}),
		ErrorLog:          log.New(io.Discard, "", 0),
		ReadHeaderTimeout: testTimeout,
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return "https://" + listener.Addr().String()
}

// clientWith returns an HTTP client that trusts serverCA and sends cert.
func clientWith(serverCA *capooltest.CA, cert tls.Certificate) *http.Client {
	roots := x509.NewCertPool()
	roots.AddCert(serverCA.Cert)
	return &http.Client{
		Timeout: testTimeout,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				MinVersion:   tls.VersionTLS12,
				RootCAs:      roots,
				Certificates: []tls.Certificate{cert},
			},
			DisableKeepAlives: true,
		},
	}
}

// get sends a GET to url with client and drains the response.
func get(client *http.Client, url string) error {
	response, err := client.Get(url)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, response.Body)
	return response.Body.Close()
}

func TestServerTLSConfigsUseTheirClientCA(t *testing.T) {
	container, pki := newTestContainer(t)
	externClient := pki.externClient.Leaf(t, x509.ExtKeyUsageClientAuth)
	internClient := pki.internClient.Leaf(t, x509.ExtKeyUsageClientAuth)

	cases := []struct {
		name     string
		config   *tls.Config
		serverCA *capooltest.CA
		accepted tls.Certificate
		rejected tls.Certificate
	}{
		{"external server", container.getExternTLSConfig(), pki.other, externClient, internClient},
		{"internal server", container.getInternTLSConfig(), pki.internServer, internClient, externClient},
	}
	for _, tc := range cases {
		url := serve(t, tc.config)
		if err := get(clientWith(tc.serverCA, tc.accepted), url); err != nil {
			t.Errorf("%s: client signed by its CA rejected: %v", tc.name, err)
		}
		if err := get(clientWith(tc.serverCA, tc.rejected), url); err == nil {
			t.Errorf("%s: client signed by another CA accepted", tc.name)
		}
	}
}

func TestInternClientUsesInternServerCA(t *testing.T) {
	container, pki := newTestContainer(t)
	client := container.GetHTTPInternClient()

	// The internal server also checks the client certificate of the internal client.
	if err := get(client, serve(t, container.getInternTLSConfig())); err != nil {
		t.Errorf("internal server rejected: %v", err)
	}

	untrusted := pki.other.Leaf(t, x509.ExtKeyUsageServerAuth)
	if err := get(client, serve(t, &tls.Config{Certificates: []tls.Certificate{untrusted}})); err == nil {
		t.Error("server signed by another CA accepted")
	}
}

func TestInternClientIgnoresCachedTLSConfig(t *testing.T) {
	container, pki := newTestContainer(t)
	// The base client config is built before the client: the client must still check peers with the internal server CA.
	container.getInternTLSClientConfig()
	client := container.GetHTTPInternClient()

	if err := get(client, serve(t, container.getInternTLSConfig())); err != nil {
		t.Errorf("internal server rejected: %v", err)
	}

	untrusted := pki.other.Leaf(t, x509.ExtKeyUsageServerAuth)
	if err := get(client, serve(t, &tls.Config{Certificates: []tls.Certificate{untrusted}})); err == nil {
		t.Error("server signed by another CA accepted")
	}
}
