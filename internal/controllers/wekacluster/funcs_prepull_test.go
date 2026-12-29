package wekacluster

import (
	"context"
	"testing"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	globalconfig "github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/services"
)

// controller-runtime recovers a panic only in the reconcile goroutine: raised in a pre-pull worker, it would end
// the operator process, and this test binary with it.
func TestHandleImagePrePullUnusableConfiguration(t *testing.T) {
	useSettings(t)
	t.Cleanup(func() {
		if err := services.RefreshSettings(context.Background(), newFakeClient(t)); err != nil {
			t.Errorf("RefreshSettings: %v", err)
		}
	})
	policy := func(name string) *weka.WekaPolicy {
		p := &weka.WekaPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: globalconfig.Config.OperatorPodNamespace}}
		p.Spec.Payload.Configuration = &weka.ConfigurationPayload{}
		return p
	}
	if err := services.RefreshSettings(context.Background(), newFakeClient(t, policy("a"), policy("b"))); err == nil {
		t.Fatal("two configuration policies must be unusable")
	}

	loop := newUpgradeLoop(t, testClusterFor(t), nil)
	defer func() {
		if recover() == nil {
			t.Error("want a panic the reconciler can recover")
		}
	}()
	_ = loop.handleImagePrePull(context.Background()) //nolint:errcheck // panics
}
