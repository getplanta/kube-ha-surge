// Package certs lets the operator mint and rotate its own webhook serving
// certificate, for clusters without cert-manager where the chart is rendered
// without cluster access (GitOps), so Helm's install-time generation can't be used.
package certs

import (
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/open-policy-agent/cert-controller/pkg/rotator"
)

// Options names the objects the rotator keeps in sync.
type Options struct {
	// Secret must already exist (the chart ships it empty); the rotator fills it.
	Secret        types.NamespacedName
	WebhookConfig string
	DNSName       string
	CertDir       string
}

// AddSelfSigned registers the rotator with mgr. The returned channel closes once
// the Secret's certificate is mounted in CertDir and the CA is in the webhook
// config, so the webhook server can start.
//
// Every replica runs it, not only the leader: a replica that never rotates would
// never see its own channel close. Replicas only rewrite an invalid certificate,
// and the apiserver's resourceVersion check settles a race at startup.
func AddSelfSigned(mgr manager.Manager, opts Options) (<-chan struct{}, error) {
	ready := make(chan struct{})
	err := rotator.AddRotator(mgr, &rotator.CertRotator{
		SecretKey:      opts.Secret,
		CertDir:        opts.CertDir,
		CAName:         "ha-surge-ca",
		CAOrganization: "ha-surge",
		DNSName:        opts.DNSName,
		IsReady:        ready,
		Webhooks:       []rotator.WebhookInfo{{Name: opts.WebhookConfig, Type: rotator.Validating}},
	})
	return ready, err
}
