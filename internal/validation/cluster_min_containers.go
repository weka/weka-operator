package validation

import (
	"context"
	"fmt"

	wekav1alpha1 "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"

	globalconfig "github.com/weka/weka-operator/internal/config"
)

// clusterMinContainers rejects a pinned driveContainers/computeContainers below the minimum weka needs
// to form a cluster at all (FormClusterMinDrive/ComputeContainers — 5 by default, 3 with
// ALLOW_SINGLE_PARITY). Below it FormCluster refuses to proceed and the cluster loops on
// MinContainersNotReady forever with its containers healthy but idle — a plan the planner happily
// accepts, e.g. clusterCapacity alongside a single pinned count of 3. smbwContainers is held to
// FormSmbwClusterMinContainerCount the same way; 0 is how SMB-W is left out or torn down.
//
// Only explicit pins are checked, which is why auto-full-drives never reaches the body: both counts are
// 0 there by definition, so the "unset" skip fires first.
type clusterMinContainers struct{}

const (
	formClusterConsequence = "weka needs to form a cluster — the cluster would never be created, it would wait " +
		"forever on MinContainersNotReady with its containers running but idle"
	formSmbwClusterConsequence = "weka needs to form an SMB-W cluster — the SMB-W cluster would never be " +
		"created, the operator would wait forever for more ready SMB-W containers"
)

func (clusterMinContainers) ID() string {
	return "cluster_min_containers"
}

func (clusterMinContainers) Validate(_ context.Context, _ client.Client, obj runtime.Object) field.ErrorList {
	cluster, ok := obj.(*wekav1alpha1.WekaCluster)
	if !ok {
		return nil
	}
	if cluster.Spec.Dynamic == nil {
		return nil
	}
	config := cluster.Spec.Dynamic

	// An expand cluster joins an existing weka cluster and never forms one, so the minimum does not apply
	// when no role falls back to it: both counts are pinned, or clusterCapacity sizes the unset role through
	// the planner. In plain count mode an unset role is created at the form-cluster minimum, and on fewer
	// nodes than that its extra pods stay Pending and the join waits forever.
	if cluster.IsExpand() && ((config.DriveContainers > 0 && config.ComputeContainers > 0) || config.UsesClusterCapacity()) {
		return nil
	}

	checks := []struct {
		field string
		count int
		min   int
		// role is the wording used in the remedy, and differs from field for readability.
		role        string
		consequence string
	}{
		{"driveContainers", config.DriveContainers, globalconfig.Consts.FormClusterMinDriveContainers, "drive", formClusterConsequence},
		{"computeContainers", config.ComputeContainers, globalconfig.Consts.FormClusterMinComputeContainers, "compute", formClusterConsequence},
		{"smbwContainers", config.SmbwContainers, globalconfig.Consts.FormSmbwClusterMinContainerCount, "SMB-W", formSmbwClusterConsequence},
	}

	var out field.ErrorList
	for _, c := range checks {
		if c.min <= 0 { // minimum disabled by configuration — nothing to enforce
			continue
		}
		if c.count <= 0 { // unset: derived elsewhere (see type doc)
			continue
		}
		if c.count >= c.min {
			continue
		}
		remedy := fmt.Sprintf("raise %s to at least %d", c.field, c.min)
		if cluster.IsExpand() {
			remedy = "pin both driveContainers and computeContainers, or size the cluster with clusterCapacity " +
				"(an expand cluster may then go below the minimum), or " + remedy
		}
		detail := fmt.Sprintf(
			"spec.dynamicTemplate.%s (%d) is below the %d %s container(s) %s. %s.",
			c.field, c.count, c.min, c.role, c.consequence, remedy,
		)
		out = append(out, field.Invalid(field.NewPath("spec", "dynamicTemplate", c.field), c.count, detail))
	}
	return out
}
