// Command ha-surge runs the operator: a ValidatingWebhook on pods/eviction that
// gives opted-in single-replica Deployments make-before-break HA during node
// drains by detaching the doomed pod from its ReplicaSet, plus a controller that
// garbage-collects the detached cover pods.
package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"github.com/lhns/kube-ha-surge/internal/certs"
	"github.com/lhns/kube-ha-surge/internal/controller"
	"github.com/lhns/kube-ha-surge/internal/webhook/eviction"
)

// Stamped via -ldflags at build time.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	var (
		metricsAddr    string
		probeAddr      string
		leaderElect    bool
		maxSurgeSecs   int
		minReadySecs   int
		certDir        string
		webhookPort    int
		defaultEnabled bool
		showVersion    bool
		selfSignedCert bool
		certSecret     string
		webhookConfig  string
		webhookService string
	)
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "address the metric endpoint binds to")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "address the health probe binds to")
	flag.BoolVar(&leaderElect, "leader-elect", false, "enable leader election for controller manager")
	flag.IntVar(&maxSurgeSecs, "max-surge-seconds", 120, "max time to hold an eviction waiting for a stand-in before failing open")
	flag.IntVar(&minReadySecs, "min-ready-seconds", 20, "how long a replacement must have been Ready before the eviction goes through")
	flag.StringVar(&certDir, "webhook-cert-dir", "/tmp/k8s-webhook-server/serving-certs", "directory holding the webhook serving cert (tls.crt/tls.key)")
	flag.IntVar(&webhookPort, "webhook-port", 9443, "port the webhook server binds to")
	flag.BoolVar(&defaultEnabled, "default-enabled", false, "cluster-wide default for the opt-in cascade when neither the Deployment annotation nor the Namespace label sets ha-surge.lhns.de/enabled")
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.BoolVar(&selfSignedCert, "self-signed-cert", false, "mint and rotate the webhook serving cert in --cert-secret and inject its CA into --webhook-config")
	flag.StringVar(&certSecret, "cert-secret", "ha-surge-webhook-tls", "Secret in POD_NAMESPACE holding the serving cert (--self-signed-cert)")
	flag.StringVar(&webhookConfig, "webhook-config", "ha-surge", "ValidatingWebhookConfiguration whose caBundle is kept current (--self-signed-cert)")
	flag.StringVar(&webhookService, "webhook-service", "ha-surge-webhook", "Service in POD_NAMESPACE fronting the webhook, for the cert's DNS name (--self-signed-cert)")
	opts := zap.Options{Development: false}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	if showVersion {
		fmt.Printf("ha-surge %s (commit %s, built %s)\n", version, commit, date)
		return
	}

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("setup")
	log.Info("starting ha-surge", "version", version, "commit", commit, "date", date)

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		log.Error(err, "add client-go scheme")
		os.Exit(1)
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         leaderElect,
		LeaderElectionID:       "ha-surge.lhns.de",
		WebhookServer: webhook.NewServer(webhook.Options{
			Port:    webhookPort,
			CertDir: certDir,
		}),
	})
	if err != nil {
		log.Error(err, "unable to build manager")
		os.Exit(1)
	}

	maxSurge := time.Duration(maxSurgeSecs) * time.Second
	minReady := time.Duration(minReadySecs) * time.Second

	// The webhook reads pods/deployments/replicasets/pvcs directly (uncached):
	// eviction QPS is tiny, and a direct reader avoids lazy-informer warmup
	// racing the first admission call.
	directClient, err := client.New(mgr.GetConfig(), client.Options{Scheme: scheme})
	if err != nil {
		log.Error(err, "unable to build direct client")
		os.Exit(1)
	}

	startWebhook := func() {
		mgr.GetWebhookServer().Register("/validate-eviction", &webhook.Admission{
			Handler: eviction.NewHandler(directClient, maxSurge, minReady, defaultEnabled, ctrl.Log.WithName("webhook")),
		})
	}
	// The webhook server loads its cert at start, so with a self-signed cert it
	// is added only once the cert is mounted; until then evictions fail open.
	webhookAdded := make(chan struct{})
	if selfSignedCert {
		namespace := os.Getenv("POD_NAMESPACE")
		if namespace == "" {
			log.Error(nil, "--self-signed-cert needs POD_NAMESPACE")
			os.Exit(1)
		}
		ready, err := certs.AddSelfSigned(mgr, certs.Options{
			Secret:        types.NamespacedName{Namespace: namespace, Name: certSecret},
			WebhookConfig: webhookConfig,
			DNSName:       webhookService + "." + namespace + ".svc",
			CertDir:       certDir,
		})
		if err != nil {
			log.Error(err, "unable to set up cert rotator")
			os.Exit(1)
		}
		go func() {
			<-ready
			startWebhook()
			close(webhookAdded)
		}()
	} else {
		startWebhook()
		close(webhookAdded)
	}

	if err := controller.NewDetachReconciler(mgr.GetClient(), minReady, ctrl.Log.WithName("controller")).
		SetupWithManager(mgr); err != nil {
		log.Error(err, "unable to set up detach controller")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		log.Error(err, "add healthz")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("webhook", func(req *http.Request) error {
		select {
		case <-webhookAdded:
			return mgr.GetWebhookServer().StartedChecker()(req)
		default:
			return errors.New("webhook cert not ready")
		}
	}); err != nil {
		log.Error(err, "add readyz")
		os.Exit(1)
	}

	log.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		log.Error(err, "manager exited")
		os.Exit(1)
	}
}
