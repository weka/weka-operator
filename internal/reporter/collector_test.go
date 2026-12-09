package reporter

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	pkgerrors "github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/weka/weka-operator/pkg/util"
)

const operatorNamespace = "weka-operator-system"

var (
	createdBy     = map[string]string{"app.kubernetes.io/created-by": "weka-operator"}
	managerLabels = map[string]string{"control-plane": "controller-manager"}
)

func deployment(name, namespace string, labels map[string]string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       types.UID(namespace + "/" + name),
			Labels:    labels,
		},
		Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: managerLabels}},
	}
}

func operatorDeployment() *appsv1.Deployment {
	return deployment("weka-operator-controller-manager", operatorNamespace, nil)
}

// pod builds a Pod with the given label sets; a non-empty replicaSet makes it
// controlled by that ReplicaSet, with the name's last segment as its
// pod-template-hash, as the Deployment controller names them.
func pod(name, namespace, replicaSet string, labelSets ...map[string]string) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      name,
		Namespace: namespace,
		UID:       types.UID(namespace + "/" + name),
		Labels:    map[string]string{},
	}}
	for _, labels := range labelSets {
		maps.Copy(p.Labels, labels)
	}
	if replicaSet != "" {
		p.Labels[appsv1.DefaultDeploymentUniqueLabelKey] = replicaSet[strings.LastIndex(replicaSet, "-")+1:]
		p.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: "apps/v1", Kind: "ReplicaSet", Name: replicaSet, UID: types.UID(replicaSet), Controller: ptr.To(true),
		}}
	}
	return p
}

func sortedNames(objs []client.Object) []string {
	names := []string{}
	for _, o := range objs {
		names = append(names, o.GetName())
	}
	slices.Sort(names)
	return names
}

func TestCollectDeployments(t *testing.T) {
	csi := deployment("cluster-dev-default-weka-csi-controller", operatorNamespace, createdBy)
	chartOperator := deployment("weka-operator-controller-manager", operatorNamespace, createdBy)

	tests := []struct {
		name        string
		operator    *appsv1.Deployment
		deployments []client.Object
		want        []string
	}{
		{
			name:        "operator Deployment without the created-by label is reported with the CSI controller",
			operator:    operatorDeployment(),
			deployments: []client.Object{csi, operatorDeployment()},
			want:        []string{"cluster-dev-default-weka-csi-controller", "weka-operator-controller-manager"},
		},
		{
			name:        "operator Deployment with the created-by label is reported once",
			operator:    chartOperator,
			deployments: []client.Object{csi, chartOperator},
			want:        []string{"cluster-dev-default-weka-csi-controller", "weka-operator-controller-manager"},
		},
		{
			name:        "without the operator Deployment only created-by Deployments are reported",
			operator:    nil,
			deployments: []client.Object{csi, operatorDeployment()},
			want:        []string{"cluster-dev-default-weka-csi-controller"},
		},
		{
			name:        "created-by Deployments in other namespaces are not reported",
			operator:    operatorDeployment(),
			deployments: []client.Object{deployment("csi-controller", "weka", createdBy), operatorDeployment()},
			want:        []string{"weka-operator-controller-manager"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(tt.deployments...).Build()

			objs, err := collectDeployments(context.Background(), c, operatorNamespace, tt.operator)
			if err != nil {
				t.Fatalf("collectDeployments: %v", err)
			}

			if got := sortedNames(objs); !slices.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCollectPods(t *testing.T) {
	managerRS := "weka-operator-controller-manager-7d9f8"
	wekaPod := pod("weka-drive", "weka", "", createdBy)

	tests := []struct {
		name     string
		operator *appsv1.Deployment
		pods     []client.Object
		want     []string
	}{
		{
			name:     "manager Pod without the created-by label is reported",
			operator: operatorDeployment(),
			pods:     []client.Object{wekaPod, pod("manager", operatorNamespace, managerRS, managerLabels)},
			want:     []string{"manager", "weka-drive"},
		},
		{
			name:     "manager Pod with the created-by label is reported once",
			operator: operatorDeployment(),
			pods:     []client.Object{wekaPod, pod("manager", operatorNamespace, managerRS, managerLabels, createdBy)},
			want:     []string{"manager", "weka-drive"},
		},
		{
			name:     "Pods of a previous ReplicaSet are reported during a rollout",
			operator: operatorDeployment(),
			pods: []client.Object{
				pod("manager-new", operatorNamespace, managerRS, managerLabels),
				pod("manager-old", operatorNamespace, "weka-operator-controller-manager-5c6b4", managerLabels),
			},
			want: []string{"manager-new", "manager-old"},
		},
		{
			name:     "another Deployment's Pod matching the selector is not reported",
			operator: operatorDeployment(),
			pods: []client.Object{
				pod("other-operator", operatorNamespace, "other-controller-manager-1a2b3", managerLabels),
				pod("bare", operatorNamespace, "", managerLabels),
			},
			want: []string{},
		},
		{
			name:     "same-named ReplicaSet in another namespace is not reported",
			operator: operatorDeployment(),
			pods:     []client.Object{pod("manager", "default", managerRS, managerLabels)},
			want:     []string{},
		},
		{
			name:     "without the Deployment only created-by Pods are reported",
			operator: nil,
			pods:     []client.Object{wekaPod, pod("manager", operatorNamespace, managerRS, managerLabels)},
			want:     []string{"weka-drive"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(tt.pods...).Build()

			objs, err := collectPods(context.Background(), c, tt.operator)
			if err != nil {
				t.Fatalf("collectPods: %v", err)
			}

			if got := sortedNames(objs); !slices.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMissingOperatorDeployment(t *testing.T) {
	notFound := apierrors.NewNotFound(schema.GroupResource{Group: "apps", Resource: "deployments"}, "weka-operator-controller-manager")

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"name not configured", &util.ConfigurationError{Message: "Operator deployment name is not set"}, true},
		{"Deployment not found", pkgerrors.Wrap(notFound, "failed to get operator deployment"), true},
		{"failed read", pkgerrors.Wrap(apierrors.NewTimeoutError("cache", 1), "failed to get operator deployment"), false},
		{"other error", fmt.Errorf("boom"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := missingOperatorDeployment(tt.err); got != tt.want {
				t.Errorf("missingOperatorDeployment(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
