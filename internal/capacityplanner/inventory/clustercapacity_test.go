package inventory

import (
	"strings"
	"testing"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/weka/weka-operator/internal/capacityplanner"
	"github.com/weka/weka-operator/internal/config"
)

// A spec without protection gets the Helm defaults, as the operator plans it; set values win.
func TestClusterCapacityTarget_ProtectionDefaults(t *testing.T) {
	saved := config.Config.DriveSharing
	defer func() { config.Config.DriveSharing = saved }()
	config.Config.DriveSharing.DefaultStripeWidth, config.Config.DriveSharing.DefaultRedundancyLevel, config.Config.DriveSharing.DefaultHotSpare = 4, 2, 1

	spec := weka.WekaClusterSpec{Dynamic: &weka.WekaClusterTemplate{ClusterCapacity: "100TiB", DriveContainers: 8}}
	s, desired, err := ClusterCapacityTarget(&spec)
	if err != nil {
		t.Fatal(err)
	}
	if s.StripeWidth != 4 || s.RedundancyLevel != 2 || s.HotSpare != 1 || desired.TlcRawGiB+desired.QlcRawGiB == 0 || desired.DriveContainers != 8 {
		t.Errorf("got scheme %+v desired %+v, want 4+2+1 and a non-zero raw target with driveContainers 8", s, desired)
	}

	spec.StripeWidth = 3
	if s, _, _ = ClusterCapacityTarget(&spec); s.StripeWidth != 3 || s.RedundancyLevel != 2 {
		t.Errorf("got scheme %+v, want the spec's stripe width 3 and the default redundancy 2", s)
	}
}

// An infeasible plan blocked only by a node whose drive container is being deleted is deferred, with the
// plan placed once it is gone; one that more nodes would need is not.
func TestDeletionDeferral(t *testing.T) {
	cons := &capacityplanner.CapacityConstraints{
		TlcCapacityPerCoreGiB: 5 * 1024, QlcCapacityPerCoreGiB: 50 * 1024, MinChunkSizeGiB: 384,
		HugepagesPerCoreMiB: 1600, MemoryBaseMiB: 8000, MemoryPerCoreMiB: 3000, AllowInPlaceGrowth: true,
	}
	s := capacityplanner.ProtectionScheme{StripeWidth: 3, RedundancyLevel: 2, HotSpare: 1}
	var inv []capacityplanner.NodeCapacity
	computeNodes := map[string]bool{}
	for _, n := range []string{"n1", "n2", "n3", "n4", "n5", "n6"} {
		inv = append(inv, capacityplanner.NodeCapacity{NodeName: n, FDValue: n, TlcGiB: 10240, AllocatableCPU: 64,
			AvailableHugepagesMiB: 1 << 28, AvailableMemoryMiB: 1 << 28})
		computeNodes[n] = true
	}
	inv[5].HasDeletingDriveContainer = true
	now := metav1.Now()
	dying := &weka.WekaContainer{ObjectMeta: metav1.ObjectMeta{Name: "d6", DeletionTimestamp: &now, Finalizers: []string{"x"}}}
	dying.Spec.Mode, dying.Spec.NodeAffinity = weka.WekaContainerModeDrive, "n6"

	desired := capacityplanner.DesiredCapacity{TlcRawGiB: 6 * 4096}
	if plan := capacityplanner.PlanCapacity(desired, s, nil, nil, inv, computeNodes, cons); plan.Infeasible == "" {
		t.Fatal("want the plan infeasible while n6 is barred")
	}
	msg, after := DeletionDeferral(desired, s, nil, nil, inv, computeNodes, cons, []*weka.WekaContainer{dying})
	if !strings.Contains(msg, "d6 on n6") || after.Infeasible != "" || len(after.Create) != 6 {
		t.Fatalf("want a deferral naming d6 on n6 and a 6-container plan, got %q, %+v", msg, after)
	}

	desired.TlcRawGiB = 6 * 20480 // more than every node holds, deletion or not
	if msg, _ := DeletionDeferral(desired, s, nil, nil, inv, computeNodes, cons, []*weka.WekaContainer{dying}); msg != "" {
		t.Fatalf("want no deferral when capacity is short anyway, got %q", msg)
	}
}
