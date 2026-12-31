package node_agent

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/services"
	"github.com/weka/weka-operator/internal/services/discovery"
)

func testOperatorDeployment() *appsv1.Deployment {
	return &appsv1.Deployment{
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			ImagePullSecrets: []corev1.LocalObjectReference{{Name: "quay-secret"}},
		}}},
	}
}

// defaultSettings returns the defaults with the persistence path EnsureNodeAgentDaemonSet resolves on generic nodes.
func defaultSettings() *services.NodeAgentSettings {
	settings := services.DefaultConfigurationSettings().NodeAgent
	settings.PersistencePath = "/opt/k8s-weka"
	return &settings
}

func useDaemonSetConfig(t *testing.T) {
	t.Helper()
	saved := config.Config
	t.Cleanup(func() { config.Config = saved })
	config.Config.NodeAgentDaemonSetName = "weka-operator-node-agent"
	config.Config.OperatorImage = "quay.io/weka.io/weka-operator:v1"
	config.Config.MaintenanceSaName = "weka-operator-maintenance"
	config.Config.Metrics.NodeAgentSecretName = "weka-node-agent-secret"
}

func TestNewNodeAgentDaemonSetDefaults(t *testing.T) {
	useDaemonSetConfig(t)
	ds := NewNodeAgentDaemonSet(defaultSettings(), testOperatorDeployment())

	if ds.Name != "weka-operator-node-agent" || ds.Spec.Selector.MatchLabels["control-plane"] != "weka-node-agent" {
		t.Errorf("unexpected identity: name=%s selector=%v", ds.Name, ds.Spec.Selector.MatchLabels)
	}
	for k, v := range ds.Spec.Selector.MatchLabels {
		if ds.Spec.Template.Labels[k] != v {
			t.Errorf("selector label %s=%s missing from pod labels", k, v)
		}
	}
	if ds.Spec.Template.Labels["app"] != "weka-node-agent" {
		t.Errorf("podmonitor label app missing: %v", ds.Spec.Template.Labels)
	}

	pod := ds.Spec.Template.Spec
	c := pod.Containers[0]
	if c.Name != "node-agent" || c.Image != "quay.io/weka.io/weka-operator:v1" {
		t.Errorf("unexpected container: %s %s", c.Name, c.Image)
	}
	if c.ImagePullPolicy != corev1.PullIfNotPresent {
		t.Errorf("imagePullPolicy = %s", c.ImagePullPolicy)
	}
	if got := ds.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable; got.String() != "100%" {
		t.Errorf("maxUnavailable = %s", got.String())
	}
	if len(pod.Tolerations) != 1 || pod.Tolerations[0].Operator != corev1.TolerationOpExists {
		t.Errorf("tolerations = %+v", pod.Tolerations)
	}
	if pod.Affinity.NodeAffinity == nil {
		t.Error("default node affinity missing")
	}
	if len(pod.ImagePullSecrets) != 1 || pod.ImagePullSecrets[0].Name != "quay-secret" {
		t.Errorf("imagePullSecrets = %+v", pod.ImagePullSecrets)
	}
	if got := pod.Volumes[2].HostPath.Path; got != "/opt/k8s-weka/shared" {
		t.Errorf("persistence path = %s", got)
	}
	if len(pod.Volumes) != 5 {
		t.Errorf("device-plugins volume present while disabled: %d volumes", len(pod.Volumes))
	}
}

func TestNewNodeAgentDaemonSetPodSecurityContext(t *testing.T) {
	useDaemonSetConfig(t)
	t.Setenv("WEKA_POD_SECURITY_CONTEXT", `{"appArmorProfile":{"type":"Unconfined"}}`)
	sc := NewNodeAgentDaemonSet(defaultSettings(), testOperatorDeployment()).Spec.Template.Spec.SecurityContext

	if sc.AppArmorProfile == nil || sc.AppArmorProfile.Type != corev1.AppArmorProfileTypeUnconfined {
		t.Errorf("appArmorProfile = %+v, want Unconfined", sc.AppArmorProfile)
	}
	if sc.RunAsNonRoot == nil || *sc.RunAsNonRoot {
		t.Errorf("runAsNonRoot = %v, want false", sc.RunAsNonRoot)
	}
}

