package resources

import (
	"context"
	"testing"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/pkg/domain"
	"github.com/weka/weka-operator/internal/services"
	"github.com/weka/weka-operator/internal/services/discovery"
)

// TestAddCpuLimitEnv checks CPU_LIMIT, which the runtime compares with its cpuset to detect
// non-exclusive cores: set only on pods sized for exclusive CPUs, to the weka container's CPU limit.
func TestAddCpuLimitEnv(t *testing.T) {
	region := 0
	cpu := func(req, lim string) *weka.PodResourcesSpec {
		return &weka.PodResourcesSpec{Requests: weka.PodResources{Cpu: resource.MustParse(req)}, Limits: weka.PodResources{Cpu: resource.MustParse(lim)}}
	}
	cases := []struct {
		name       string
		policy     weka.CpuPolicy
		isHt       bool
		resources  *weka.PodResourcesSpec
		numa       *weka.WekaNuma
		burstyInit bool
		want       string // "" = env absent
	}{
		{name: "auto on HT node", policy: weka.CpuPolicyAuto, isHt: true, want: "9"},
		{name: "dedicated", policy: weka.CpuPolicyDedicated, want: "5"},
		{name: "override wins", policy: weka.CpuPolicyDedicatedHT, isHt: true, resources: cpu("12", "12"), want: "12"},
		{name: "fractional override", policy: weka.CpuPolicyDedicated, resources: cpu("4500m", "4500m")},
		{name: "burstable override", policy: weka.CpuPolicyDedicated, resources: cpu("4", "8")},
		{name: "burstable init container", policy: weka.CpuPolicyDedicated, burstyInit: true},
		{name: "shared", policy: weka.CpuPolicyShared, resources: cpu("4", "4")},
		{name: "dra", policy: weka.CpuPolicyDedicated,
			numa: &weka.WekaNuma{Single: true, Region: &region, Method: weka.WekaNumaMethodDra}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			container := &weka.WekaContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "c"},
				Spec: weka.WekaContainerSpec{
					Mode:      weka.WekaContainerModeCompute,
					NumCores:  4,
					CpuPolicy: tc.policy,
					Resources: tc.resources,
					Numa:      tc.numa,
				},
			}
			f := NewPodFactory(container, &discovery.DiscoveryNodeInfo{IsHt: tc.isHt}, &domain.FeatureFlags{}, services.SchedulingSettings{})
			pod := makePod(tc.policy)
			pod.Spec.Containers[0].Name = consts.WekaContainerName
			if tc.burstyInit {
				pod.Spec.InitContainers = []corev1.Container{{Name: otelInstallerContainerName, Resources: HelperContainerResources()}}
			}
			if err := f.setResources(context.Background(), pod, GetHugePagesDetails(container, nil)); err != nil {
				t.Fatalf("setResources: %v", err)
			}
			addCpuLimitEnv(pod)
			got := ""
			for _, e := range pod.Spec.Containers[0].Env {
				if e.Name == "CPU_LIMIT" {
					got = e.Value
				}
			}
			if got != tc.want {
				t.Errorf("CPU_LIMIT = %q, want %q", got, tc.want)
			}
		})
	}
}
