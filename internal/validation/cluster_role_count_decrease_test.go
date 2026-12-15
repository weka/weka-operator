package validation

import (
	"context"
	"strings"
	"testing"

	globalconfig "github.com/weka/weka-operator/internal/config"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1/condition"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestClusterRoleCountDecrease(t *testing.T) {
	defer func(c, d int) {
		globalconfig.Consts.FormClusterMinComputeContainers, globalconfig.Consts.FormClusterMinDriveContainers = c, d
	}(globalconfig.Consts.FormClusterMinComputeContainers, globalconfig.Consts.FormClusterMinDriveContainers)
	globalconfig.Consts.FormClusterMinComputeContainers, globalconfig.Consts.FormClusterMinDriveContainers = 3, 4

	cluster := func(d *weka.WekaClusterTemplate) *weka.WekaCluster {
		return &weka.WekaCluster{Spec: weka.WekaClusterSpec{Dynamic: d}}
	}
	formed := func(d *weka.WekaClusterTemplate) *weka.WekaCluster {
		c := cluster(d)
		c.Status.Conditions = []metav1.Condition{{Type: condition.CondClusterCreated, Status: metav1.ConditionTrue}}
		return c
	}
	cases := []struct {
		name       string
		old, new   *weka.WekaCluster
		wantField  string
		wantDetail string
	}{
		{name: "create", new: cluster(&weka.WekaClusterTemplate{NfsContainers: 2})},
		{name: "unchanged", old: formed(&weka.WekaClusterTemplate{NfsContainers: 3}), new: cluster(&weka.WekaClusterTemplate{NfsContainers: 3})},
		{name: "increase", old: formed(&weka.WekaClusterTemplate{NfsContainers: 2}), new: cluster(&weka.WekaClusterTemplate{NfsContainers: 3})},
		{name: "unset", old: formed(&weka.WekaClusterTemplate{NfsContainers: 3}), new: cluster(&weka.WekaClusterTemplate{}),
			wantField: "spec.dynamicTemplate.nfsContainers"},
		{name: "nfs to zero", old: formed(&weka.WekaClusterTemplate{NfsContainers: 3}), new: cluster(&weka.WekaClusterTemplate{NfsContainers: 0}),
			wantField: "spec.dynamicTemplate.nfsContainers"},
		{name: "s3 to daemonset", old: formed(&weka.WekaClusterTemplate{S3Containers: 3}), new: cluster(&weka.WekaClusterTemplate{S3Containers: -1})},
		{name: "compute to form-cluster minimum", old: cluster(&weka.WekaClusterTemplate{ComputeContainers: 10, DriveContainers: 6}), new: cluster(&weka.WekaClusterTemplate{DriveContainers: 6}),
			wantField: "spec.dynamicTemplate.computeContainers", wantDetail: "from 10 to 0 (form-cluster minimum 3)"},
		{name: "formed compute decrease", old: formed(&weka.WekaClusterTemplate{ComputeContainers: 6, DriveContainers: 6}), new: cluster(&weka.WekaClusterTemplate{ComputeContainers: 4, DriveContainers: 6}),
			wantField: "spec.dynamicTemplate.computeContainers", wantDetail: "delete compute WekaContainers until 4 remain"},
		{name: "compute to zero at minimum", old: cluster(&weka.WekaClusterTemplate{ComputeContainers: 3, DriveContainers: 6}), new: cluster(&weka.WekaClusterTemplate{DriveContainers: 6})},
		{name: "compute and drive to zero (auto full drives)", old: cluster(&weka.WekaClusterTemplate{ComputeContainers: 10, DriveContainers: 6}), new: cluster(&weka.WekaClusterTemplate{})},
		{name: "compute from zero to below minimum", old: cluster(&weka.WekaClusterTemplate{DriveContainers: 6}), new: cluster(&weka.WekaClusterTemplate{ComputeContainers: 2, DriveContainers: 6}),
			wantField: "spec.dynamicTemplate.computeContainers", wantDetail: "from 3 to 2 does not"},
		{name: "compute from zero to above minimum", old: cluster(&weka.WekaClusterTemplate{DriveContainers: 6}), new: cluster(&weka.WekaClusterTemplate{ComputeContainers: 4, DriveContainers: 6})},
		{name: "drive to form-cluster minimum", old: cluster(&weka.WekaClusterTemplate{ComputeContainers: 6, DriveContainers: 8}), new: cluster(&weka.WekaClusterTemplate{ComputeContainers: 6}),
			wantField: "spec.dynamicTemplate.driveContainers", wantDetail: "from 8 to 0 (form-cluster minimum 4) does not remove containers: the operator never scales down. To shrink, delete drive WekaContainers until 4 remain"},
		{name: "pre-formation compute decrease", old: cluster(&weka.WekaClusterTemplate{ComputeContainers: 6, DriveContainers: 6}), new: cluster(&weka.WekaClusterTemplate{ComputeContainers: 4, DriveContainers: 6}),
			wantField: "spec.dynamicTemplate.computeContainers"},
		{name: "compute decrease under clusterCapacity", old: cluster(&weka.WekaClusterTemplate{ComputeContainers: 6, ClusterCapacity: "100TiB"}),
			new: cluster(&weka.WekaClusterTemplate{ComputeContainers: 4, ClusterCapacity: "100TiB"})},
		{name: "drive decrease under auto full drives", old: cluster(&weka.WekaClusterTemplate{DriveContainers: 6}), new: cluster(&weka.WekaClusterTemplate{})},
		{name: "auto full drives to counts", old: cluster(&weka.WekaClusterTemplate{}), new: cluster(&weka.WekaClusterTemplate{ComputeContainers: 2, DriveContainers: 6})},
		{name: "clusterCapacity to counts", old: cluster(&weka.WekaClusterTemplate{ClusterCapacity: "100TiB"}), new: cluster(&weka.WekaClusterTemplate{ComputeContainers: 2, DriveContainers: 2})},
		{name: "nil new template", old: formed(&weka.WekaClusterTemplate{NfsContainers: 3}), new: cluster(nil),
			wantField: "spec.dynamicTemplate.nfsContainers", wantDetail: "delete nfs WekaContainers until 0 remain"},
		{name: "nil new template keeps compute and drive (auto full drives)", old: formed(&weka.WekaClusterTemplate{ComputeContainers: 10, DriveContainers: 6}), new: cluster(nil)},
		{name: "pre-formation nfs decrease", old: cluster(&weka.WekaClusterTemplate{NfsContainers: 3}), new: cluster(&weka.WekaClusterTemplate{NfsContainers: 2})},
		{name: "nfs decrease", old: formed(&weka.WekaClusterTemplate{NfsContainers: 3}), new: cluster(&weka.WekaClusterTemplate{NfsContainers: 2}),
			wantField: "spec.dynamicTemplate.nfsContainers"},
		{name: "data-services decrease", old: formed(&weka.WekaClusterTemplate{DataServicesContainers: 4}), new: cluster(&weka.WekaClusterTemplate{DataServicesContainers: 1}),
			wantField: "spec.dynamicTemplate.dataServicesContainers"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var old runtime.Object // a typed nil would not read as "no old object"
			if tc.old != nil {
				old = tc.old
			}
			errs := clusterRoleCountDecrease{}.ValidateUpdate(context.Background(), nil, old, tc.new)
			if tc.wantField == "" {
				if len(errs) != 0 {
					t.Fatalf("expected no errors, got %v", errs)
				}
				return
			}
			if len(errs) != 1 || errs[0].Field != tc.wantField {
				t.Fatalf("expected one error on %s, got %v", tc.wantField, errs)
			}
			if !strings.Contains(errs[0].Detail, "never scales down") {
				t.Errorf("detail %q does not say the operator never scales down", errs[0].Detail)
			}
			if !strings.Contains(errs[0].Detail, tc.wantDetail) {
				t.Errorf("detail %q does not contain %q", errs[0].Detail, tc.wantDetail)
			}
		})
	}
}
