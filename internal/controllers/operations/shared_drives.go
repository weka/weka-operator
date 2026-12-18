package operations

import (
	"context"
	"fmt"
	"slices"

	"github.com/pkg/errors"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/pkg/domain"
)

// clearSharedDrivesFromNode empties the node's weka.io/weka-shared-drives annotation, then always
// rewrites the shared-drive capacity extended resources so a status write that failed on a prior call
// is retried. The allocator reads the annotation, so no drive of the node is carved into any more.
func clearSharedDrivesFromNode(ctx context.Context, c client.Client, nodeName string) error {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		node := &corev1.Node{}
		if err := c.Get(ctx, types.NamespacedName{Name: nodeName}, node); err != nil {
			return err
		}

		drives, _, err := domain.ReadNodeSharedDrives(node)
		if err != nil {
			return err
		}
		if len(drives) == 0 {
			return nil
		}
		node.Annotations[consts.AnnotationSharedDrives] = "[]"
		return c.Update(ctx, node)
	})
	if err != nil {
		return fmt.Errorf("error updating node annotations: %w", err)
	}

	// Always runs, whether or not this call itself changed the annotation: a prior call's status
	// write can fail after its own annotation update succeeded, leaving the capacity resources stale.
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		node := &corev1.Node{}
		if getErr := c.Get(ctx, types.NamespacedName{Name: nodeName}, node); getErr != nil {
			return getErr
		}
		if capErr := setSharedDriveCapacity(node); capErr != nil {
			return capErr
		}
		return c.Status().Update(ctx, node)
	})
	if err != nil {
		return fmt.Errorf("error updating node status: %w", err)
	}

	return nil
}

// nodeSharedDrives reads the node's weka.io/weka-shared-drives annotation.
func nodeSharedDrives(ctx context.Context, c client.Client, nodeName weka.NodeName) ([]domain.SharedDriveInfo, error) {
	node := &corev1.Node{}
	if err := c.Get(ctx, client.ObjectKey{Name: string(nodeName)}, node); err != nil {
		return nil, errors.Wrapf(err, "failed to get node %s", nodeName)
	}
	drives, _, err := domain.ReadNodeSharedDrives(node)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to read %s on node %s", consts.AnnotationSharedDrives, nodeName)
	}
	return drives, nil
}

// serialsMissingFromSharedDrives reports which of serials the node's shared-drives annotation does
// not yet list with a physical UUID.
func serialsMissingFromSharedDrives(ctx context.Context, c client.Client, nodeName weka.NodeName, serials []string) ([]string, error) {
	shared, err := nodeSharedDrives(ctx, c, nodeName)
	if err != nil {
		return nil, err
	}
	signed := signedSerials(shared)
	var missing []string
	for _, serial := range serials {
		if !slices.Contains(signed, serial) {
			missing = append(missing, serial)
		}
	}
	return missing, nil
}

// signedSerials returns the serials of the drives listed with a physical UUID.
func signedSerials(drives []domain.SharedDriveInfo) []string {
	var serials []string
	for _, d := range drives {
		if d.PhysicalUUID != "" {
			serials = append(serials, d.Serial)
		}
	}
	return serials
}
