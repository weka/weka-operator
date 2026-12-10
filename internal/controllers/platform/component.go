// Package platform applies the manifests of platform components (RBAC, SCCs) that the operator manages from the operator settings.
package platform

import (
	"context"
	"embed"
	"fmt"
	"io/fs"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weka/weka-operator/internal/services"
)

const (
	LabelManagedBy = "app.kubernetes.io/managed-by"
	LabelComponent = "weka.io/component"
	ManagedByValue = "weka-operator"
)

// Component is a folder of manifest templates applied together.
type Component struct {
	Name string
	// Manifests holds the component's *.yaml templates at its root.
	Manifests fs.FS
	Enabled   func(services.ConfigurationSettings) bool
	DependsOn []string
	// InUse, when set, reports whether workloads still depend on the component's objects; a disabled component is
	// only pruned once it reports false, so those workloads never run without their RBAC.
	InUse func(ctx context.Context, c client.Reader, namespace string) (bool, error)
}

//go:embed manifests/csi-base/*.yaml
var csiBaseFS embed.FS

func mustSub(fsys fs.FS, dir string) fs.FS {
	sub, err := fs.Sub(fsys, dir)
	if err != nil {
		panic(fmt.Sprintf("platform manifests %q: %v", dir, err))
	}
	return sub
}

// Components returns the registry in registration order.
func Components() []Component {
	return []Component{
		{
			Name:      "csi-base",
			Manifests: mustSub(csiBaseFS, "manifests/csi-base"),
			Enabled:   func(s services.ConfigurationSettings) bool { return s.Csi.InstallationEnabled },
			InUse:     csiWorkloadsExist,
		},
	}
}

// csiLabel is set on every CSI controller Deployment and node DaemonSet (operations/csi.GetCsiLabels).
const csiLabel = "weka.io/csi-driver-name"

func csiWorkloadsExist(ctx context.Context, c client.Reader, namespace string) (bool, error) {
	deployments := &appsv1.DeploymentList{}
	if err := c.List(ctx, deployments, client.InNamespace(namespace), client.HasLabels{csiLabel}, client.Limit(1)); err != nil {
		return false, fmt.Errorf("list csi deployments: %w", err)
	}
	if len(deployments.Items) > 0 {
		return true, nil
	}
	daemonSets := &appsv1.DaemonSetList{}
	if err := c.List(ctx, daemonSets, client.InNamespace(namespace), client.HasLabels{csiLabel}, client.Limit(1)); err != nil {
		return false, fmt.Errorf("list csi daemonsets: %w", err)
	}
	return len(daemonSets.Items) > 0, nil
}

// sortComponents orders components so each follows its dependencies.
func sortComponents(components []Component) ([]Component, error) {
	byName := make(map[string]Component, len(components))
	for _, c := range components {
		byName[c.Name] = c
	}
	var ordered []Component
	state := map[string]int{}
	var visit func(name string) error
	visit = func(name string) error {
		c, ok := byName[name]
		if !ok {
			return fmt.Errorf("unknown component %q in DependsOn", name)
		}
		switch state[name] {
		case 1:
			return fmt.Errorf("dependency cycle at component %q", name)
		case 2:
			return nil
		}
		state[name] = 1
		for _, dep := range c.DependsOn {
			if err := visit(dep); err != nil {
				return err
			}
		}
		state[name] = 2
		ordered = append(ordered, c)
		return nil
	}
	for _, c := range components {
		if err := visit(c.Name); err != nil {
			return nil, err
		}
	}
	return ordered, nil
}
