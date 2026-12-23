package wekacluster

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
	"github.com/weka/go-steps-engine/lifecycle"
	"github.com/weka/go-weka-observability/instrumentation"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1/condition"
	k8sutil "github.com/weka/weka-operator/pkg/weka-k8s-api/util"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/cosi/clustersecret"
	"github.com/weka/weka-operator/internal/pkg/domain"
	"github.com/weka/weka-operator/internal/services"
	"github.com/weka/weka-operator/internal/services/discovery"
	"github.com/weka/weka-operator/internal/services/kubernetes"
	"github.com/weka/weka-operator/pkg/util"
)

const (
	// cosiOwnerLabel holds the UID of the WekaCluster that created a driver Deployment or default class,
	// so a cluster finds (and removes) only its own objects, also after a cosiGroup change.
	cosiOwnerLabel     = "weka.io/cosi-cluster-uid"
	cosiHashAnnotation = "weka.io/cosi-driver-hash"
	// set on a new cluster Secret until its password is set on the WEKA user
	cosiPasswordPendingAnnotation = "weka.io/cosi-password-pending"
	// created by the chart (templates/cosi) when cosi.installationEnabled
	cosiServiceAccount = "weka-cosi"
	cosiCrdsInstall    = "kubectl apply -k 'https://github.com/kubernetes-sigs/container-object-storage-interface//?ref=v0.3.0-rc1'"
)

var (
	cosiBucketClassGVK       = schema.GroupVersionKind{Group: "objectstorage.k8s.io", Version: "v1alpha2", Kind: "BucketClass"}
	cosiBucketAccessClassGVK = schema.GroupVersionKind{Group: "objectstorage.k8s.io", Version: "v1alpha2", Kind: "BucketAccessClass"}
	cosiBucketGVK            = schema.GroupVersionKind{Group: "objectstorage.k8s.io", Version: "v1alpha2", Kind: "Bucket"}
	invalidNameChars         = regexp.MustCompile(`[^a-z0-9-]+`)
)

func cosiGroup(cluster *weka.WekaCluster) string {
	if cluster.Spec.CosiConfig.CosiGroup != "" {
		return cluster.Spec.CosiConfig.CosiGroup
	}
	// The sidecar wants every label of the driver name to start with a letter (DNS-1035), and driver
	// names are at most 63 characters, so "<group>.cosi.weka.io" caps the group at 50.
	raw := cluster.Name + "." + cluster.Namespace
	labels := strings.Split(raw, ".")
	for i, l := range labels {
		if l[0] >= '0' && l[0] <= '9' {
			labels[i] = "w" + l
		}
	}
	group := strings.Join(labels, ".")
	if group != raw {
		// a hash of the raw name, so "1db" and "w1db" do not share a group
		group = strings.TrimRight(group[:min(len(group), 50-9)], ".-") + "-" + util.GetHash(raw, 8)
	}
	return truncateWithHash(group, 50)
}

// truncateWithHash returns s, or for s over limit characters its start with a hash of s, so two long
// names do not collide.
func truncateWithHash(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return strings.TrimRight(s[:limit-9], ".-") + "-" + util.GetHash(s, 8)
}

func cosiDriverName(group string) string { return group + ".cosi.weka.io" }

// cosiObjectName is prefix+group as a DNS label: invalid characters become '-', and a name over 63
// characters is cut with a hash suffix. A name changed by sanitizing also gets a hash of the raw
// name, so "x-y.z" and "x.y-z" do not collide.
func cosiObjectName(prefix, group string) string {
	raw := prefix + group
	name := strings.Trim(invalidNameChars.ReplaceAllString(strings.ToLower(raw), "-"), "-")
	if name == raw {
		return truncateWithHash(name, 63)
	}
	return strings.TrimRight(name[:min(len(name), 63-9)], "-") + "-" + util.GetHash(raw, 8)
}

func cosiDeploymentName(group string) string { return cosiObjectName("weka-cosi-", group) }

func cosiClassName(group string) string { return cosiObjectName("weka-", group) }

func cosiS3ServiceName(cluster *weka.WekaCluster) string {
	// Service names must start with a letter (DNS-1035), so the prefix comes first.
	return cosiObjectName("weka-s3-", cluster.Name)
}

func cosiS3Endpoint(cluster *weka.WekaCluster) string {
	return fmt.Sprintf("https://%s.%s.svc:%d", cosiS3ServiceName(cluster), cluster.Namespace, cluster.Status.Ports.LbPort)
}

