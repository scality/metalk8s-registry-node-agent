package metricsrecorder

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/scality/metalk8s-registry-node-agent/pkg/domain"
)

var testArchive = &domain.SolutionArchive{Name: "metalk8s", Version: "1.25.3"}

func TestSetArchiveState(t *testing.T) {
	p := NewPrometheus(prometheus.NewRegistry())

	p.SetArchiveState(testArchive, true, false, false)
	p.SetArchiveState(testArchive, true, true, false)

	for state, want := range map[string]float64{
		stateInitialized: 1,
		stateAvailable:   1,
		stateServed:      0,
	} {
		got := testutil.ToFloat64(p.archiveState.WithLabelValues("metalk8s", "1.25.3", state))
		if got != want {
			t.Errorf("state %q: got %v, want %v", state, got, want)
		}
	}
}

func TestForgetArchive(t *testing.T) {
	p := NewPrometheus(prometheus.NewRegistry())
	other := &domain.SolutionArchive{Name: "other", Version: "2.0.0"}

	p.SetArchiveState(testArchive, true, true, true)
	p.SetArchiveState(other, true, false, false)
	p.IncIntegrityFailure(testArchive, domain.IntegrityStageArchiveChecksum)
	p.IncUploadRequest(testArchive, 200)
	p.IncUploadRequest(other, 200)

	p.ForgetArchive(testArchive)
	p.IncUploadRequest(testArchive, 200)

	if got := testutil.CollectAndCount(p.archiveState); got != 3 {
		t.Errorf("archive state series: got %d, want 3", got)
	}
	if got := testutil.CollectAndCount(p.integrityFailures); got != 0 {
		t.Errorf("integrity failure series: got %d, want 0", got)
	}
	if got := testutil.CollectAndCount(p.uploadRequests); got != 2 {
		t.Errorf("upload request series: got %d, want 2", got)
	}
	if got := testutil.ToFloat64(p.uploadRequests.WithLabelValues(labelUnknown, labelUnknown, "200")); got != 1 {
		t.Errorf("forgotten archive: got %v, want 1 under %q", got, labelUnknown)
	}
}

func TestIncIntegrityFailure(t *testing.T) {
	p := NewPrometheus(prometheus.NewRegistry())

	p.IncIntegrityFailure(testArchive, domain.IntegrityStageChunkDigest)
	p.IncIntegrityFailure(testArchive, domain.IntegrityStageChunkDigest)
	p.IncIntegrityFailure(testArchive, domain.IntegrityStageArchiveChecksum)

	if got := testutil.ToFloat64(p.integrityFailures.WithLabelValues("metalk8s", "1.25.3", "chunk_digest")); got != 2 {
		t.Errorf("chunk_digest: got %v, want 2", got)
	}
	if got := testutil.ToFloat64(p.integrityFailures.WithLabelValues("metalk8s", "1.25.3", "archive_checksum")); got != 1 {
		t.Errorf("archive_checksum: got %v, want 1", got)
	}
}

func TestIncUploadRequest(t *testing.T) {
	p := NewPrometheus(prometheus.NewRegistry())

	p.SetArchiveState(testArchive, true, false, false)
	p.IncUploadRequest(testArchive, 200)
	p.IncUploadRequest(testArchive, 400)
	p.IncUploadRequest(testArchive, 400)

	if got := testutil.ToFloat64(p.uploadRequests.WithLabelValues("metalk8s", "1.25.3", "400")); got != 2 {
		t.Errorf("code 400: got %v, want 2", got)
	}
}

func TestIncUploadRequestUnknownArchive(t *testing.T) {
	p := NewPrometheus(prometheus.NewRegistry())

	p.IncUploadRequest(&domain.SolutionArchive{Name: "typo", Version: "1.0.0"}, 404)
	p.IncUploadRequest(&domain.SolutionArchive{Name: "bogus", Version: "2.0.0"}, 404)

	if got := testutil.CollectAndCount(p.uploadRequests); got != 1 {
		t.Errorf("upload request series: got %d, want 1", got)
	}
	if got := testutil.ToFloat64(p.uploadRequests.WithLabelValues(labelUnknown, labelUnknown, "404")); got != 2 {
		t.Errorf("code 404: got %v, want 2", got)
	}
}

func TestSetCAReloadFailed(t *testing.T) {
	p := NewPrometheus(prometheus.NewRegistry())

	p.SetCAReloadFailed("internal_server_ca", true)
	p.SetCAReloadFailed("external_client_ca", true)
	p.SetCAReloadFailed("external_client_ca", false)

	if got := testutil.ToFloat64(p.caReloadFailed.WithLabelValues("internal_server_ca")); got != 1 {
		t.Errorf("internal_server_ca: got %v, want 1", got)
	}
	if got := testutil.ToFloat64(p.caReloadFailed.WithLabelValues("external_client_ca")); got != 0 {
		t.Errorf("external_client_ca: got %v, want 0", got)
	}
}

func TestNewPrometheusReusesRegisteredCollectors(t *testing.T) {
	registry := prometheus.NewRegistry()
	first := NewPrometheus(registry)
	second := NewPrometheus(registry)

	first.SetArchiveState(testArchive, true, false, false)
	second.SetArchiveState(testArchive, true, false, false)
	first.IncUploadRequest(testArchive, 200)
	second.IncUploadRequest(testArchive, 200)

	if got := testutil.ToFloat64(first.uploadRequests.WithLabelValues("metalk8s", "1.25.3", "200")); got != 2 {
		t.Errorf("code 200: got %v, want 2", got)
	}
}
