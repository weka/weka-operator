package drivers

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/weka/go-weka-observability/instrumentation"
	obslogger "github.com/weka/go-weka-observability/logger"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/pkg/domain"
	"github.com/weka/weka-operator/internal/services/discovery"
)

var otelShutdown func(context.Context) error

func TestDrivers(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Drivers Suite")
}

var _ = BeforeSuite(func() {
	ctx := context.Background()
	logger := obslogger.CreateLogger(obslogger.WithConsoleSink(), obslogger.WithDebugLevel())

	var err error
	otelShutdown, err = instrumentation.SetupOTelSDKWithOptions(ctx, "drivers-tests", "", logger)
	Expect(err).NotTo(HaveOccurred())
})

var _ = AfterSuite(func() {
	if otelShutdown != nil {
		_ = otelShutdown(context.Background())
	}
})

func TestNormalizeOSImageName(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"Ubuntu 22.04.5 LTS", "Ubuntu 22.04.5 LTS", "ubuntu-22-04"},
		{"Ubuntu 24.04.3 LTS", "Ubuntu 24.04.3 LTS", "ubuntu-24"},
		{"Ubuntu 24.04.4 LTS", "Ubuntu 24.04.4 LTS", "ubuntu-24"},
		{"RHEL 9.4", "RHEL 9.4", "rhel09"},
		{"Red Hat Enterprise Linux 9.7 (Plow)", "Red Hat Enterprise Linux 9.7 (Plow)", "rhel09"},
		{"Red Hat Enterprise Linux 8.10", "Red Hat Enterprise Linux 8.10", "rhel08"},
		{"RHCOS 9.8 (OCP 4.22)", "Red Hat Enterprise Linux CoreOS 9.8.20261123-0 (Plow)", "rhcos-9-8"},
		{"RHCOS 418 (OCP 4.18)", "Red Hat Enterprise Linux CoreOS 418.94.202605042017-0 (Plow)", "rhcos-418-94"},
		{"Rocky Linux 8.10", "Rocky Linux 8.10", "rocky08"},
		{"NixOS 26.05 (Yarara)", "NixOS 26.05 (Yarara)", "nixos-26-05"},
		{"empty string", "", "unknown-os"},
		{"Some Weird Distro 1.2", "Some Weird Distro 1.2", "unknown-os"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NormalizeOSImageName(tt.input)
			if got != tt.want {
				t.Errorf("NormalizeOSImageName(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

// nodeWithDiscoveryInfo returns a node whose weka.io/discovery.json annotation carries info,
// mirroring what the discovery container writes and DiscoverNodeOperation stamps onto the node.
func nodeWithDiscoveryInfo(osImage string, info *discovery.DiscoveryNodeInfo) *corev1.Node {
	node := &corev1.Node{
		Status: corev1.NodeStatus{
			NodeInfo: corev1.NodeSystemInfo{
				OSImage: osImage,
			},
		},
	}
	if info != nil {
		raw, err := json.Marshal(info)
		Expect(err).NotTo(HaveOccurred())
		node.ObjectMeta = metav1.ObjectMeta{
			Annotations: map[string]string{discovery.DiscoveryAnnotation: string(raw)},
		}
	}
	return node
}

var _ = Describe("Driver Image Selection", func() {

	BeforeEach(func() {
		config.Config.BuilderImages.Default = "quay.io/weka.io/weka-drivers-build-images:builder-ubuntu22"
		config.Config.BuilderImages.Ubuntu24 = "quay.io/weka.io/weka-drivers-build-images:builder-ubuntu24"
		config.Config.BuilderImages.Nixos = map[string]string{
			"nixos-gcc15": "quay.io/weka.io/weka-drivers-build-images:builder-nixos-gcc15-v2",
		}
	})

	Describe("GetBuilderImageForNode", func() {
		It("should return ubuntu24 builder image for Ubuntu 24.04 nodes", func() {
			node := &corev1.Node{
				Status: corev1.NodeStatus{
					NodeInfo: corev1.NodeSystemInfo{
						OSImage: "Ubuntu 24.04.3 LTS",
					},
				},
			}

			image, err := GetBuilderImageForNode(node)

			Expect(err).NotTo(HaveOccurred())
			Expect(image).To(Equal("quay.io/weka.io/weka-drivers-build-images:builder-ubuntu24"))
		})

		It("should return the gcc-matched nixos builder image for a classified NixOS node", func() {
			node := nodeWithDiscoveryInfo("NixOS 26.05 (Yarara)", &discovery.DiscoveryNodeInfo{
				Os:          "nixos-gcc15",
				ProcVersion: "Linux version 6.18.52 (nixbld@localhost) (gcc (GCC) 15.2.0, ...)",
			})

			image, err := GetBuilderImageForNode(node)

			Expect(err).NotTo(HaveOccurred())
			Expect(image).To(Equal("quay.io/weka.io/weka-drivers-build-images:builder-nixos-gcc15-v2"))
		})

		It("should error for a NixOS node whose gcc major has no configured builder image", func() {
			node := nodeWithDiscoveryInfo("NixOS 26.05 (Yarara)", &discovery.DiscoveryNodeInfo{
				Os:          "nixos-gcc14",
				ProcVersion: "Linux version 6.18.52 (nixbld@localhost) (gcc (GCC) 14.2.0, ...)",
			})

			_, err := GetBuilderImageForNode(node)

			Expect(err).To(HaveOccurred())
		})

		It("should error for a NixOS node with no discovery annotation yet", func() {
			node := nodeWithDiscoveryInfo("NixOS 26.05 (Yarara)", nil)

			_, err := GetBuilderImageForNode(node)

			Expect(err).To(HaveOccurred())
		})

		It("should return ubuntu22 builder image for non-Ubuntu 24.04 nodes", func() {
			testCases := []string{
				"Ubuntu 22.04.5 LTS",
				"Rocky Linux 8.10",
				"RHEL 9.4",
				"Debian GNU/Linux 12 (bookworm)",
			}

			for _, osImage := range testCases {
				node := &corev1.Node{
					Status: corev1.NodeStatus{
						NodeInfo: corev1.NodeSystemInfo{
							OSImage: osImage,
						},
					},
				}

				image, err := GetBuilderImageForNode(node)

				Expect(err).NotTo(HaveOccurred())
				Expect(image).To(Equal("quay.io/weka.io/weka-drivers-build-images:builder-ubuntu22"),
					"Expected ubuntu22 builder for OS: %s", osImage)
			}
		})
	})

	Describe("RhcosVersion", func() {
		It("extracts the version from an RHCOS osImage", func() {
			Expect(RhcosVersion("Red Hat Enterprise Linux CoreOS 9.8.20261103-0 (Plow)")).To(Equal("9.8.20261103-0"))
		})

		It("rejects other operating systems", func() {
			for _, osImage := range []string{
				"Fedora CoreOS 41.20250101.3.0",
				"Ubuntu 22.04.5 LTS",
				"Red Hat Enterprise Linux 9.4 (Plow)",
				"Red Hat Enterprise Linux CoreOS",
				"",
			} {
				Expect(RhcosVersion(osImage)).To(BeEmpty(), osImage)
			}
		})
	})

	Describe("GetBuilderImageForNode on RHCOS", func() {
		It("returns the default builder image", func() {
			node := &corev1.Node{Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{OSImage: "Red Hat Enterprise Linux CoreOS 9.8.20261103-0 (Plow)"}}}
			image, err := GetBuilderImageForNode(node)
			Expect(err).NotTo(HaveOccurred())
			Expect(image).To(Equal("quay.io/weka.io/weka-drivers-build-images:builder-ubuntu22"))
		})
	})

	Describe("GetDriverToolkitImage", func() {
		const version = "9.8.20261103-0"
		const ref = "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:abc"
		const noImage = "no driver-toolkit image for RHCOS " + version + " in imagestream openshift/driver-toolkit"

		imageStream := func(tags ...any) *unstructured.Unstructured {
			return &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "image.openshift.io/v1",
				"kind":       "ImageStream",
				"metadata":   map[string]any{"name": "driver-toolkit", "namespace": "openshift"},
				"status":     map[string]any{"tags": tags},
			}}
		}
		tag := func(name string, items ...any) any {
			return map[string]any{"tag": name, "items": items}
		}
		item := func(image string) any { return map[string]any{"dockerImageReference": image} }

		DescribeTable("resolves the reference",
			func(is *unstructured.Unstructured, want, wantErr string) {
				b := fake.NewClientBuilder()
				if is != nil {
					b = b.WithObjects(is)
				}
				got, err := GetDriverToolkitImage(context.Background(), b.Build(), version)
				if wantErr != "" {
					Expect(err).To(MatchError(ContainSubstring(wantErr)))
					return
				}
				Expect(err).NotTo(HaveOccurred())
				Expect(got).To(Equal(want))
			},
			Entry("tag found", imageStream(tag("other", item("x")), tag(version, item(ref), item("older"))), ref, ""),
			Entry("tag missing", imageStream(tag("other", item("x"))), "", noImage),
			Entry("tag with empty items", imageStream(tag(version)), "", noImage),
			Entry("tag with empty reference", imageStream(tag(version, item(""))), "", noImage),
			Entry("malformed reference", imageStream(tag(version, map[string]any{"dockerImageReference": int64(5)})), "", "failed to decode imagestream"),
			Entry("imagestream missing", nil, "", "failed to get imagestream openshift/driver-toolkit"),
		)
	})

	Describe("GetBuilderCliImage", func() {
		const (
			clusterImage = "quay.io/weka.io/weka-in-container:4.5.0.100"
			builderImage = "quay.io/weka.io/weka-drivers-build-images:builder-ubuntu22"
		)
		flagOn := &domain.FeatureFlags{WekaGetCopyLocalDriverFiles: true}
		flagsFn := func(flags *domain.FeatureFlags, err error) func(context.Context) (*domain.FeatureFlags, error) {
			return func(context.Context) (*domain.FeatureFlags, error) { return flags, err }
		}

		It("should return the cluster image when feature flag WekaGetCopyLocalDriverFiles is true", func() {
			Expect(GetBuilderCliImage(context.Background(), clusterImage, builderImage, false, flagsFn(flagOn, nil))).To(Equal(clusterImage))
		})

		It("should return builder image when feature flag is not set", func() {
			Expect(GetBuilderCliImage(context.Background(), clusterImage, builderImage, false, flagsFn(&domain.FeatureFlags{}, nil))).To(Equal(builderImage))
		})

		It("should return the builder image without fetching flags when forceBuilderCli is set", func() {
			mustNotFetch := func(context.Context) (*domain.FeatureFlags, error) {
				Fail("feature flags must not be fetched when forceBuilderCli is set")
				return nil, nil
			}
			Expect(GetBuilderCliImage(context.Background(), clusterImage, builderImage, true, mustNotFetch)).To(Equal(builderImage))
		})

		It("should propagate a feature flags fetch error", func() {
			fetchErr := errors.New("adhoc container still running")
			_, err := GetBuilderCliImage(context.Background(), clusterImage, builderImage, false, flagsFn(nil, fetchErr))
			Expect(err).To(MatchError(fetchErr))
		})
	})
})