// cosiSecretRefreshedData is the part of the cluster Secret that follows the cluster; username and
// password are written once, on creation.
func cosiSecretRefreshedData(cluster *weka.WekaCluster, endpoints []string) map[string][]byte {
	return map[string][]byte{
		clustersecret.Organization:       []byte(services.DefaultOrg),
		clustersecret.Endpoints:          []byte(strings.Join(endpoints, ",")),
		clustersecret.Scheme:             []byte("https"),
		clustersecret.S3Endpoint:         []byte(cosiS3Endpoint(cluster)),
		clustersecret.AllowInsecureHttps: []byte(strconv.FormatBool(!cluster.Spec.CosiConfig.EnforceTrustedHttps)),
	}
}

func newCosiDeployment(cluster *weka.WekaCluster, namespace string) (*appsv1.Deployment, error) {
	group := cosiGroup(cluster)
	name := cosiDeploymentName(group)
	podLabels := map[string]string{"app": name, "app.kubernetes.io/name": "weka-cosi"}
	labels := map[string]string{
		"app.kubernetes.io/name": "weka-cosi",
		domain.LabelCreatedBy:    domain.LabelCreatedByWeka,
		cosiOwnerLabel:           string(cluster.UID),
	}
	socketMount := []corev1.VolumeMount{{Name: "socket", MountPath: "/var/lib/cosi"}}
	containerSecurity := &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		ReadOnlyRootFilesystem:   ptr.To(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
	probe := func(path string) *corev1.Probe {
		return &corev1.Probe{
			ProbeHandler:  corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: path, Port: intstr.FromInt32(8081)}},
			PeriodSeconds: 10,
		}
	}
	resources := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
		Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
	}
	template := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: podLabels},
		Spec: corev1.PodSpec{
			ServiceAccountName: cosiServiceAccount,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   ptr.To(true),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Tolerations: kubernetes.EvictingTolerations(k8sutil.ExpandTolerations(nil, cluster.Spec.Tolerations, cluster.Spec.RawTolerations), false),
			Containers: []corev1.Container{
				{
					Name:  "weka-cosi",
					Image: config.Config.Cosi.Image,
					Args: []string{
						"--driver-name=" + cosiDriverName(group),
						"--default-secret=" + cluster.Namespace + "/" + cluster.GetCosiSecretName(),
					},
					// logs and traces as the node agent's: same deployment identifier, collector, version and
					// log settings as the operator
					Env: []corev1.EnvVar{
						{Name: "POD_NAMESPACE", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}},
						{Name: "POD_UID", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}},
						{Name: "OTEL_DEPLOYMENT_IDENTIFIER", Value: config.Config.Otel.DeploymentIdentifier},
						{Name: "OTEL_EXPORTER_OTLP_ENDPOINT", Value: config.Config.Otel.ExporterOtlpEndpoint},
						{Name: "VERSION", Value: config.Config.Version},
						{Name: "LOG_LEVEL", Value: os.Getenv("LOG_LEVEL")},
						{Name: "LOG_FORMAT", Value: os.Getenv("LOG_FORMAT")},
					},
					Resources:       resources,
					SecurityContext: containerSecurity,
					VolumeMounts:    socketMount,
				},
				{
					Name:            "objectstorage-sidecar",
					Image:           config.Config.Cosi.SidecarImage,
					Args:            []string{"--leader-elect", "--health-probe-bind-address=:8081"},
					Ports:           []corev1.ContainerPort{{Name: "healthz", ContainerPort: 8081, Protocol: corev1.ProtocolTCP}},
					LivenessProbe:   probe("/healthz"),
					ReadinessProbe:  probe("/readyz"),
					Resources:       resources,
					SecurityContext: containerSecurity,
					VolumeMounts:    socketMount,
				},
			},
			Volumes: []corev1.Volume{{Name: "socket", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
		},
	}
	// JSON sorts map keys, so the hash is stable for an unchanged template
	raw, err := json.Marshal(template)
	if err != nil {
		return nil, err
	}
	template.Annotations = map[string]string{cosiHashAnnotation: util.GetHash(string(raw), 16)}

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: podLabels},
			// Recreate: the new pod starts only after the old one has terminated, so one driver serves
			// the group and its in-process lock serializes grants (the sidecar's --leader-elect too)
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Template: template,
		},
	}, nil
}