func TestNewNodeAgentDaemonSetDevicePlugin(t *testing.T) {
	useDaemonSetConfig(t)
	settings := defaultSettings()
	settings.DevicePluginEnabled = true
	settings.KubeletPath = "/data/kubelet"
	pod := NewNodeAgentDaemonSet(settings, testOperatorDeployment()).Spec.Template.Spec

	last := pod.Volumes[len(pod.Volumes)-1]
	if last.Name != "device-plugins" || last.HostPath.Path != "/data/kubelet/device-plugins" {
		t.Errorf("device-plugins volume = %+v", last)
	}
}

func TestDaemonSetHashIgnoresMetadataAndTracksSpec(t *testing.T) {
	useDaemonSetConfig(t)
	settings := defaultSettings()
	base := NewNodeAgentDaemonSet(settings, testOperatorDeployment())
	baseHash, err := daemonSetHash(base)
	if err != nil {
		t.Fatal(err)
	}

	maxUnavailable := intstr.FromInt32(1)
	strategyOnly := *settings
	strategyOnly.UpdateStrategy = appsv1.DaemonSetUpdateStrategy{
		Type:          appsv1.RollingUpdateDaemonSetStrategyType,
		RollingUpdate: &appsv1.RollingUpdateDaemonSet{MaxUnavailable: &maxUnavailable},
	}
	changed := NewNodeAgentDaemonSet(&strategyOnly, testOperatorDeployment())
	changedHash, err := daemonSetHash(changed)
	if err != nil {
		t.Fatal(err)
	}
	if changedHash == baseHash {
		t.Error("updateStrategy change did not alter the hash")
	}
	if !equalPodTemplates(base.Spec.Template, changed.Spec.Template) {
		t.Error("updateStrategy change altered the pod template, which would restart pods")
	}

	base.Labels["extra"] = "x"
	if sameHash, _ := daemonSetHash(base); sameHash != baseHash {
		t.Error("metadata change altered the hash")
	}
}

func equalPodTemplates(a, b corev1.PodTemplateSpec) bool {
	aj, _ := daemonSetHash(&appsv1.DaemonSet{Spec: appsv1.DaemonSetSpec{Template: a}})
	bj, _ := daemonSetHash(&appsv1.DaemonSet{Spec: appsv1.DaemonSetSpec{Template: b}})
	return aj == bj
}

func TestKeepUnownedMetadata(t *testing.T) {
	existing := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{
		Labels:      map[string]string{"foreign": "label", "app": "old"},
		Annotations: map[string]string{"foreign": "annotation", daemonSetHashAnnotation: "old"},
	}}
	existing.Spec.Template.Annotations = map[string]string{"kubectl.kubernetes.io/restartedAt": "now", "prometheus.io/port": "1"}
	existing.Spec.Template.Labels = map[string]string{"foreign": "template-label", "app": "old"}

	target := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{
		Labels:      map[string]string{"app": "new"},
		Annotations: map[string]string{daemonSetHashAnnotation: "new"},
	}}
	target.Spec.Template.Annotations = map[string]string{"prometheus.io/port": "2"}
	target.Spec.Template.Labels = map[string]string{"app": "weka-node-agent"}

	keepUnownedMetadata(existing, target)

	if target.Labels["foreign"] != "label" || target.Labels["app"] != "new" {
		t.Errorf("labels = %v", target.Labels)
	}
	if target.Annotations["foreign"] != "annotation" || target.Annotations[daemonSetHashAnnotation] != "new" {
		t.Errorf("annotations = %v", target.Annotations)
	}
	want := map[string]string{"kubectl.kubernetes.io/restartedAt": "now", "prometheus.io/port": "2"}
	if !reflect.DeepEqual(target.Spec.Template.Annotations, want) {
		t.Errorf("template annotations = %v, want %v", target.Spec.Template.Annotations, want)
	}
	wantLabels := map[string]string{"foreign": "template-label", "app": "weka-node-agent"}
	if !reflect.DeepEqual(target.Spec.Template.Labels, wantLabels) {
		t.Errorf("template labels = %v, want %v", target.Spec.Template.Labels, wantLabels)
	}
}

const testBootID = "boot-1"

