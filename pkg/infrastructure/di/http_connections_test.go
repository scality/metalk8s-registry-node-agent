package di

import (
	"context"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptrace"
	"testing"
	"time"

	"github.com/scality/metalk8s-registry-node-agent/pkg/infrastructure/capool/capooltest"
)

const testInterval = 20 * time.Millisecond

func TestIdleConnectionsAreClosed(t *testing.T) {
	container, _ := newTestContainer(t)

	transport, ok := container.GetHTTPInternClient().Transport.(*http.Transport)
	if !ok {
		t.Fatal("internal client does not use an http.Transport")
	}
	if transport.IdleConnTimeout <= 0 {
		t.Error("internal client keeps idle connections open")
	}

	for name, server := range map[string]*http.Server{
		"external server": container.GetHTTPExternServer(),
		"internal server": container.GetHTTPInternServer(),
	} {
		if server.IdleTimeout <= 0 {
			t.Errorf("%s keeps idle connections open", name)
		}
	}
}

// startRunnable runs start until the end of the test.
func startRunnable(t *testing.T, start func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("start: %v", err)
		}
	})
}

// reusesConnection sends a GET to url and tells if it used an open connection.
func reusesConnection(t *testing.T, client *http.Client, url string) bool {
	t.Helper()
	reused := false
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
	})
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	return reused
}

func TestInternClientReconnectsAfterRenewal(t *testing.T) {
	cases := []struct {
		name  string
		renew func(t *testing.T, container *Container, pki *testPKI)
	}{
		{"server CA", func(t *testing.T, container *Container, pki *testPKI) {
			bundle := append(append([]byte{}, pki.internServer.PEM...), pki.other.PEM...)
			capooltest.WriteFile(t, container.config.Intern.ClientTLS.CACertFilePath, bundle)
		}},
		{"client certificate", func(t *testing.T, container *Container, pki *testPKI) {
			capooltest.WriteKeyPair(t, pki.internClient.Leaf(t, x509.ExtKeyUsageClientAuth),
				container.config.Intern.ClientAuthN.CertFilePath,
				container.config.Intern.ClientAuthN.KeyFilePath)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			container, pki := newTestContainer(t)
			startRunnable(t, container.getInternServerCAWatcher().WithInterval(testInterval).Start)
			startRunnable(t, container.getInternClientCertWatcher().WithWatchInterval(testInterval).Start)

			client := container.GetHTTPInternClient()
			url := serve(t, container.getInternTLSConfig())
			// On a slow machine, the client may not keep the first connection.
			deadline := time.Now().Add(testTimeout)
			for !reusesConnection(t, client, url) {
				if time.Now().After(deadline) {
					t.Fatal("connection not reused before the renewal")
				}
			}

			tc.renew(t, container, pki)

			deadline = time.Now().Add(testTimeout)
			for reusesConnection(t, client, url) {
				if time.Now().After(deadline) {
					t.Fatal("connection still reused after the renewal")
				}
				time.Sleep(testInterval)
			}
		})
	}
}