// newCosiClasses returns the default BucketClass and BucketAccessClass. They name the cluster Secret
// explicitly: Buckets keep the class parameters, so they still reach this cluster if another
// cluster of the group takes over the driver and its default Secret.
func newCosiClasses(cluster *weka.WekaCluster) []*unstructured.Unstructured {
	group := cosiGroup(cluster)
	params := map[string]any{
		clustersecret.ParamSecretName:      cluster.GetCosiSecretName(),
		clustersecret.ParamSecretNamespace: cluster.Namespace,
	}
	newClass := func(gvk schema.GroupVersionKind, spec map[string]any) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
		u.SetGroupVersionKind(gvk)
		u.SetName(cosiClassName(group))
		u.SetLabels(map[string]string{domain.LabelCreatedBy: domain.LabelCreatedByWeka, cosiOwnerLabel: string(cluster.UID)})
		return u
	}
	return []*unstructured.Unstructured{
		newClass(cosiBucketClassGVK, map[string]any{
			"driverName":     cosiDriverName(group),
			"deletionPolicy": "Retain",
			"parameters":     params,
		}),
		newClass(cosiBucketAccessClassGVK, map[string]any{
			"driverName":         cosiDriverName(group),
			"authenticationType": "Key",
			"multiBucketAccess":  "MultipleBuckets",
			"parameters":         params,
		}),
	}
}

// Expand clusters join an existing WEKA system and skip its users and setup, so they skip COSI too.
func (r *wekaClusterReconcilerLoop) ShouldDeployCosi() bool {
	s, resolved, _ := services.TryGetSettings() //nolint:errcheck // unresolved: cosiEnabled keeps the Helm value
	return cosiEnabled(config.Config.Cosi.Enabled, s.Cosi.InstallationEnabled, resolved) && !r.cluster.IsExpand() &&
		meta.IsStatusConditionTrue(r.cluster.Status.Conditions, condition.CondS3ClusterCreated)
}

// cosiEnabled: Helm cosi.installationEnabled installs the driver's RBAC and images, so the configuration
// WekaPolicy can only turn COSI off (or on again). While the policy is unresolved the Helm value stays:
// turning COSI off on a guess would remove every driver.
func cosiEnabled(helm, policy, resolved bool) bool {
	return helm && (!resolved || policy)
}

// ShouldRemoveCosi is true once COSI is off for a cluster that had it: the condition marks clusters
// whose driver objects and WEKA user may exist.
func (r *wekaClusterReconcilerLoop) ShouldRemoveCosi() bool {
	return !r.ShouldDeployCosi() && r.hadCosi()
}

func (r *wekaClusterReconcilerLoop) hadCosi() bool {
	return meta.FindStatusCondition(r.cluster.Status.Conditions, condition.CondCosiDriverDeployed) != nil
}

// cosiCrdMissing: the RESTMapper knows no COSI CRDs (NoMatch), or still maps CRDs that were removed
// (it never drops a mapping), so the API server answers NotFound.
func cosiCrdMissing(err error) bool { return meta.IsNoMatchError(err) || apierrors.IsNotFound(err) }

