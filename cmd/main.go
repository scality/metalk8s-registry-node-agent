/*
Copyright 2025 Scality.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"go.uber.org/zap/zapcore"
	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	metalk8sv1alpha1 "github.com/scality/metalk8s-registry-node-agent/api/v1alpha1"
	"github.com/scality/metalk8s-registry-node-agent/cmd/config"
	"github.com/scality/metalk8s-registry-node-agent/internal/controller"
	webhookv1alpha1 "github.com/scality/metalk8s-registry-node-agent/internal/webhook/v1alpha1"
	"github.com/scality/metalk8s-registry-node-agent/pkg/domain"
	"github.com/scality/metalk8s-registry-node-agent/pkg/infrastructure/di"
	"github.com/scality/metalk8s-registry-node-agent/pkg/library"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

const (
	configLoadTimeout     = 5 * time.Second
	downloadBaseURLFormat = "https://%s:%s%s/downloads/"
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(metalk8sv1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	// Get the node IP from the environment variable
	// to expose the download API URL
	downloadHost := os.Getenv("DOWNLOAD_HOST")

	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var webhookPort int
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.IntVar(&webhookPort, "webhook-port", 9443, "Port the webhook server listens on. "+
		"Defaults to 9443. Set -1 to disable the webhook server.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(
		zap.UseFlagOptions(&opts),
		zap.StacktraceLevel(zapcore.PanicLevel),
	))

	// Initialize channels between Controller Manager and the HTTP server
	filenameChan := make(chan domain.FileEventDetails)
	reconcileChan := make(chan event.GenericEvent)
	deleteChan := make(chan domain.FileEventDetails)

	// Start API server
	log.Printf("Starting %s:%s\n", config.ApplicationName, config.ApplicationVersion)

	// Initialize the single root context of the application. It is cancelled
	// when the process receives SIGINT or SIGTERM (a second signal forces an
	// immediate exit), or when a component calls cancel() after a fatal
	// failure. Every long-running component (manager, file events listener,
	// garbage collector) derives from it, so they all observe shutdown
	// through the same signal.
	ctx, cancel := context.WithCancel(ctrl.SetupSignalHandler())
	defer cancel()

	// Load configuration from environment variables under a bounded timeout
	// so a broken environment fails fast at startup.
	loadCtx, loadCancel := context.WithTimeout(ctx, configLoadTimeout)
	cfg, err := config.NewEnvironment(loadCtx)
	loadCancel()
	if err != nil {
		log.Fatalf("failed to load config: %v", err)
	}
	// Initialize the dependency container.
	container := di.NewContainer(ctx, cfg, filenameChan, deleteChan)

	logger := container.GetLogger()

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("Disabling HTTP/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
		Port:    webhookPort,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "f7f7744e.scality.com",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	downloadBaseURL := fmt.Sprintf(downloadBaseURLFormat, downloadHost, cfg.Intern.Addr[1:], cfg.RootInternAPIPath)
	if err := (&controller.NodeSolutionArchiveReconciler{
		Client:          mgr.GetClient(),
		Scheme:          mgr.GetScheme(),
		NodeName:        cfg.NodeName,
		DownloadBaseURL: downloadBaseURL,
		Container:       container,
		EventChan:       reconcileChan,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "nodesolutionarchive")
		os.Exit(1)
	}
	// nolint:goconst
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err := webhookv1alpha1.SetupNodeSolutionArchiveWebhookWithManager(mgr); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "NodeSolutionArchive")
			os.Exit(1)
		}
	}
	// +kubebuilder:scaffold:builder

	// Create a field index for the NodeSolutionArchive object
	// This will allow us to quickly find the NodeSolutionArchive object by its Name and Version
	f := func(rawObj client.Object) []string {
		versionedNamed := library.GetSolutionArchiveNameVersion(
			rawObj.(*metalk8sv1alpha1.NodeSolutionArchive).Spec.Name,
			rawObj.(*metalk8sv1alpha1.NodeSolutionArchive).Spec.Version,
		)
		return []string{versionedNamed}
	}
	err = mgr.GetFieldIndexer().IndexField(
		ctx,
		&metalk8sv1alpha1.NodeSolutionArchive{},
		"SolutionArchiveNameVersion",
		f,
	)
	if err != nil {
		setupLog.Error(err, "failed to create field index for NodeSolutionArchive")
		os.Exit(1)
	}

	// Create a field index for the NodeSolutionArchive object that match only the local node
	fLocal := func(rawObj client.Object) []string {
		versionedNamed := ""
		if rawObj.(*metalk8sv1alpha1.NodeSolutionArchive).Spec.NodeName == cfg.NodeName {
			versionedNamed = library.GetSolutionArchiveNameVersion(
				rawObj.(*metalk8sv1alpha1.NodeSolutionArchive).Spec.Name,
				rawObj.(*metalk8sv1alpha1.NodeSolutionArchive).Spec.Version,
			)
		}
		return []string{versionedNamed}
	}
	err = mgr.GetFieldIndexer().IndexField(
		ctx,
		&metalk8sv1alpha1.NodeSolutionArchive{},
		"LocalSolutionArchiveNameVersion",
		fLocal,
	)
	if err != nil {
		setupLog.Error(err, "failed to create field index for LocalNodeSolutionArchive")
		os.Exit(1)
	}

	// Create a field index for the NodeSolutionArchive object that match only the local node (without versioning)
	fUnversionedLocal := func(rawObj client.Object) []string {
		unversionedNamed := ""
		if rawObj.(*metalk8sv1alpha1.NodeSolutionArchive).Spec.NodeName == cfg.NodeName {
			unversionedNamed = rawObj.(*metalk8sv1alpha1.NodeSolutionArchive).Spec.Name
		}
		return []string{unversionedNamed}
	}
	err = mgr.GetFieldIndexer().IndexField(
		ctx,
		&metalk8sv1alpha1.NodeSolutionArchive{},
		"LocalSolutionArchiveName",
		fUnversionedLocal,
	)
	if err != nil {
		setupLog.Error(err, "failed to create field index for LocalNodeSolutionArchive")
		os.Exit(1)
	}

	// Start the goroutine that listens on the channel
	// This will listen for file events and trigger a reconcile of the NodeSolutionArchive object
	fileEventsListener := controller.NewFileEvents(
		ctx,
		logger,
		mgr.GetClient(),
		filenameChan,
		reconcileChan,
		deleteChan,
	)
	listenDone := make(chan struct{})
	go func() {
		defer close(listenDone)
		fileEventsListener.Listen()
	}()

	// Start a garbage collector
	// It will remove unused solutions archives
	go func() {
		setupLog.Info("starting garbage collector", "disabled", cfg.DisableGC)
		container.GetCleanArchivesUseCase().Execute(ctx)
	}()

	// Add the external/internal server and internal client TLS key-pair
	// watchers to the manager so cert-manager rotations are picked up live.
	setupLog.Info("Adding application certificate watchers to manager")
	for _, certWatcher := range container.GetCertWatchers() {
		if err := mgr.Add(certWatcher); err != nil {
			setupLog.Error(err, "unable to add application certificate watcher to manager")
			os.Exit(1)
		}
	}

	// Add the CA bundle watchers to the manager so renewed CAs are trusted live.
	setupLog.Info("Adding application CA watchers to manager")
	for _, caWatcher := range container.GetCAWatchers() {
		if err := mgr.Add(caWatcher); err != nil {
			setupLog.Error(err, "unable to add application CA watcher to manager")
			os.Exit(1)
		}
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	// Initialize the HTTP server.
	// This step will initialize all the application dependencies.
	httpExternServer := container.GetHTTPExternServer()

	go func() {
		setupLog.Info("http external server starting")

		// Start the HTTP server.
		serveErr := httpExternServer.ListenAndServeTLS("", "")
		if serveErr != nil {
			cancel() // Triggers graceful shutdown of the whole application

			if !errors.Is(serveErr, http.ErrServerClosed) {
				// Do not fatal here as it would break the shutdown process
				setupLog.Error(serveErr, "http server failure during startup")
			}
		}

		setupLog.Info("http external server stopped")
	}()

	httpInternalServer := container.GetHTTPInternServer()
	go func() {
		setupLog.Info("http internal server starting")

		// Start the HTTP server.
		serveErr := httpInternalServer.ListenAndServeTLS("", "")
		if serveErr != nil {
			cancel() // Triggers graceful shutdown of the whole application

			if !errors.Is(serveErr, http.ErrServerClosed) {
				// Do not fatal here as it would break the shutdown process
				setupLog.Error(serveErr, "http server failure during startup")
			}
		}

		setupLog.Info("http internal server stopped")
	}()

	go func() {
		setupLog.Info("Starting manager",
			"NODE_NAME", cfg.NodeName, "DOWNLOAD_BASE_URL", downloadBaseURL,
		)
		if err := mgr.Start(ctx); err != nil {
			setupLog.Error(err, "Failed to run manager")
			os.Exit(1)
		}
	}()

	// Start the watcher for the file system solution archive storage
	setupLog.Info("starting file system solution archive storage watcher")
	if err := container.GetFileSystemFileWatcher().StartWatchFiles(filenameChan); err != nil {
		setupLog.Error(err, "problem starting file system solution archive storage")
		os.Exit(1)
	}

	// Start the watcher for the OS mount table.
	// It detects out-of-band unmounts of solution archives and triggers a remount.
	setupLog.Info("starting mount table watcher")
	if err := container.GetFileSystemMountWatcher().StartWatchMounts(filenameChan); err != nil {
		setupLog.Error(err, "problem starting mount table watcher")
		os.Exit(1)
	}

	// Wait for a signal, or a component failure, to shut down the server and
	// important services.
	<-ctx.Done()

	// Stop the mount table watcher first: it writes to filenameChan,
	// which must not be closed while the watcher is still running.
	if err := container.GetFileSystemMountWatcher().StopWatchMounts(); err != nil {
		setupLog.Error(err, "problem stopping mount table watcher")
	}

	setupLog.V(1).Info("closing channels")
	close(filenameChan)
	setupLog.V(1).Info("channel filename closed")
	// Listen writes to the channels below: they must outlive it.
	<-listenDone
	setupLog.V(1).Info("file events listener stopped")
	close(reconcileChan)
	setupLog.V(1).Info("channel reconcile closed")
	close(deleteChan)
	setupLog.V(1).Info("channel delete closed")
	setupLog.V(1).Info("channels closed")

	// Stop the watcher for the file system solution archive storage
	if err := container.GetFileSystemFileWatcher().StopWatchFiles(); err != nil {
		setupLog.Error(err, "problem stopping file system solution archive storage")
		os.Exit(1)
	}

	logger.InfoContext(ctx, "service stopped")
}
