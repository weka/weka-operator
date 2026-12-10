package platform

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weka/weka-operator/internal/config"
)

func setManaged(t *testing.T, managed bool) {
	t.Helper()
	prev := config.Config.ManagePlatformResources
	config.Config.ManagePlatformResources = managed
	t.Cleanup(func() { config.Config.ManagePlatformResources = prev })
}

func TestGateWaitFor(t *testing.T) {
	ctx := context.Background()
	g := &gateState{}
	check := func(name string, want bool) {
		t.Helper()
		if got := g.wait(ctx, name); got != want {
			t.Errorf("wait(%q) = %v, want %v", name, got, want)
		}
	}

	setManaged(t, false)
	check("csi-base", true) // unmanaged operator must not block

	setManaged(t, true)
	check("csi-base", false)

	g.set(map[string]bool{"csi-base": true, "other": false})
	check("csi-base", true)
	check("other", false)
	check("unknown", false)

	g.set(nil)
	check("csi-base", false)
}

func TestManagedObjectCacheCoversAllowListExceptSCC(t *testing.T) {
	cached := map[schema.GroupVersionKind]bool{}
	for obj := range ManagedObjectCache() {
		gvks, _, err := clientgoscheme.Scheme.ObjectKinds(obj.(client.Object))
		if err != nil {
			t.Fatal(err)
		}
		for _, gvk := range gvks {
			cached[gvk] = true
		}
	}
	for gvk := range allowedKinds {
		if gvk == sccGVK {
			continue
		}
		if !cached[gvk] {
			t.Errorf("ManagedObjectCache lacks allow-listed kind %s", gvk)
		}
	}
	if cached[sccGVK] {
		t.Error("ManagedObjectCache must not include SecurityContextConstraints")
	}
}
