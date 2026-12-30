package validation

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
)

func TestUnsafeNonExclusiveCpuPolicy(t *testing.T) {
	cluster := func(p weka.CpuPolicy) runtime.Object {
		return &weka.WekaCluster{Spec: weka.WekaClusterSpec{CpuPolicy: p}}
	}
	client := func(p weka.CpuPolicy) runtime.Object {
		return &weka.WekaClient{Spec: weka.WekaClientSpec{CpuPolicy: p}}
	}
	container := func(p weka.CpuPolicy, ownerKind string) runtime.Object {
		c := &weka.WekaContainer{Spec: weka.WekaContainerSpec{CpuPolicy: p}}
		if ownerKind != "" {
			controller := true
			c.OwnerReferences = []metav1.OwnerReference{{APIVersion: weka.GroupVersion.String(), Kind: ownerKind, Name: "parent", Controller: &controller}}
		}
		return c
	}
	tests := []struct {
		name         string
		old, new     runtime.Object // old nil = create
		wantRejected bool
	}{
		{"create cluster manual", nil, cluster(weka.CpuPolicyManual), true},
		{"create cluster shared", nil, cluster(weka.CpuPolicyShared), true},
		{"create cluster auto", nil, cluster(weka.CpuPolicyAuto), false},
		{"create cluster empty policy", nil, cluster(""), false},
		{"create client shared", nil, client(weka.CpuPolicyShared), true},
		{"create client dedicated_ht", nil, client(weka.CpuPolicyDedicatedHT), false},
		{"create standalone container manual", nil, container(weka.CpuPolicyManual, ""), true},
		{"create container owned by cluster", nil, container(weka.CpuPolicyManual, "WekaCluster"), false},
		{"create container owned by client", nil, container(weka.CpuPolicyShared, "WekaClient"), false},
		{"create container with other owner", nil, container(weka.CpuPolicyShared, "Deployment"), true},
		{"update cluster keeping manual", cluster(weka.CpuPolicyManual), cluster(weka.CpuPolicyManual), false},
		{"update client keeping shared", client(weka.CpuPolicyShared), client(weka.CpuPolicyShared), false},
		{"update cluster dedicated to shared", cluster(weka.CpuPolicyDedicated), cluster(weka.CpuPolicyShared), true},
		{"update client manual to shared", client(weka.CpuPolicyManual), client(weka.CpuPolicyShared), true},
		{"update cluster manual to auto", cluster(weka.CpuPolicyManual), cluster(weka.CpuPolicyAuto), false},
		{"update owned container auto to manual", container(weka.CpuPolicyAuto, "WekaCluster"), container(weka.CpuPolicyManual, "WekaCluster"), false},
	}
	v := unsafeNonExclusiveCpuPolicy{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := v.ValidateUpdate(context.Background(), nil, tt.old, tt.new)
			if got := len(errs) > 0; got != tt.wantRejected {
				t.Errorf("rejected = %v, want %v (errs: %v)", got, tt.wantRejected, errs)
			}
		})
	}
}
