package metricsrecorder

import (
	"errors"
	"strconv"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/scality/metalk8s-registry-node-agent/pkg/domain"
)

const (
	labelName    = "name"
	labelVersion = "version"
	labelUnknown = "unknown"

	stateInitialized = "initialized"
	stateAvailable   = "available"
	stateServed      = "served"
)

type Prometheus struct {
	archiveState      *prometheus.GaugeVec
	integrityFailures *prometheus.CounterVec
	uploadRequests    *prometheus.CounterVec
	caReloadFailed    *prometheus.GaugeVec

	mu              sync.Mutex
	trackedArchives map[archiveKey]struct{}
}

type archiveKey struct {
	name    string
	version string
}

func keyOf(solutionArchive *domain.SolutionArchive) archiveKey {
	return archiveKey{name: solutionArchive.Name, version: solutionArchive.Version}
}

func NewPrometheus(registerer prometheus.Registerer) *Prometheus {
	return &Prometheus{
		archiveState: register(registerer, prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "registry_nsoa_state",
			Help: "State of a NodeSolutionArchive on this node (1 when the state is reached).",
		}, []string{labelName, labelVersion, "state"})),
		integrityFailures: register(registerer, prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "registry_nsoa_integrity_failures_total",
			Help: "Number of integrity check failures of a solution archive, by stage.",
		}, []string{labelName, labelVersion, "stage"})),
		uploadRequests: register(registerer, prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "registry_nsoa_upload_requests_total",
			Help: "Number of upload requests handled by the external API, by solution archive and HTTP status code.",
		}, []string{labelName, labelVersion, "code"})),
		caReloadFailed: register(registerer, prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "registry_nsoa_ca_reload_failed",
			Help: "1 when the last reload of a CA bundle file failed and the previous CA pool is kept, else 0.",
		}, []string{"ca"})),
		trackedArchives: map[archiveKey]struct{}{},
	}
}

// register reuses an already registered collector, so that several DI containers
// can live in the same process (e.g. integration tests) without panicking.
func register[C prometheus.Collector](registerer prometheus.Registerer, collector C) C {
	if err := registerer.Register(collector); err != nil {
		var alreadyRegistered prometheus.AlreadyRegisteredError
		if errors.As(err, &alreadyRegistered) {
			if existing, ok := alreadyRegistered.ExistingCollector.(C); ok {
				return existing
			}
		}
		panic(err)
	}
	return collector
}

func (p *Prometheus) SetArchiveState(
	solutionArchive *domain.SolutionArchive,
	initialized, available, served bool,
) {
	p.mu.Lock()
	p.trackedArchives[keyOf(solutionArchive)] = struct{}{}
	p.mu.Unlock()

	for state, reached := range map[string]bool{
		stateInitialized: initialized,
		stateAvailable:   available,
		stateServed:      served,
	} {
		p.archiveState.WithLabelValues(solutionArchive.Name, solutionArchive.Version, state).Set(boolToFloat(reached))
	}
}

func (p *Prometheus) ForgetArchive(solutionArchive *domain.SolutionArchive) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.trackedArchives, keyOf(solutionArchive))

	labels := prometheus.Labels{labelName: solutionArchive.Name, labelVersion: solutionArchive.Version}
	p.archiveState.DeletePartialMatch(labels)
	p.integrityFailures.DeletePartialMatch(labels)
	p.uploadRequests.DeletePartialMatch(labels)
}

func (p *Prometheus) IncIntegrityFailure(solutionArchive *domain.SolutionArchive, stage domain.IntegrityStage) {
	p.integrityFailures.WithLabelValues(solutionArchive.Name, solutionArchive.Version, string(stage)).Inc()
}

// IncUploadRequest labels the request with the archive only when it is tracked, so that
// arbitrary request paths cannot create unbounded series.
func (p *Prometheus) IncUploadRequest(solutionArchive *domain.SolutionArchive, statusCode int) {
	p.mu.Lock()
	defer p.mu.Unlock()

	name, version := labelUnknown, labelUnknown
	if _, tracked := p.trackedArchives[keyOf(solutionArchive)]; tracked {
		name, version = solutionArchive.Name, solutionArchive.Version
	}
	p.uploadRequests.WithLabelValues(name, version, strconv.Itoa(statusCode)).Inc()
}

// SetCAReloadFailed reports whether the last reload of the CA bundle file named by ca failed.
func (p *Prometheus) SetCAReloadFailed(ca string, failed bool) {
	p.caReloadFailed.WithLabelValues(ca).Set(boolToFloat(failed))
}

func boolToFloat(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
