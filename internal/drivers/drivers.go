package drivers

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/pkg/errors"
	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/pkg/domain"
	"github.com/weka/weka-operator/internal/services/discovery"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var (
	ubuntuRe = regexp.MustCompile(`(?i)ubuntu\s+(\d+)\.(\d+)`)
	rhelRe   = regexp.MustCompile(`(?i)(?:rhel|red\s+hat\s+enterprise\s+linux)\s*(\d+)`)
	rockyRe  = regexp.MustCompile(`(?i)rocky(?:\s+linux)?\s*(\d+)`)
	nixosRe  = regexp.MustCompile(`(?i)nixos\s+(\d+)\.(\d+)`)
)

// NormalizeOSImageName converts OS image names into short, DNS-1123 compliant canonical IDs.
// Examples:
//
//	"Ubuntu 22.04.5 LTS"                  -> "ubuntu-22-04"
//	"Ubuntu 24.04.3 LTS"                  -> "ubuntu-24"
//	"RHEL 9.4"                            -> "rhel09"
//	"Red Hat Enterprise Linux 9.7 (Plow)" -> "rhel09"
//	"Red Hat Enterprise Linux CoreOS 9.8.20261123-0 (Plow)" -> "rhcos-9-8"
//	"Rocky Linux 8.10"                    -> "rocky08"
//	"NixOS 26.05 (Yarara)"                -> "nixos-26-05"
func NormalizeOSImageName(input string) string {
	s := strings.TrimSpace(input)

	// Ubuntu
	if m := ubuntuRe.FindStringSubmatch(s); m != nil {
		major := m[1]
		minor := m[2]

		// Special rule: 24.04 → ubuntu-24
		if major == "24" && minor == "04" {
			return "ubuntu-24"
		}

		return fmt.Sprintf("ubuntu-%s-%s", major, minor)
	}

	// RHCOS is checked before RHEL: its osImage also starts with "Red Hat Enterprise Linux".
	if v := RhcosVersion(s); v != "" {
		if major, rest, ok := strings.Cut(v, "."); ok {
			minor, _, _ := strings.Cut(rest, ".")
			return fmt.Sprintf("rhcos-%s-%s", major, minor)
		}
	}

	// RHEL
	if m := rhelRe.FindStringSubmatch(s); m != nil {
		return fmt.Sprintf("rhel%02s", m[1])
	}

	// Rocky
	if m := rockyRe.FindStringSubmatch(s); m != nil {
		return fmt.Sprintf("rocky%02s", m[1])
	}

	// NixOS
	if m := nixosRe.FindStringSubmatch(s); m != nil {
		return fmt.Sprintf("nixos-%s-%s", m[1], m[2])
	}

	return "unknown-os"
}

// GetBuilderImageForNode picks the drivers-builder/loader image for node. For NixOS, the image
// is selected by the node's discovered os string ("nixos-gcc<major>"), since a driver built with
// the wrong gcc major won't load against the host kernel; discovery must have already classified
// the node, and there is no generic NixOS fallback image to fall back to.
func GetBuilderImageForNode(node *v1.Node) (string, error) {
	osImage := node.Status.NodeInfo.OSImage
	switch {
	case strings.Contains(osImage, "Ubuntu 24.04"):
		return config.Config.BuilderImages.Ubuntu24, nil
	case strings.HasPrefix(strings.ToLower(osImage), "nixos"):
		info, ok := discovery.NodeInfoFromAnnotation(node)
		if !ok || !info.IsNixos() {
			return "", fmt.Errorf("node %s is NixOS but discovery has not classified it yet", node.Name)
		}
		image, ok := config.Config.BuilderImages.Nixos[info.Os]
		if !ok {
			return "", fmt.Errorf("no NixOS builder image for %s on node %s (kernel: %s); set builderImages.nixos.%s",
				info.Os, node.Name, info.ProcVersion, strings.TrimPrefix(info.Os, "nixos-"))
		}
		return image, nil
	default:
		return config.Config.BuilderImages.Default, nil
	}
}

// RhcosVersion returns the RHCOS version from a node osImage such as
// "Red Hat Enterprise Linux CoreOS 9.8.20261103-0 (Plow)", or "" when the node is not RHCOS.
func RhcosVersion(osImage string) string {
	rest, ok := strings.CutPrefix(osImage, "Red Hat Enterprise Linux CoreOS ")
	if !ok {
		return ""
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

// GetDriverToolkitImage returns the Driver Toolkit image reference for an RHCOS version, unchanged
// (air-gapped mirrors resolve by digest). reader must be uncached: a cached client would start a
// cluster-wide ImageStream informer.
func GetDriverToolkitImage(ctx context.Context, reader client.Reader, rhcosVersion string) (string, error) {
	is := &unstructured.Unstructured{}
	is.SetGroupVersionKind(schema.GroupVersionKind{Group: "image.openshift.io", Version: "v1", Kind: "ImageStream"})
	if err := reader.Get(ctx, client.ObjectKey{Namespace: "openshift", Name: "driver-toolkit"}, is); err != nil {
		return "", errors.Wrap(err, "failed to get imagestream openshift/driver-toolkit")
	}

	var parsed struct {
		Status struct {
			Tags []struct {
				Tag   string `json:"tag"`
				Items []struct {
					DockerImageReference string `json:"dockerImageReference"`
				} `json:"items"`
			} `json:"tags"`
		} `json:"status"`
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(is.Object, &parsed); err != nil {
		return "", errors.Wrap(err, "failed to decode imagestream openshift/driver-toolkit")
	}
	for _, tag := range parsed.Status.Tags {
		if tag.Tag == rhcosVersion && len(tag.Items) > 0 && tag.Items[0].DockerImageReference != "" {
			return tag.Items[0].DockerImageReference, nil
		}
	}
	return "", fmt.Errorf("no driver-toolkit image for RHCOS %s in imagestream openshift/driver-toolkit", rhcosVersion)
}

// GetBuilderCliImage picks the image that supplies the weka CLI staged for the
// drivers-builder init containers. The extraction step bind-mounts over /opt/weka,
// where the cluster image keeps its CLI, so a CLI is always staged out of band;
// prefer the cluster image's own CLI when it can copy driver files itself.
//
// forceBuilderCli comes from the operator-wide configuration policy and overrides that
// preference, always staging the CLI out of the builder image without fetching feature flags.
func GetBuilderCliImage(ctx context.Context, clusterImage, builderImage string, forceBuilderCli bool,
	getFlags func(context.Context) (*domain.FeatureFlags, error)) (string, error) {
	if forceBuilderCli {
		return builderImage, nil
	}

	flags, err := getFlags(ctx)
	if err != nil {
		return "", err
	}
	if flags != nil && flags.WekaGetCopyLocalDriverFiles {
		// innovation cli --kernel-build-id etc.
		return clusterImage, nil
	}

	return builderImage, nil
}
