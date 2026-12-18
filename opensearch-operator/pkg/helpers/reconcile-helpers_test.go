package helpers

import (
	"github.com/Masterminds/semver"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"k8s.io/utils/ptr"
)

var _ = DescribeTable("versionCheck reconciler",
	func(version string, specifiedHttpPort int32, expectedHttpPort int32, expectedSecurityConfigPort int32, expectedSecurityConfigPath string) {
		instance := &opensearchv1.OpenSearchCluster{
			Spec: opensearchv1.ClusterSpec{
				General: opensearchv1.GeneralConfig{
					Version:  version,
					HttpPort: specifiedHttpPort,
				},
			},
		}

		actualHttpPort, actualSecurityConfigPort, actualConfigPath := VersionCheck(instance)

		Expect(actualHttpPort).To(Equal(expectedHttpPort))
		Expect(actualSecurityConfigPort).To(Equal(expectedSecurityConfigPort))
		Expect(actualConfigPath).To(Equal(expectedSecurityConfigPath))
	},
	Entry("When no http port is specified and version 1.3.0 is used", "1.3.0", int32(0), int32(9200), int32(9300), "/usr/share/opensearch/plugins/opensearch-security/securityconfig"),
	Entry("When no http port is specified and version 2.0 is used", "2.0", int32(0), int32(9200), int32(9200), "/usr/share/opensearch/config/opensearch-security"),
	Entry("When an http port is specified and version 1.3.0 is used", "1.3.0", int32(6000), int32(6000), int32(9300), "/usr/share/opensearch/plugins/opensearch-security/securityconfig"),
	Entry("When an http port is specified and version 2.0 is used", "2.0", int32(6000), int32(6000), int32(6000), "/usr/share/opensearch/config/opensearch-security"),
	Entry("When no http port is specified and prerelease version 3.0.0-testing is used", "3.0.0-testing", int32(0), int32(9200), int32(9200), "/usr/share/opensearch/config/opensearch-security"),
	Entry("When no http port is specified and prerelease version 2.0.0-testing is used", "2.0.0-testing", int32(0), int32(9200), int32(9200), "/usr/share/opensearch/config/opensearch-security"),
	Entry("When no http port is specified and prerelease version 1.9.0-testing is used", "1.9.0-testing", int32(0), int32(9200), int32(9300), "/usr/share/opensearch/plugins/opensearch-security/securityconfig"),
)

var _ = It("versionCheck should use the configured transport port for the securityconfig on 1.x", func() {
	instance := &opensearchv1.OpenSearchCluster{
		Spec: opensearchv1.ClusterSpec{
			General: opensearchv1.GeneralConfig{Version: "1.3.0", TransportPort: 9301},
		},
	}
	_, securityConfigPort, _ := VersionCheck(instance)
	Expect(securityConfigPort).To(Equal(int32(9301)))
})

var _ = DescribeTable("node pool ports",
	func(general opensearchv1.GeneralConfig, pool *opensearchv1.NodePool, expectedHttp, expectedTransport int32) {
		cluster := &opensearchv1.OpenSearchCluster{Spec: opensearchv1.ClusterSpec{General: general}}
		Expect(NodePoolHttpPort(cluster, pool)).To(Equal(expectedHttp))
		Expect(NodePoolTransportPort(cluster, pool)).To(Equal(expectedTransport))
	},
	Entry("defaults without any port configured", opensearchv1.GeneralConfig{}, &opensearchv1.NodePool{}, int32(9200), int32(9300)),
	Entry("inherits the cluster ports", opensearchv1.GeneralConfig{HttpPort: 9201, TransportPort: 9301}, &opensearchv1.NodePool{}, int32(9201), int32(9301)),
	Entry("inherits the cluster ports without a node pool", opensearchv1.GeneralConfig{HttpPort: 9201, TransportPort: 9301}, nil, int32(9201), int32(9301)),
	Entry("prefers the node pool ports", opensearchv1.GeneralConfig{HttpPort: 9201, TransportPort: 9301}, &opensearchv1.NodePool{HttpPort: 9202, TransportPort: 9302}, int32(9202), int32(9302)),
)