// cosiCrdsInstalled lists both class kinds from the API server instead of asking the RESTMapper, which
// keeps the mapping of removed CRDs.
func (r *wekaClusterReconcilerLoop) cosiCrdsInstalled(ctx context.Context) (bool, error) {
	for _, gvk := range []schema.GroupVersionKind{cosiBucketClassGVK, cosiBucketAccessClassGVK} {
		classes := &unstructured.UnstructuredList{}
		classes.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		err := r.Manager.GetAPIReader().List(ctx, classes, client.Limit(1))
		if cosiCrdMissing(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	return true, nil
}

// cosiV1alpha1Only reports whether the cluster serves COSI v1alpha1 BucketClasses, which weka-cosi cannot
// use. Called only when v1alpha2 is missing; an error counts as no.
func (r *wekaClusterReconcilerLoop) cosiV1alpha1Only(ctx context.Context) bool {
	classes := &unstructured.UnstructuredList{}
	classes.SetGroupVersionKind(schema.GroupVersionKind{Group: cosiBucketClassGVK.Group, Version: "v1alpha1", Kind: "BucketClassList"})
	return r.Manager.GetAPIReader().List(ctx, classes, client.Limit(1)) == nil
}

func (r *wekaClusterReconcilerLoop) setCosiCondition(ctx context.Context, status metav1.ConditionStatus, reason, message string) error {
	if !meta.SetStatusCondition(&r.cluster.Status.Conditions, metav1.Condition{
		Type: condition.CondCosiDriverDeployed, Status: status, Reason: reason, Message: message,
	}) {
		return nil
	}
	return r.getClient().Status().Update(ctx, r.cluster)
}

// EnsureCosiDriver deploys weka-cosi for the cluster: WEKA user and cluster Secret, S3 Service, driver
// Deployment in the operator namespace and default classes. Needs the COSI CRDs; without them it only
// reports and retries.
func (r *wekaClusterReconcilerLoop) EnsureCosiDriver(ctx context.Context) error {
	logger := instrumentation.CurrentSpanLogger(ctx)

	installed, err := r.cosiCrdsInstalled(ctx)
	if err != nil {
		return err
	}
	if !installed {
		msg := fmt.Sprintf("COSI CRDs (objectstorage.k8s.io/v1alpha2) are not installed; install COSI with: %s", cosiCrdsInstall)
		if r.cosiV1alpha1Only(ctx) {
			msg = fmt.Sprintf("COSI v1alpha1 is installed, but weka-cosi supports only objectstorage.k8s.io/v1alpha2; v1alpha1 cannot be upgraded in place: remove the v1alpha1 COSI controller, CRDs and drivers, then install v1alpha2 with: %s", cosiCrdsInstall)
		}
		_ = r.RecordEventThrottled(corev1.EventTypeWarning, condition.ReasonCosiCrdsMissing, consts.ActionDeployCosi, msg, 10*time.Minute) //nolint:errcheck // event is best effort
		// the reason keeps telling RemoveCosiDriver whether anything may have been created
		reason := condition.ReasonCosiCrdsMissing
		if cond := meta.FindStatusCondition(r.cluster.Status.Conditions, condition.CondCosiDriverDeployed); cond != nil && cond.Reason != condition.ReasonCosiCrdsMissing {
			reason = condition.ReasonCosiCrdsRemoved
		}
		return r.setCosiCondition(ctx, metav1.ConditionFalse, reason, msg)
	}
	// set before anything is created, so cleanup (hadCosi, and not the CosiCrdsMissing shortcut) also
	// covers a first deployment that fails midway, and a group change that fails midway is cleaned up
	// even if the group is changed back (the old success message would match again)
	group := cosiGroup(r.cluster)
	if cond := meta.FindStatusCondition(r.cluster.Status.Conditions, condition.CondCosiDriverDeployed); cond == nil || cond.Reason == condition.ReasonCosiCrdsMissing ||
		cond.Status == metav1.ConditionTrue && !strings.HasPrefix(cond.Message, "driver "+cosiDriverName(group)+",") {
		err = r.setCosiCondition(ctx, metav1.ConditionFalse, condition.ReasonCosiDriverDeploying, "deploying the COSI driver")
		if err != nil {
			return err
		}
	}

	if err = r.ensureCosiCredentials(ctx); err != nil {
		return errors.Wrap(err, "COSI credentials")
	}
	if err = r.ensureCosiS3Service(ctx); err != nil {
		return errors.Wrap(err, "COSI S3 service")
	}
	namespace, err := util.GetPodNamespace()
	if err != nil {
		return err
	}
	owner, err := r.ensureCosiDeployment(ctx, namespace)
	if err != nil {
		return errors.Wrap(err, "COSI driver deployment")
	}
	msg := fmt.Sprintf("driver %s, Deployment %s/%s", cosiDriverName(group), namespace, cosiDeploymentName(group))
	keepClass := cosiClassName(group)
	if config.Config.Cosi.ClassCreationDisabled {
		// part of the message, so turning the flag on later removes the classes made before, also
		// by a cluster that made them while it ran the driver and no longer does
		msg += ", default classes disabled"
		keepClass = ""
	}
	switch {
	case owner != string(r.cluster.UID):
		msg += " (run by another cluster of the group)"
	case keepClass != "":
		if err := r.ensureCosiClasses(ctx); err != nil {
			return errors.Wrap(err, "COSI default classes")
		}
	}
	// a cosiGroup change leaves the old group's driver and classes behind; the condition names the
	// group last deployed, so the steady state lists nothing
	if cond := meta.FindStatusCondition(r.cluster.Status.Conditions, condition.CondCosiDriverDeployed); cond == nil || cond.Status != metav1.ConditionTrue || cond.Message != msg {
		if err := r.deleteCosiObjects(ctx, namespace, cosiDeploymentName(group), keepClass); err != nil {
			return err
		}
	}
	logger.Debug("COSI driver ensured", "group", group)
	return r.setCosiCondition(ctx, metav1.ConditionTrue, condition.ReasonCosiDriverDeployed, msg)
}

func (r *wekaClusterReconcilerLoop) ensureCosiCredentials(ctx context.Context) error {
	// all operational containers: only some serve management calls (the others answer NotLeader) and
	// the driver fails over through the whole list. Sorted, since a reordered list would rewrite the
	// Secret and make the driver log in again.
	n := len(r.containers)
	endpoints := discovery.GetClusterEndpoints(ctx, discovery.SelectOperationalContainers(r.containers, n, nil), n, r.cluster.Spec.CsiConfig)
	slices.Sort(endpoints)
	data := cosiSecretRefreshedData(r.cluster, endpoints)

	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: r.cluster.GetCosiSecretName(), Namespace: r.cluster.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.getClient(), secret, func() error {
		if err := r.cosiOwnedOrNew(secret); err != nil {
			return err
		}
		if secret.Data == nil {
			secret.Data = map[string][]byte{}
		}
		// the username is always the operator's own: the password sync below resets the password of
		// whatever user the Secret names, so a user taken from the Secret could be any WEKA account
		secret.Data[clustersecret.Username] = []byte(r.cluster.GetClusterCosiUsername())
		if secret.ResourceVersion == "" {
			secret.Data[clustersecret.Password] = []byte(util.GeneratePassword(32))
			metav1.SetMetaDataAnnotation(&secret.ObjectMeta, cosiPasswordPendingAnnotation, "true")
		}
		maps.Copy(secret.Data, data)
		return controllerutil.SetControllerReference(r.cluster, secret, r.getClient().Scheme())
	})
	if err != nil {
		return err
	}
	pending := secret.Annotations[cosiPasswordPendingAnnotation] == "true"

	// EnsureUser execs in a WEKA container, so only until the new password is set and the driver was first deployed
	if !pending && meta.IsStatusConditionTrue(r.cluster.Status.Conditions, condition.CondCosiDriverDeployed) {
		return nil
	}
	container := discovery.SelectActiveContainer(r.containers)
	if container == nil {
		return errors.New("no active container found")
	}
	wekaService := services.NewWekaService(r.ExecService, container)
	username, password := r.cluster.GetClusterCosiUsername(), string(secret.Data[clustersecret.Password])
	if password == "" {
		return fmt.Errorf("secret %s/%s has no password; delete it and the operator recreates it", r.cluster.Namespace, r.cluster.GetCosiSecretName())
	}
	if err := wekaService.EnsureUser(ctx, username, password, "tenantadmin"); err != nil {
		return err
	}
	if !pending {
		return nil
	}
	// a new Secret has a new password; a user left from an earlier deployment still has the old one.
	// The annotation goes only after it is set, so a failure is retried on the next run.
	if err := wekaService.SetUserPassword(ctx, username, password); err != nil {
		return err
	}
	delete(secret.Annotations, cosiPasswordPendingAnnotation)
	return r.getClient().Update(ctx, secret)
}

func (r *wekaClusterReconcilerLoop) ensureCosiS3Service(ctx context.Context) error {
	port := int32(r.cluster.Status.Ports.LbPort)
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: cosiS3ServiceName(r.cluster), Namespace: r.cluster.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.getClient(), svc, func() error {
		if err := r.cosiOwnedOrNew(svc); err != nil {
			return err
		}
		// S3 pods run on the host network, so their endpoints are node IPs, where the node's
		// envoy/forwarder serves the S3 client port (lbPort).
		svc.Spec.Selector = map[string]string{
			domain.WekaLabelMode:      weka.WekaContainerModeS3,
			domain.WekaLabelClusterId: string(r.cluster.UID),
		}
		svc.Spec.Ports = []corev1.ServicePort{{Name: "s3", Port: port, TargetPort: intstr.FromInt32(port), Protocol: corev1.ProtocolTCP}}
		return controllerutil.SetControllerReference(r.cluster, svc, r.getClient().Scheme())
	})
	return err
}

