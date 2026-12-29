package di

import (
	"net/http"
	"testing"
)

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