var _ = DescribeTable("ResolveImage",
	func(generalImage, nodePoolImage *string, expectedImage string) {
		cluster := &opensearchv1.OpenSearchCluster{
			Spec: opensearchv1.ClusterSpec{
				General: opensearchv1.GeneralConfig{
					Version: "2.17.1",
				},
			},
		}
		if generalImage != nil {
			cluster.Spec.General.ImageSpec = &opensearchv1.ImageSpec{Image: generalImage}
		}

		var nodePool *opensearchv1.NodePool
		if nodePoolImage != nil {
			nodePool = &opensearchv1.NodePool{
				ImageSpec: &opensearchv1.ImageSpec{Image: nodePoolImage},
			}
		}

		result := ResolveImage(cluster, nodePool)
		Expect(result.GetImage()).To(Equal(expectedImage))
	},
	Entry("uses default image when no overrides are set", nil, nil, "docker.io/opensearchproject/opensearch:2.17.1"),
	Entry("uses general custom image when configured", ptr.To("custom/opensearch:1.0.0"), nil, "custom/opensearch:1.0.0"),
	Entry("uses node pool image over general image", ptr.To("custom/opensearch:1.0.0"), ptr.To("custom/cuda-opensearch:1.0.0"), "custom/cuda-opensearch:1.0.0"),
	Entry("uses node pool image when only node pool is configured", nil, ptr.To("custom/cuda-opensearch:2.17.1"), "custom/cuda-opensearch:2.17.1"),
)

var _ = DescribeTable("NodeAttributeEnvVar",
	func(attribute string, expected string) {
		Expect(NodeAttributeEnvVar(attribute)).To(Equal(expected))
	},
	Entry("encodes a simple attribute", "zone", "NODE_ATTR_7A6F6E65"),
	Entry("encodes dots distinctly", "rack.id", "NODE_ATTR_7261636B2E6964"),
	Entry("encodes dashes distinctly", "rack-id", "NODE_ATTR_7261636B2D6964"),
	Entry("encodes underscores distinctly", "rack_id", "NODE_ATTR_7261636B5F6964"),
	Entry("preserves case distinctly", "Zone", "NODE_ATTR_5A6F6E65"),
)

var _ = DescribeTable("ValidateVersionTransition",
	func(existingVersion, newVersion string, expectedErr error) {
		err := ValidateVersionTransition(existingVersion, newVersion)
		if expectedErr == nil {
			Expect(err).NotTo(HaveOccurred())
			return
		}
		Expect(err).To(MatchError(expectedErr))
	},
	Entry("allows a patch upgrade", "2.11.0", "2.11.1", nil),
	Entry("allows a minor upgrade", "2.11.0", "2.12.0", nil),
	Entry("allows a single major upgrade", "2.11.0", "3.0.0", nil),
	Entry("allows the same version", "2.11.0", "2.11.0", nil),
	Entry("allows a prerelease of the next major", "2.11.0", "3.0.0-alpha1", nil),
	Entry("allows a prerelease of the next minor", "2.11.0", "2.12.0-rc.1", nil),
	Entry("allows leaving a prerelease for its release", "3.0.0-alpha1", "3.0.0", nil),
	Entry("rejects a two major version jump", "2.11.0", "4.0.0", ErrMajorVersionJump),
	Entry("rejects a two major version jump to a prerelease", "2.11.0", "4.0.0-alpha1", ErrMajorVersionJump),
	Entry("rejects a major downgrade", "3.0.0", "1.3.0", ErrVersionDowngrade),
	Entry("rejects a patch downgrade", "2.11.1", "2.11.0", ErrVersionDowngrade),
	Entry("rejects going back to a prerelease of the running version", "3.0.0", "3.0.0-alpha1", ErrVersionDowngrade),
	Entry("rejects an unparsable requested version", "3.0.0", "not-a-version", semver.ErrInvalidSemVer),
	Entry("reports an unparsable existing version distinctly", "latest", "3.0.0", ErrInvalidExistingVersion),
)