// ensureCosiDeployment creates or updates the group's driver Deployment and returns the UID of the
// cluster that owns it. Only the owner updates it; other clusters of the group leave it alone.
func (r *wekaClusterReconcilerLoop) ensureCosiDeployment(ctx context.Context, namespace string) (string, error) {
	desired, err := newCosiDeployment(r.cluster, namespace)
	if err != nil {
		return "", err
	}
	existing := &appsv1.Deployment{}
	err = r.getClient().Get(ctx, client.ObjectKeyFromObject(desired), existing)
	if err != nil && !apierrors.IsNotFound(err) {
		return "", err
	}
	found := err == nil
	if found {
		owner := existing.Labels[cosiOwnerLabel]
		if owner == "" {
			return "", fmt.Errorf("deployment %s/%s exists and is not managed by the operator", namespace, desired.Name)
		}
		if owner != string(r.cluster.UID) {
			alive, lerr := r.wekaClusterExists(ctx, owner)
			if lerr != nil || alive {
				return owner, lerr
			}
			// the owning cluster is gone without cleanup: take the group's driver over
		} else if existing.Spec.Template.Annotations[cosiHashAnnotation] == desired.Spec.Template.Annotations[cosiHashAnnotation] {
			return owner, nil
		}
	}

	// owned by the operator Deployment, like the CSI controller: a cluster in another namespace cannot own it
	operatorDeployment, err := util.GetOperatorDeployment(ctx, r.getClient())
	if err != nil {
		return "", errors.Wrap(err, "failed to get operator deployment")
	}
	if err := controllerutil.SetControllerReference(operatorDeployment, desired, r.getClient().Scheme()); err != nil {
		return "", err
	}
	if !found {
		return string(r.cluster.UID), r.getClient().Create(ctx, desired)
	}
	desired.ResourceVersion = existing.ResourceVersion
	return string(r.cluster.UID), r.getClient().Update(ctx, desired)
}

