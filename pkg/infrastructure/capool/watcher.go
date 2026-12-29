// Package capool keeps an x509 CA pool in sync with a PEM bundle file on disk.
package capool

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"log/slog"
	"net"
	"os"
	"sync/atomic"
	"time"

	"github.com/scality/go-errors"

	"github.com/scality/metalk8s-registry-node-agent/pkg/domain"
	"github.com/scality/metalk8s-registry-node-agent/pkg/service"
)

// defaultWatchInterval is the delay between two reads of the CA bundle file.
const defaultWatchInterval = 10 * time.Second

// dialTimeout limits the TCP connection and the TLS handshake together.
const dialTimeout = 10 * time.Second

// Watcher holds the CA pool built from a PEM bundle file and reloads it when
// the file content changes, so a renewed CA is trusted without a restart.
type Watcher struct {
	path     string
	interval time.Duration
	logger   *slog.Logger

	recorder service.MetricsRecorder
	ca       string

	pool     atomic.Pointer[x509.CertPool]
	callback atomic.Pointer[func()]
	lastPEM  []byte
}

// New reads the CA bundle at path and returns a Watcher that serves it.
// It fails when the file cannot be read or holds no valid certificate.
func New(path string, logger *slog.Logger) (*Watcher, error) {
	w := &Watcher{
		path:     path,
		interval: defaultWatchInterval,
		logger:   logger,
	}

	if _, err := w.reload(); err != nil {
		return nil, err
	}

	return w, nil
}

// WithInterval sets the delay between two reads of the CA bundle file.
func (w *Watcher) WithInterval(interval time.Duration) *Watcher {
	w.interval = interval
	return w
}

// WithFailureRecorder reports in recorder, under the name ca, whether the last
// reload failed. The file is valid at this point, so it starts with no failure.
func (w *Watcher) WithFailureRecorder(recorder service.MetricsRecorder, ca string) *Watcher {
	w.recorder = recorder
	w.ca = ca
	if recorder != nil {
		recorder.SetCAReloadFailed(ca, false)
	}
	return w
}

// RegisterCallback sets the function called after each replacement of the pool.
// It can be called while the watcher runs.
func (w *Watcher) RegisterCallback(callback func()) {
	w.callback.Store(&callback)
}

// Pool returns the CA pool built from the last valid content of the file.
func (w *Watcher) Pool() *x509.CertPool {
	return w.pool.Load()
}

// Start reads the CA bundle file at each interval until ctx is done.
// An invalid content keeps the previous pool. It is logged when the error
// starts or changes, and the recorder keeps the state. Call it only once.
func (w *Watcher) Start(ctx context.Context) error {
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()

	w.logger.InfoContext(ctx, "starting CA pool watcher",
		slog.String("path", w.path),
		slog.Duration("interval", w.interval),
	)

	failure := ""
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			failure = w.tick(ctx, failure)
		}
	}
}

// tick reloads the file once. failure is the text of the current reload error,
// or empty. It returns the new one, and logs only when it changes.
func (w *Watcher) tick(ctx context.Context, failure string) string {
	updated, err := w.reload()
	if w.recorder != nil {
		w.recorder.SetCAReloadFailed(w.ca, err != nil)
	}

	if err != nil {
		if err.Error() != failure {
			w.logger.ErrorContext(ctx, "failed to reload CA pool, keeping the previous one",
				slog.String("path", w.path),
				slog.Any("error", err),
			)
		}
		return err.Error()
	}

	if failure != "" {
		w.logger.InfoContext(ctx, "CA pool reloaded after a failure", slog.String("path", w.path))
	}
	if updated {
		w.logger.InfoContext(ctx, "CA pool updated", slog.String("path", w.path))
		if callback := w.callback.Load(); callback != nil {
			(*callback)()
		}
	}
	return ""
}

// NeedLeaderElection returns false: every replica must watch its own files.
func (w *Watcher) NeedLeaderElection() bool {
	return false
}

