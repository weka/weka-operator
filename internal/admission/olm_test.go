package admission

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/go-logr/logr"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/weka/weka-operator/internal/config"
)

func TestOLMWebhookDefinitionsMatchBuildVWC(t *testing.T) {
	want := newTestWebhookManager().buildVWC(nil).Webhooks
	got := OLMWebhookDefinitions()
	if len(got) != len(want) {
		t.Fatalf("got %d definitions, buildVWC builds %d", len(got), len(want))
	}
	for i := range want {
		w := &want[i]
		g := got[i]
		if g.GenerateName != w.Name || g.WebhookPath != *w.ClientConfig.Service.Path {
			t.Errorf("[%d] %s %s, want %s %s", i, g.GenerateName, g.WebhookPath, w.Name, *w.ClientConfig.Service.Path)
		}
		if !reflect.DeepEqual(g.Rules, w.Rules) {
			t.Errorf("[%s] rules = %+v, want %+v", w.Name, g.Rules, w.Rules)
		}
		if !reflect.DeepEqual(g.ObjectSelector, w.ObjectSelector) {
			t.Errorf("[%s] objectSelector = %+v, want %+v", w.Name, g.ObjectSelector, w.ObjectSelector)
		}
		if g.FailurePolicy != *w.FailurePolicy || g.SideEffects != *w.SideEffects || g.TimeoutSeconds != *w.TimeoutSeconds {
			t.Errorf("[%s] failurePolicy/sideEffects/timeout = %s/%s/%d, want %s/%s/%d", w.Name,
				g.FailurePolicy, g.SideEffects, g.TimeoutSeconds, *w.FailurePolicy, *w.SideEffects, *w.TimeoutSeconds)
		}
		if !reflect.DeepEqual(g.AdmissionReviewVersions, w.AdmissionReviewVersions) {
			t.Errorf("[%s] admissionReviewVersions = %v, want %v", w.Name, g.AdmissionReviewVersions, w.AdmissionReviewVersions)
		}
		if g.DeploymentName != olmDeploymentName || g.ContainerPort != olmContainerPort || g.TargetPort != config.DefaultWebhookPort {
			t.Errorf("[%s] unexpected deployment/ports: %s %d->%d", w.Name, g.DeploymentName, g.ContainerPort, g.TargetPort)
		}
	}
}

func TestPrepareOLMManagedWritesNothingAndRemovesSelfManaged(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cfg := config.WebhookConfig{
		CertDir:     filepath.Join(t.TempDir(), "certs"),
		SecretName:  "cert-secret",
		ServiceName: "svc",
		WebhookName: "legacy-vwc",
		OLMManaged:  true,
	}
	ns := "weka-operator-system"
	legacyVWC := &admissionregistrationv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: cfg.WebhookName}}
	legacySecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: cfg.SecretName, Namespace: ns}}
	olmVWC := &admissionregistrationv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "validate.wekacluster.weka.io-abcde"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(legacyVWC, legacySecret, olmVWC).Build()

	m := NewWebhookManager(c, cfg, ns, logr.Discard())
	for i := 0; i < 2; i++ {
		if err := m.Prepare(context.Background()); err != nil {
			t.Fatalf("Prepare run %d: %v", i, err)
		}
	}

	ctx := context.Background()
	if err := c.Get(ctx, client.ObjectKeyFromObject(legacyVWC), &admissionregistrationv1.ValidatingWebhookConfiguration{}); !apierrors.IsNotFound(err) {
		t.Errorf("legacy VWC should be deleted, got err=%v", err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(legacySecret), &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Errorf("legacy Secret should be deleted, got err=%v", err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(olmVWC), &admissionregistrationv1.ValidatingWebhookConfiguration{}); err != nil {
		t.Errorf("OLM-created VWC must be left alone: %v", err)
	}
	if _, err := os.Stat(cfg.CertDir); !os.IsNotExist(err) {
		t.Errorf("OLM mode must not write certs to disk, stat err=%v", err)
	}
}