// ensureCosiClasses creates the default classes once: class specs are immutable. A class left by a
// deleted cluster of the group is deleted and created again for this cluster.
func (r *wekaClusterReconcilerLoop) ensureCosiClasses(ctx context.Context) error {
	for _, class := range newCosiClasses(r.cluster) {
		if err := r.getClient().Create(ctx, class.DeepCopy()); !apierrors.IsAlreadyExists(err) {
			if err != nil {
				return err
			}
			continue
		}
		existing := &unstructured.Unstructured{}
		existing.SetGroupVersionKind(class.GroupVersionKind())
		if err := r.getClient().Get(ctx, client.ObjectKeyFromObject(class), existing); err != nil {
			return err
		}
		// a class without the label was not created by the operator: leave it
		owner := existing.GetLabels()[cosiOwnerLabel]
		if owner == "" || owner == string(r.cluster.UID) {
			continue
		}
		alive, lerr := r.wekaClusterExists(ctx, owner)
		if lerr != nil {
			return lerr
		}
		if alive {
			continue
		}
		// another cluster may take it over too: the UID precondition keeps its replacement
		uid := existing.GetUID()
		if err := client.IgnoreNotFound(r.getClient().Delete(ctx, existing, client.Preconditions{UID: &uid})); err != nil {
			return err
		}
		if err := r.getClient().Create(ctx, class); err != nil {
			return err
		}
	}
	return nil
}

