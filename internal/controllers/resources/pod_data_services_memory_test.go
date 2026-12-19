package resources

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/pkg/domain"
	"github.com/weka/weka-operator/internal/services"
	"github.com/weka/weka-operator/internal/services/discovery"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
)

func TestDataServicesMemory(t *testing.T) {
	tests := []struct {
		name  string
		cfg   *weka.DataServicesConfig
		want  string
		sized bool
	}{
		{name: "no config", cfg: nil, want: "6996Mi"},
		{name: "legacy frontend cores add nothing", cfg: &weka.DataServicesConfig{DataServicesFeCores: 1}, want: "6996Mi"},
		{name: "catalog adds 16GiB", cfg: &weka.DataServicesConfig{Catalog: true}, want: "23380Mi", sized: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			container := &weka.WekaContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "test-data-services"},
				Spec: weka.WekaContainerSpec{
					Image:              "quay.io/weka.io/weka-in-container:test",
					Mode:               weka.WekaContainerModeDataServices,
					NumCores:           1,
					CpuPolicy:          weka.CpuPolicyDedicatedHT,
					DataServicesConfig: tt.cfg,
				},
			}
			f := NewPodFactory(container, &discovery.DiscoveryNodeInfo{IsHt: true}, &domain.FeatureFlags{}, services.SchedulingSettings{})
			pod := makePod(weka.CpuPolicyDedicatedHT)
			hg := GetHugePagesDetails(container, nil)
			if err := f.setResources(context.Background(), pod, hg); err != nil {
				t.Fatalf("setResources: %v", err)
			}

			res := pod.Spec.Containers[0].Resources
			req := res.Requests.Memory()
			if req.String() != tt.want {
				t.Errorf("memory request = %s, want %s", req.String(), tt.want)
			}
			if lim := res.Limits.Memory(); lim.Cmp(*req) != 0 {
				t.Errorf("memory limit = %s, want == request %s", lim.String(), req.String())
			}
			created, err := f.Create(context.Background(), nil)
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			got, ok := created.Annotations[consts.CatalogSizedAnnotation]
			if ok != tt.sized || (ok && got != "true") {
				t.Errorf("%s annotation = %q (present %v), want present %v", consts.CatalogSizedAnnotation, got, ok, tt.sized)
			}
		})
	}
}
