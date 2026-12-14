//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/lhns/kube-ha-surge/internal/certs"
)

func TestSelfSignedCerts_FillSecretAndCABundle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "certs-it"}}
	if err := k8sClient.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "ha-surge-webhook-tls", Namespace: ns.Name}}
	if err := k8sClient.Create(ctx, secret); err != nil {
		t.Fatal(err)
	}
	ignore := admissionregistrationv1.Ignore
	none := admissionregistrationv1.SideEffectClassNone
	port := int32(443)
	path := "/validate-eviction"
	whc := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "ha-surge"},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{{
			Name:                    "eviction.ha-surge.lhns.de",
			AdmissionReviewVersions: []string{"v1"},
			SideEffects:             &none,
			FailurePolicy:           &ignore,
			ClientConfig: admissionregistrationv1.WebhookClientConfig{
				Service: &admissionregistrationv1.ServiceReference{Name: "ha-surge-webhook", Namespace: ns.Name, Path: &path, Port: &port},
			},
		}},
	}
	if err := k8sClient.Create(ctx, whc); err != nil {
		t.Fatal(err)
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: clientgoscheme.Scheme, Metrics: metricsserver.Options{BindAddress: "0"}})
	if err != nil {
		t.Fatal(err)
	}
	certDir := t.TempDir()
	dnsName := "ha-surge-webhook." + ns.Name + ".svc"
	ready, err := certs.AddSelfSigned(mgr, certs.Options{
		Secret:        types.NamespacedName{Namespace: ns.Name, Name: secret.Name},
		WebhookConfig: whc.Name,
		DNSName:       dnsName,
		CertDir:       certDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = mgr.Start(ctx) }()

	deadline := time.Now().Add(30 * time.Second)
	for {
		var gotSecret corev1.Secret
		var gotWHC admissionregistrationv1.ValidatingWebhookConfiguration
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: secret.Name}, &gotSecret); err != nil {
			t.Fatal(err)
		}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: whc.Name}, &gotWHC); err != nil {
			t.Fatal(err)
		}
		ca := gotSecret.Data["ca.crt"]
		if len(gotSecret.Data["tls.crt"]) > 0 && len(gotSecret.Data["tls.key"]) > 0 && len(ca) > 0 &&
			bytes.Equal(gotWHC.Webhooks[0].ClientConfig.CABundle, ca) {
			assertServesDNSName(t, gotSecret.Data["tls.crt"], dnsName)
			// envtest has no kubelet: stand in for the Secret volume mount.
			for name, data := range gotSecret.Data {
				if err := os.WriteFile(filepath.Join(certDir, name), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-ready:
				return
			case <-time.After(30 * time.Second):
				t.Fatal("ready never closed after the cert was mounted")
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("secret keys %v, caBundle matches CA: %v", keys(gotSecret.Data), bytes.Equal(gotWHC.Webhooks[0].ClientConfig.CABundle, ca))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func assertServesDNSName(t *testing.T, certPEM []byte, dnsName string) {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatal("tls.crt is not PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(cert.DNSNames, dnsName) {
		t.Fatalf("cert DNS names %v lack %s", cert.DNSNames, dnsName)
	}
}

func keys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