// deleteCosiObjects deletes the driver Deployments and default classes this cluster created, except
// keepDeployment and keepClass; empty names keep nothing. namespace is the operator namespace.
func (r *wekaClusterReconcilerLoop) deleteCosiObjects(ctx context.Context, namespace, keepDeployment, keepClass string) error {
	owned := client.MatchingLabels{cosiOwnerLabel: string(r.cluster.UID)}

	deployments := &appsv1.DeploymentList{}
	if err := r.getClient().List(ctx, deployments, client.InNamespace(namespace), owned); err != nil {
		return err
	}
	// the lists may be cached: the UID precondition keeps a replacement made by another cluster meanwhile
	for i := range deployments.Items {
		if deployments.Items[i].Name != keepDeployment {
			if err := client.IgnoreNotFound(r.getClient().Delete(ctx, &deployments.Items[i], client.Preconditions{UID: &deployments.Items[i].UID})); err != nil {
				return err
			}
		}
	}

	for _, gvk := range []schema.GroupVersionKind{cosiBucketClassGVK, cosiBucketAccessClassGVK} {
		classes := &unstructured.UnstructuredList{}
		classes.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		err := r.getClient().List(ctx, classes, owned)
		if cosiCrdMissing(err) {
			continue // CRDs removed: no classes left
		}
		if err != nil {
			return err
		}
		for i := range classes.Items {
			if classes.Items[i].GetName() != keepClass {
				uid := classes.Items[i].GetUID()
				if err := client.IgnoreNotFound(r.getClient().Delete(ctx, &classes.Items[i], client.Preconditions{UID: &uid})); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// RemoveCosiDriver removes what EnsureCosiDriver created: Deployment, default classes, WEKA user,
// cluster Secret and S3 Service. Buckets, their S3 users and application Secrets stay.
func (r *wekaClusterReconcilerLoop) RemoveCosiDriver(ctx context.Context) error {
	// CRDs missing from the start: nothing was created, so no WEKA call is needed (works on a degraded
	// cluster too). CRDs removed after a deployment started are CosiCrdsRemoved and take the full cleanup.
	if cond := meta.FindStatusCondition(r.cluster.Status.Conditions, condition.CondCosiDriverDeployed); cond != nil && cond.Reason == condition.ReasonCosiCrdsMissing {
		meta.RemoveStatusCondition(&r.cluster.Status.Conditions, condition.CondCosiDriverDeployed)
		return r.getClient().Status().Update(ctx, r.cluster)
	}
	namespace, err := util.GetPodNamespace()
	if err != nil {
		return err
	}
	if err := r.deleteCosiObjects(ctx, namespace, "", ""); err != nil {
		return err
	}
	// the Secret goes before the user: if COSI is enabled again before the user is deleted, the new
	// Secret re-creates the user or re-sets its password, as for any new Secret
	for _, obj := range []client.Object{
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: r.cluster.GetCosiSecretName(), Namespace: r.cluster.Namespace}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: cosiS3ServiceName(r.cluster), Namespace: r.cluster.Namespace}},
	} {
		if err := r.deleteCosiOwned(ctx, obj); err != nil {
			return err
		}
	}
	container := discovery.SelectActiveContainer(r.containers)
	if container == nil {
		return errors.New("no active container found")
	}
	if err := services.NewWekaService(r.ExecService, container).EnsureNoUser(ctx, r.cluster.GetClusterCosiUsername()); err != nil {
		return err
	}
	if meta.RemoveStatusCondition(&r.cluster.Status.Conditions, condition.CondCosiDriverDeployed) {
		return r.getClient().Status().Update(ctx, r.cluster)
	}
	return nil
}

// cosiBucketsInUse returns names of COSI Buckets provisioned on this cluster that a driver can still
// delete: the driver sets their bucket id to "<cluster GUID>/<name>". The cluster is not deleted while
// any exist: without its Secret, their deletion and their accesses' revoke could never finish. Counted:
// Buckets of the cluster's group's driver, and of another group's driver whose Deployment still runs
// (after a cosiGroup change, another cluster of the old group may serve them). Not counted: static
// Buckets (ids without a GUID), which the driver never deletes, and Buckets of a group without a
// driver, which waiting would never clear. namespace is the operator namespace. The list is paged and
// stops at the first page with a match, since the Bucket CRD has no field to select on.
func (r *wekaClusterReconcilerLoop) cosiBucketsInUse(ctx context.Context, namespace string) ([]string, error) {
	if r.cluster.Status.ClusterID == "" {
		return nil, nil
	}
	prefix := r.cluster.Status.ClusterID + "/"
	served := map[string]bool{cosiDriverName(cosiGroup(r.cluster)): true}
	isServed := func(driver string) (bool, error) {
		if ok, known := served[driver]; known {
			return ok, nil
		}
		group, ok := strings.CutSuffix(driver, ".cosi.weka.io")
		if ok {
			err := r.getClient().Get(ctx, client.ObjectKey{Namespace: namespace, Name: cosiDeploymentName(group)}, &appsv1.Deployment{})
			if err != nil && !apierrors.IsNotFound(err) {
				return false, err
			}
			ok = err == nil
		}
		served[driver] = ok
		return ok, nil
	}
	buckets := &unstructured.UnstructuredList{}
	buckets.SetGroupVersionKind(cosiBucketGVK.GroupVersion().WithKind("BucketList"))
	var names []string
	for {
		err := r.Manager.GetAPIReader().List(ctx, buckets, client.Limit(500), client.Continue(buckets.GetContinue()))
		if cosiCrdMissing(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		for i := range buckets.Items {
			id, _, _ := unstructured.NestedString(buckets.Items[i].Object, "status", "bucketID") //nolint:errcheck // missing: not provisioned yet
			if !strings.HasPrefix(id, prefix) {
				continue
			}
			driver, _, _ := unstructured.NestedString(buckets.Items[i].Object, "spec", "driverName") //nolint:errcheck // missing: not ours
			ok, err := isServed(driver)
			if err != nil {
				return nil, err
			}
			if ok {
				names = append(names, buckets.Items[i].GetName())
			}
		}
		if len(names) > 0 || buckets.GetContinue() == "" {
			return names, nil
		}
	}
}

// waitForCosiBuckets blocks cluster deletion while COSI Buckets are provisioned on the cluster, with
// the reason in an event and in the COSI condition: without the driver and the cluster's Secret, their
// deletion could never finish. It waits only while that cleanup can still work: COSI should run on the
// cluster (enabled, S3 up, not an expand cluster) and has run (the condition). Removal runs only when
// COSI should not run, so a half-done removal never leads here.
//
// Once it finds no Buckets, it records that in the condition (CosiBucketsGone) and never waits again:
// deletion goes on to pause and remove WEKA, and a Bucket provisioned after that could never be
// deleted, so waiting for it would never end; it is left behind, like one still provisioning when
// deletion starts. A cancelled deletion clears the mark: the normal reconcile resets the condition.
func (r *wekaClusterReconcilerLoop) waitForCosiBuckets(ctx context.Context) error {
	if !r.ShouldDeployCosi() || !r.hadCosi() {
		return nil
	}
	if cond := meta.FindStatusCondition(r.cluster.Status.Conditions, condition.CondCosiDriverDeployed); cond != nil && cond.Reason == condition.ReasonCosiBucketsGone {
		return nil
	}
	namespace, err := util.GetPodNamespace()
	if err != nil {
		return err
	}
	buckets, err := r.cosiBucketsInUse(ctx, namespace)
	if err != nil {
		return err
	}
	if len(buckets) == 0 {
		return r.setCosiCondition(ctx, metav1.ConditionFalse, condition.ReasonCosiBucketsGone, "no COSI Buckets left on the cluster; deletion goes on")
	}
	// Deletion skips EnsureCosiDriver, so keep up what the Buckets' cleanup needs here: the cluster
	// Secret as the normal reconcile does (re-created if deleted, endpoints refreshed, username and
	// password kept in sync with WEKA), the S3 Service, and the group's driver, which another cluster
	// that was deleted meanwhile may have run. A paused cluster has no WEKA to reach; the hint below
	// says how to recover.
	if !r.ClusterIsPaused() {
		if err := r.ensureCosiCredentials(ctx); err != nil {
			return err
		}
		// applications need the S3 endpoint to empty their buckets
		if svcErr := r.ensureCosiS3Service(ctx); svcErr != nil {
			return svcErr
		}
	}
	if _, dErr := r.ensureCosiDeployment(ctx, namespace); dErr != nil {
		return dErr
	}
	listed := strings.Join(buckets[:min(len(buckets), 5)], ", ")
	if len(buckets) > 5 {
		listed += ", ..."
	}
	hint := ""
	if r.ClusterIsPaused() {
		hint = "; the cluster is paused, so first set spec.overrides.cancelDeletion=true and paused=false, and remove cancelDeletion once the Buckets are gone"
	}
	bucketsErr := fmt.Errorf("cannot delete cluster while COSI Buckets are provisioned on it (%s): delete their BucketAccesses and BucketClaims; for a Bucket with deletionPolicy Retain, set it to Delete and delete the Bucket%s", listed, hint)
	_ = r.RecordEventThrottled(corev1.EventTypeWarning, condition.ReasonCosiBucketsInUse, consts.ActionDeleteCluster, bucketsErr.Error(), time.Minute) //nolint:errcheck // event is best effort
	// the condition keeps the reason visible on the cluster after the event expires
	if err := r.setCosiCondition(ctx, metav1.ConditionFalse, condition.ReasonCosiBucketsInUse, bucketsErr.Error()); err != nil {
		return err
	}
	return lifecycle.NewWaitErrorWithDuration(bucketsErr, time.Minute)
}

// cosiOwnedOrNew rejects an existing object with the name of a COSI object that this cluster does
// not control: it was not created by the operator and is not taken over.
func (r *wekaClusterReconcilerLoop) cosiOwnedOrNew(obj client.Object) error {
	if obj.GetResourceVersion() == "" || metav1.IsControlledBy(obj, r.cluster) {
		return nil
	}
	return fmt.Errorf("%s/%s exists and is not managed by the operator", obj.GetNamespace(), obj.GetName())
}

// deleteCosiOwned deletes obj only if this cluster controls it; the UID precondition keeps a
// replacement created meanwhile.
func (r *wekaClusterReconcilerLoop) deleteCosiOwned(ctx context.Context, obj client.Object) error {
	if err := r.getClient().Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(obj, r.cluster) {
		return nil
	}
	uid := obj.GetUID()
	return client.IgnoreNotFound(r.getClient().Delete(ctx, obj, client.Preconditions{UID: &uid}))
}

// wekaClusterExists reports whether a WekaCluster with this UID exists in any namespace.
func (r *wekaClusterReconcilerLoop) wekaClusterExists(ctx context.Context, uid string) (bool, error) {
	clusters := &weka.WekaClusterList{}
	if err := r.getClient().List(ctx, clusters); err != nil {
		return false, err
	}
	return slices.ContainsFunc(clusters.Items, func(c weka.WekaCluster) bool { return string(c.UID) == uid }), nil
}
