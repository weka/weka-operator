package validation

import (
	"context"
	"fmt"

	wekav1alpha1 "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// unsafeNonExclusiveCpuPolicy rejects cpuPolicy manual and shared: both run WEKA on cores that other
// processes may use. On update only a change to one of them is rejected, so objects created before
// this policy stay editable. WekaContainers controlled by a WekaCluster or WekaClient are skipped:
// their parent was checked.
type unsafeNonExclusiveCpuPolicy struct{}

func (unsafeNonExclusiveCpuPolicy) ID() string { return "unsafe_non_exclusive_cpu_policy" }

func (v unsafeNonExclusiveCpuPolicy) ValidateUpdate(_ context.Context, _ client.Client, oldObj, newObj runtime.Object) field.ErrorList {
	p, ok := checkedCpuPolicy(newObj)
	if !ok || (p != wekav1alpha1.CpuPolicyManual && p != wekav1alpha1.CpuPolicyShared) {
		return nil
	}
	if oldP, _ := checkedCpuPolicy(oldObj); oldP == p {
		return nil
	}
	return field.ErrorList{field.Forbidden(field.NewPath("spec", "cpuPolicy"), fmt.Sprintf(
		"cpuPolicy %s gives WEKA non-exclusive cores: other processes run on them unless you pin every other "+
			"process on every backend and client node away from them (for manual, away from the coreIds you list). "+
			"Almost no deployment needs this; use auto. To allow it anyway, set the operator Helm value "+
			"admissionPolicies.policies.%s=warn", p, v.ID()))}
}

// checkedCpuPolicy returns the object's cpuPolicy, and false for objects this policy skips.
func checkedCpuPolicy(obj runtime.Object) (wekav1alpha1.CpuPolicy, bool) {
	switch o := obj.(type) {
	case *wekav1alpha1.WekaCluster:
		return o.Spec.CpuPolicy, true
	case *wekav1alpha1.WekaClient:
		return o.Spec.CpuPolicy, true
	case *wekav1alpha1.WekaContainer:
		if ref := metav1.GetControllerOf(o); ref != nil && ref.APIVersion == wekav1alpha1.GroupVersion.String() &&
			(ref.Kind == "WekaCluster" || ref.Kind == "WekaClient") {
			return "", false
		}
		return o.Spec.CpuPolicy, true
	}
	return "", false
}
