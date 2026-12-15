package wekacontainer

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/weka/go-steps-engine/lifecycle"
	"github.com/weka/go-weka-observability/instrumentation"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/controllers/operations"
	"github.com/weka/weka-operator/internal/controllers/resources"
	"github.com/weka/weka-operator/internal/pkg/domain"
)

// GetFeatureFlags returns feature flags for the container's image.
// Uses the high-level accessor which handles cache and fetching automatically.
// Returns WaitError if ad-hoc container is still running (caller should retry).
func (r *containerReconcilerLoop) GetFeatureFlags(ctx context.Context) (*domain.FeatureFlags, error) {
	return operations.GetFeatureFlagsForContainer(
		ctx,
		r.Manager,
		r.RestClient,
		r.container,
	)
}

// ssdProxyUsesVidLabel reports whether the node's ssdproxy runs v2, which decides whether the
// allocator fills in the VID or leaves it for the proxy to return. It waits while this container's
// target image and the proxy disagree: v1 and v2 do not mix on one node in either direction. The
// container side reads spec.image: migrate-to-ssdproxy-v2 activates a drive-less container on its
// new image, which must get allocations before it is READY.
func (r *containerReconcilerLoop) ssdProxyUsesVidLabel(ctx context.Context) (bool, error) {
	proxy, err := r.findSSDProxyOnNode(ctx)
	if err != nil {
		return false, err
	}
	proxyV2, err := operations.ProxyRunsSsdProxyV2(ctx, r.Manager, proxy)
	if err != nil {
		return false, err
	}
	containerV2, err := operations.ImageHasSsdProxyV2(ctx, r.Manager, operations.ContainerAdhocParams(r.container.Spec.Image, r.container))
	if err != nil {
		return false, err
	}
	if containerV2 != proxyV2 {
		have, want := domain.SsdProxyVersion(proxyV2), domain.SsdProxyVersion(containerV2)
		_ = r.RecordEventThrottled(v1.EventTypeWarning, "SsdProxyVersionMismatch", consts.ActionAllocateResources, fmt.Sprintf( //nolint:errcheck // best-effort event
			"node %s: ssdproxy %s runs %s (image %s) but this container's image %s needs %s; move the container to a node on %s or migrate the node with migrate-to-ssdproxy-v2",
			r.container.GetNodeAffinity(), proxy.Name, have, proxy.Status.LastAppliedImage, r.container.Spec.Image, want, want), 5*time.Minute)
		return false, lifecycle.NewWaitErrorWithDuration(fmt.Errorf(
			"ssdproxy %s runs %s but this container's image needs %s; not allocating virtual drives until they match",
			proxy.Name, have, want), 30*time.Second)
	}
	return proxyV2, nil
}

// ensureSsdProxyVersionLabel copies this proxy's ssdproxy version to its node, for the drive pod
// affinity set by requireSsdProxyVersion. Before the first run it reads spec.image, which the pod
// starts with.
func (r *containerReconcilerLoop) ensureSsdProxyVersionLabel(ctx context.Context) error {
	image := r.container.Status.LastAppliedImage
	if image == "" {
		image = r.container.Spec.Image
	}
	v2, err := operations.ImageHasSsdProxyV2(ctx, r.Manager, operations.ContainerAdhocParams(image, r.container))
	if err != nil {
		return err
	}
	return r.setSsdProxyVersionLabel(ctx, domain.SsdProxyVersionLabelValue(v2))
}

// setSsdProxyVersionLabel sets the node's WekaLabelSsdProxyVersion to value, or removes it when value is empty.
func (r *containerReconcilerLoop) setSsdProxyVersionLabel(ctx context.Context, value string) error {
	if r.node.Labels[domain.WekaLabelSsdProxyVersion] == value {
		return nil
	}
	patch := client.MergeFrom(r.node.DeepCopy())
	if value == "" {
		delete(r.node.Labels, domain.WekaLabelSsdProxyVersion)
	} else {
		if r.node.Labels == nil {
			r.node.Labels = map[string]string{}
		}
		r.node.Labels[domain.WekaLabelSsdProxyVersion] = value
	}
	return client.IgnoreNotFound(r.Patch(ctx, r.node, patch))
}

// requireSsdProxyVersion keeps an unbound drive-sharing drive pod off nodes whose ssdproxy runs the
// other version, where the allocator would refuse it forever. The label is a scheduling hint only.
// It reads spec.image, as ssdProxyUsesVidLabel does. Only a pending flags fetch delays the pod; any
// other error skips the hint and leaves the check to the allocator.
func (r *containerReconcilerLoop) requireSsdProxyVersion(ctx context.Context, pod *v1.Pod) error {
	c := r.container
	if c.GetNodeAffinity() != "" || !c.IsDriveContainer() || !c.UsesDriveSharing() {
		return nil
	}
	params := operations.ContainerAdhocParams(c.Spec.Image, c)
	params.NodeSelector = c.Spec.NodeSelector
	v2, err := operations.ImageHasSsdProxyV2(ctx, r.Manager, params)
	var wait *lifecycle.WaitError
	if errors.As(err, &wait) {
		return err
	}
	if err != nil {
		instrumentation.CurrentSpanLogger(ctx).Info("Skipping the ssdproxy version placement hint", "error", err)
		return nil
	}
	resources.RequireSsdProxyVersion(pod.Spec.Affinity, v2)
	return nil
}
