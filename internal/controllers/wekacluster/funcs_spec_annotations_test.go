package wekacluster

import (
	"context"
	"maps"
	"testing"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weka/weka-operator/internal/consts"
)

func TestHandleSpecUpdatesKeepsDrainMarker(t *testing.T) {
	for name, tc := range map[string]struct{ before, want map[string]string }{
		"drained by the node": {
			before: map[string]string{"old": "1", consts.AnnotationDrainingByNode: "true"},
			want:   map[string]string{"new": "1", consts.AnnotationDrainingByNode: "true"},
		},
		"not drained": {before: map[string]string{"old": "1"}, want: map[string]string{"new": "1"}},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := &weka.WekaCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default", UID: "uid", Annotations: map[string]string{"new": "1"}},
				Spec:       weka.WekaClusterSpec{Dynamic: &weka.WekaClusterTemplate{ClusterCapacity: "10TiB"}},
			}
			container := &weka.WekaContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "drive", Namespace: "default", Annotations: tc.before},
				Spec:       weka.WekaContainerSpec{Mode: weka.WekaContainerModeDrive},
			}
			r := newUpgradeLoop(t, cluster, []*weka.WekaContainer{container})
			if err := r.HandleSpecUpdates(context.Background()); err != nil {
				t.Fatal(err)
			}
			got := &weka.WekaContainer{}
			if err := r.getClient().Get(context.Background(), client.ObjectKeyFromObject(container), got); err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(got.Annotations, tc.want) {
				t.Errorf("annotations = %v, want %v", got.Annotations, tc.want)
			}
		})
	}
}