// VerifyClientConnection checks the client certificate of a TLS connection
// against the current pool. It is meant for tls.Config.VerifyConnection.
func (w *Watcher) VerifyClientConnection(state tls.ConnectionState) error {
	return w.verify(state, x509.VerifyOptions{
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
}

// DialTLSContext returns a TLS dial function for http.Transport, based on a
// copy of base. It checks the server certificate against the current pool and
// the dialed host, which can be an IP address.
func (w *Watcher) DialTLSContext(base *tls.Config) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, errors.Wrap(domain.ErrCAPoolVerify,
				errors.WithIdentifier(259),
				errors.WithDetail("invalid address to dial"),
				errors.WithProperty("address", addr),
				errors.CausedBy(err),
			)
		}

		config := base.Clone()
		config.ServerName = host
		// The default check would use a fixed RootCAs pool. VerifyConnection checks
		// the chain and the dialed host with a pool that follows renewals.
		config.InsecureSkipVerify = true //nolint:gosec // Replaced by VerifyConnection below.
		config.VerifyConnection = func(state tls.ConnectionState) error {
			return w.verify(state, x509.VerifyOptions{
				DNSName:   host,
				KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			})
		}

		dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: dialTimeout}, Config: config}
		return dialer.DialContext(ctx, network, addr)
	}
}

// verify checks the peer certificate chain of state with opts and the current pool.
func (w *Watcher) verify(state tls.ConnectionState, opts x509.VerifyOptions) error {
	if len(state.PeerCertificates) == 0 {
		return errors.Wrap(domain.ErrCAPoolVerify,
			errors.WithIdentifier(255),
			errors.WithDetail("peer sent no certificate"),
		)
	}

	opts.Roots = w.Pool()
	opts.Intermediates = x509.NewCertPool()
	for _, cert := range state.PeerCertificates[1:] {
		opts.Intermediates.AddCert(cert)
	}

	if _, err := state.PeerCertificates[0].Verify(opts); err != nil {
		return errors.Wrap(domain.ErrCAPoolVerify,
			errors.WithIdentifier(256),
			errors.WithDetail("peer certificate is not trusted"),
			errors.WithProperty("subject", state.PeerCertificates[0].Subject.String()),
			errors.CausedBy(err),
		)
	}

	return nil
}

// reload reads the file and replaces the pool when the content changed.
// It returns true when the pool was replaced.
func (w *Watcher) reload() (bool, error) {
	content, err := os.ReadFile(w.path)
	if err != nil {
		return false, errors.Wrap(domain.ErrCAPoolLoad,
			errors.WithIdentifier(257),
			errors.WithDetail("failed to read CA bundle file"),
			errors.WithProperty("path", w.path),
			errors.CausedBy(err),
		)
	}

	if w.lastPEM != nil && bytes.Equal(w.lastPEM, content) {
		return false, nil
	}

	pool, err := parseBundle(content)
	if err != nil {
		return false, errors.Wrap(err, errors.WithProperty("path", w.path))
	}

	w.pool.Store(pool)
	w.lastPEM = content

	return true, nil
}

// parseBundle builds a CA pool from PEM content. Text outside PEM blocks and
// blocks that are not certificates are ignored. It fails on a broken block,
// so that a bad CA is never dropped without an error.
func parseBundle(content []byte) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	certificates, blocks := 0, 0

	for rest := content; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		blocks++
		if block.Type != "CERTIFICATE" {
			continue
		}

		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, errors.Wrap(domain.ErrCAPoolLoad,
				errors.WithIdentifier(260),
				errors.WithDetail("CA bundle file holds an invalid certificate"),
				errors.WithProperty("block", blocks),
				errors.CausedBy(err),
			)
		}
		pool.AddCert(cert)
		certificates++
	}

	// pem.Decode skips a malformed block without an error: count the BEGIN lines to see it.
	if begins := countBeginLines(content); begins != blocks {
		return nil, errors.Wrap(domain.ErrCAPoolLoad,
			errors.WithIdentifier(261),
			errors.WithDetail("CA bundle file holds a malformed PEM block"),
			errors.WithProperty("begin_lines", begins),
			errors.WithProperty("decoded_blocks", blocks),
		)
	}

	if certificates == 0 {
		return nil, errors.Wrap(domain.ErrCAPoolLoad,
			errors.WithIdentifier(258),
			errors.WithDetail("CA bundle file holds no valid certificate"),
		)
	}

	return pool, nil
}

// countBeginLines returns the number of lines that start a PEM block.
func countBeginLines(content []byte) int {
	count := 0
	for line := range bytes.Lines(content) {
		if bytes.HasPrefix(line, []byte("-----BEGIN ")) {
			count++
		}
	}
	return count
}