// discoveredNode returns a node discovery has annotated with os, current for the node's boot and schema.
func discoveredNode(os string) corev1.Node {
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: os, Labels: map[string]string{"kubernetes.io/os": "linux", "kubernetes.io/arch": "amd64"}, Annotations: map[string]string{
			discovery.DiscoveryAnnotation: fmt.Sprintf(`{"os":%q,"boot_id":%q,"schema":%d}`, os, testBootID, discovery.DiscoveryTargetSchema),
		}},
		Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{BootID: testBootID}},
	}
}

func TestPersistenceBasesForNodes(t *testing.T) {
	stale := discoveredNode("ubuntu")
	stale.Status.NodeInfo.BootID = "boot-2"
	tainted := discoveredNode("ubuntu")
	tainted.Spec.Taints = []corev1.Taint{{Key: "dedicated", Value: "gpu", Effect: corev1.TaintEffectNoSchedule}}
	windows := discoveredNode("ubuntu")
	windows.Labels["kubernetes.io/os"] = "windows"
	linuxOnly := &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
			MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "kubernetes.io/os", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"windows"}}},
		}}},
	}}
	tests := []struct {
		name        string
		nodes       []corev1.Node
		affinity    *corev1.Affinity
		tolerations []corev1.Toleration
		want        []string
	}{
		{"all RHCOS", []corev1.Node{discoveredNode("rhcos"), discoveredNode("rhcos")}, nil, nil, []string{"/root/k8s-weka"}},
		{"all COS", []corev1.Node{discoveredNode("cos")}, nil, nil, []string{"/mnt/stateful_partition/k8s-weka"}},
		{"generic", []corev1.Node{discoveredNode("ubuntu"), discoveredNode("rhel")}, nil, nil, []string{"/opt/k8s-weka"}},
		{"none discovered", []corev1.Node{{}}, nil, nil, []string{}},
		{"mixed, sorted", []corev1.Node{discoveredNode("ubuntu"), discoveredNode("rhcos")}, nil, nil, []string{"/opt/k8s-weka", "/root/k8s-weka"}},
		{"stale discovery is skipped", []corev1.Node{discoveredNode("rhcos"), stale}, nil, nil, []string{"/root/k8s-weka"}},
		{"untolerated taint is skipped", []corev1.Node{discoveredNode("rhcos"), tainted}, nil, nil, []string{"/root/k8s-weka"}},
		{"tolerated taint counts", []corev1.Node{discoveredNode("rhcos"), tainted}, nil, []corev1.Toleration{{Operator: corev1.TolerationOpExists}}, []string{"/opt/k8s-weka", "/root/k8s-weka"}},
		{"node outside required affinity is skipped", []corev1.Node{discoveredNode("rhcos"), windows}, linuxOnly, nil, []string{"/root/k8s-weka"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := persistenceBasesForNodes(tt.nodes, tt.affinity, tt.tolerations); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("persistenceBasesForNodes = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDerivePersistencePathKeepsCurrentWhenAmbiguous(t *testing.T) {
	useDaemonSetConfig(t)
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	rhcos, ubuntu := discoveredNode("rhcos"), discoveredNode("ubuntu")
	ubuntu.Name = "ubuntu-1"
	settings := defaultSettings()
	settings.PersistencePath = ""
	withDaemonSet := func(path string) client.Object {
		ds := NewNodeAgentDaemonSet(&services.NodeAgentSettings{PersistencePath: path}, testOperatorDeployment())
		ds.Namespace = "weka-operator-system"
		return ds
	}
	tests := []struct {
		name string
		objs []client.Object
		want string
	}{
		{"unambiguous nodes win over the current path", []client.Object{&rhcos, withDaemonSet("/opt/k8s-weka")}, "/root/k8s-weka"},
		{"mixed nodes keep the current path", []client.Object{&rhcos, &ubuntu, withDaemonSet("/root/k8s-weka")}, "/root/k8s-weka"},
		{"nothing discovered keeps the current path", []client.Object{withDaemonSet("/root/k8s-weka")}, "/root/k8s-weka"},
		{"mixed without a daemonset falls back to the generic base", []client.Object{&rhcos, &ubuntu}, "/opt/k8s-weka"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.objs...).Build()
			got, err := derivePersistencePath(context.Background(), c, settings, "weka-operator-system")
			if err != nil || got != tt.want {
				t.Errorf("derivePersistencePath = (%q, %v), want %q", got, err, tt.want)
			}
		})
	}
}
