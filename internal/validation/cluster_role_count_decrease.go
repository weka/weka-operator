package validation

import (
	"context"
	"fmt"

	"github.com/weka/weka-operator/internal/controllers/allocator"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1/condition"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// clusterRoleCountDecrease flags lowering a spec.dynamicTemplate container count: the operator only creates
// containers, so the surplus keeps running until deleted by hand.
type clusterRoleCountDecrease struct{}

func (clusterRoleCountDecrease) ID() string { return "cluster_role_count_decrease" }

func (clusterRoleCountDecrease) ValidateUpdate(_ context.Context, _ client.Client, oldObj, newObj runtime.Object) field.ErrorList {
	oldCluster, ok := oldObj.(*weka.WekaCluster)
	if !ok || oldCluster.Spec.Dynamic == nil {
		return nil
	}
	newCluster, ok := newObj.(*weka.WekaCluster)
	if !ok {
		return nil
	}
	o, n := oldCluster.Spec.Dynamic, newCluster.Spec.Dynamic
	if n == nil {
		n = &weka.WekaClusterTemplate{}
	}
	// Effective counts: 0 on compute/drive means the form-cluster minimum.
	oe, ne := allocator.GetWekaContainerNumbers(o), allocator.GetWekaContainerNumbers(n)

	// raw is the value as written, shown when it differs from the effective new count; -1 on s3 is daemonset mode.
	type check struct {
		fieldName, role string
		old, new, raw   int
	}
	var checks []check
	// A switch from clusterCapacity or auto full drives keeps the per-node containers, so old 0 is no minimum.
	if !o.UsesClusterCapacity() && !o.UsesAutoFullDrives() && !n.UsesClusterCapacity() && !n.UsesAutoFullDrives() {
		checks = append(checks,
			check{"computeContainers", weka.WekaContainerModeCompute, oe.Compute, ne.Compute, n.ComputeContainers},
			check{"driveContainers", weka.WekaContainerModeDrive, oe.Drive, ne.Drive, n.DriveContainers})
	}
	// s3/nfs/smbw/data-services containers are created only after formation, so before it nothing is running.
	if meta.IsStatusConditionTrue(oldCluster.Status.Conditions, condition.CondClusterCreated) {
		checks = append(checks,
			check{"s3Containers", weka.WekaContainerModeS3, o.S3Containers, n.S3Containers, n.S3Containers},
			check{"nfsContainers", weka.WekaContainerModeNfs, o.NfsContainers, n.NfsContainers, n.NfsContainers},
			check{"smbwContainers", weka.WekaContainerModeSmbw, o.SmbwContainers, n.SmbwContainers, n.SmbwContainers},
			check{"dataServicesContainers", weka.WekaContainerModeDataServices, o.DataServicesContainers, n.DataServicesContainers, n.DataServicesContainers})
	}

	var errs field.ErrorList
	for _, ch := range checks {
		if ch.old <= 0 || ch.new < 0 || ch.new >= ch.old {
			continue
		}
		to := fmt.Sprint(ch.raw)
		if ch.raw != ch.new {
			to = fmt.Sprintf("%d (form-cluster minimum %d)", ch.raw, ch.new)
		}
		errs = append(errs, field.Invalid(field.NewPath("spec", "dynamicTemplate", ch.fieldName), ch.raw,
			fmt.Sprintf("lowering %s from %d to %s does not remove containers: the operator never scales down. "+
				"To shrink, delete %s WekaContainers until %d remain; the operator will not recreate them.",
				ch.fieldName, ch.old, to, ch.role, ch.new)))
	}
	return errs
}
