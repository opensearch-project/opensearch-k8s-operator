package helpers

import (
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	"github.com/Masterminds/semver"
	"github.com/hashicorp/go-version"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
)

var (
	ErrVersionDowngrade = errors.New("version requested is downgrade")
	ErrMajorVersionJump = errors.New("version request is more than 1 major version ahead")
	// ErrInvalidExistingVersion marks the baseline (currently running) version as unparsable,
	// which is not something the user can fix by picking a different target version. Callers
	// that validate a requested transition should skip the check rather than block on it.
	ErrInvalidExistingVersion = errors.New("existing version is not valid semver")
)

// ValidateVersionTransition checks that newVersion is valid semver, is not a downgrade from
// existingVersion, and is at most one major version ahead of it. Shared by the upgrade
// reconciler and the cluster validating webhook so both agree on what transitions are legal.
func ValidateVersionTransition(existingVersion, newVersion string) error {
	existing, err := semver.NewVersion(existingVersion)
	if err != nil {
		return fmt.Errorf("%w: %q: %w", ErrInvalidExistingVersion, existingVersion, err)
	}

	requested, err := semver.NewVersion(newVersion)
	if err != nil {
		return fmt.Errorf("requested version %q is not valid semver: %w", newVersion, err)
	}

	// Don't allow version downgrades as they might cause unexpected issues
	if requested.LessThan(existing) {
		return ErrVersionDowngrade
	}

	// Don't allow more than one major version upgrade. Compare majors directly instead of using a
	// "< nextMajor" constraint: semver constraints treat any prerelease as non-matching when the
	// constraint itself has none, which would misclassify 2.11.0 -> 3.0.0-alpha1 as a major jump.
	if requested.Major() > existing.Major()+1 {
		return ErrMajorVersionJump
	}

	return nil
}

func ResolveInitHelperImage(cr *opensearchv1.OpenSearchCluster) (result opensearchv1.ImageSpec) {
	defaultRepo := "docker.io"
	defaultImage := "busybox"
	defaultVersion := "latest"

	// If a custom InitHelper image is specified, use it.
	if cr.Spec.InitHelper.ImageSpec != nil {
		if useCustomImage(cr.Spec.InitHelper.ImageSpec, &result) {
			return
		}
	}

	// If a different image repo is requested, use that with the default image name and version tag.
	if cr.Spec.General.DefaultRepo != nil {
		defaultRepo = *cr.Spec.General.DefaultRepo
	}

	if cr.Spec.InitHelper.Version != nil {
		defaultVersion = *cr.Spec.InitHelper.Version
	}

	result.Image = ptr.To(fmt.Sprintf("%s:%s",
		path.Join(defaultRepo, defaultImage), defaultVersion))
	return
}

// ResolveInitHelperSecurityContext returns the user-provided security context for
// init helper containers, or the given default if none is configured.
func ResolveInitHelperSecurityContext(cr *opensearchv1.OpenSearchCluster, defaultContext *corev1.SecurityContext) *corev1.SecurityContext {
	if cr.Spec.InitHelper.SecurityContext != nil {
		return cr.Spec.InitHelper.SecurityContext
	}
	return defaultContext
}

func ResolveImage(cr *opensearchv1.OpenSearchCluster, nodePool *opensearchv1.NodePool) (result opensearchv1.ImageSpec) {
	if cr == nil {
		return
	}

	version := cr.Spec.General.Version
	defaultRepo := "docker.io/opensearchproject"
	if cr.Spec.General.DefaultRepo != nil {
		defaultRepo = *cr.Spec.General.DefaultRepo
	}

	// If a general custom image is specified, use it.
	if cr.Spec.General.ImageSpec != nil {
		if useCustomImage(cr.Spec.General.ImageSpec, &result) {
			if nodePool != nil {
				mergeImageSpec(nodePool.ImageSpec, &result)
			}
			return
		}
	}

	// If a different image repo is requested, use that with the default image
	// name and version tag.
	result.Image = ptr.To(fmt.Sprintf("%s:%s",
		path.Join(defaultRepo, "opensearch"), version))
	mergeImageSpec(cr.Spec.General.ImageSpec, &result)
	if nodePool != nil {
		mergeImageSpec(nodePool.ImageSpec, &result)
	}
	return
}

func mergeImageSpec(customImageSpec *opensearchv1.ImageSpec, result *opensearchv1.ImageSpec) {
	if customImageSpec == nil {
		return
	}
	if customImageSpec.ImagePullPolicy != nil {
		result.ImagePullPolicy = customImageSpec.ImagePullPolicy
	}
	if len(customImageSpec.ImagePullSecrets) > 0 {
		result.ImagePullSecrets = customImageSpec.ImagePullSecrets
	}
	if customImageSpec.Image != nil {
		result.Image = customImageSpec.Image
	}
}

func ResolveDashboardsImage(cr *opensearchv1.OpenSearchCluster) (result opensearchv1.ImageSpec) {
	if cr == nil {
		return
	}

	defaultRepo := "docker.io/opensearchproject"
	defaultImage := "opensearch-dashboards"
	version := cr.Spec.Dashboards.Version
	if version == "" {
		version = cr.Spec.General.Version
	}
	if cr.Spec.General.DefaultRepo != nil {
		defaultRepo = *cr.Spec.General.DefaultRepo
	}
	imageSpec := cr.Spec.Dashboards.ImageSpec

	// If a custom dashboard image is specified, use it.
	if imageSpec != nil {
		if useCustomImage(imageSpec, &result) {
			return
		}
	}

	result.Image = ptr.To(fmt.Sprintf("%s:%s",
		path.Join(defaultRepo, defaultImage), version))
	return
}

func useCustomImage(customImageSpec *opensearchv1.ImageSpec, result *opensearchv1.ImageSpec) bool {
	if customImageSpec != nil {
		if customImageSpec.ImagePullPolicy != nil {
			result.ImagePullPolicy = customImageSpec.ImagePullPolicy
		}
		if len(customImageSpec.ImagePullSecrets) > 0 {
			result.ImagePullSecrets = customImageSpec.ImagePullSecrets
		}
		if customImageSpec.Image != nil {
			// If custom image is specified, use it.
			result.Image = customImageSpec.Image
			return true
		}
	}
	return false
}

// HasPinnedCustomImage reports whether the cluster pins a full custom OpenSearch image,
// which causes ResolveImage to ignore spec.general.version for the pod template.
func HasPinnedCustomImage(cr *opensearchv1.OpenSearchCluster) bool {
	if cr == nil || cr.Spec.General.ImageSpec == nil {
		return false
	}
	return cr.Spec.General.Image != nil && *cr.Spec.General.Image != ""
}

// PinnedCustomImage returns the pinned custom image string, or empty if none is set.
func PinnedCustomImage(cr *opensearchv1.OpenSearchCluster) string {
	if !HasPinnedCustomImage(cr) {
		return ""
	}
	return *cr.Spec.General.Image
}

// Function to help identify httpPort, securityConfigPort and securityConfigPath for 1.x and 2.x OpenSearch Operator.
func VersionCheck(instance *opensearchv1.OpenSearchCluster) (int32, int32, string) {
	var httpPort int32
	var securityConfigPort int32
	var securityConfigPath string
	versionPassed, err := version.NewVersion(instance.Spec.General.Version)
	if err != nil {
		// If version parsing fails, default to 1.x behavior
		versionPassed = nil
	}
	constraints, _ := version.NewConstraint(">= 2.0")

	if instance.Spec.General.HttpPort > 0 {
		httpPort = instance.Spec.General.HttpPort
	} else {
		httpPort = 9200
	}

	// Check if version is >= 2.0, handling prerelease versions correctly
	// For prerelease versions like "3.0.0-testing", we need to compare the base version
	isVersion2OrHigher := false
	if versionPassed != nil {
		// Get the segments (major, minor, patch) to create a base version without prerelease
		segments := versionPassed.Segments()
		if len(segments) > 0 {
			// Create a base version string from segments (e.g., "3.0.0" from "3.0.0-testing")
			// Always include at least major.minor to ensure proper comparison with ">= 2.0"
			major := segments[0]
			minor := 0
			if len(segments) > 1 {
				minor = segments[1]
			}
			patch := 0
			if len(segments) > 2 {
				patch = segments[2]
			}
			baseVersionStr := fmt.Sprintf("%d.%d.%d", major, minor, patch)
			baseVersion, err := version.NewVersion(baseVersionStr)
			if err == nil {
				isVersion2OrHigher = constraints.Check(baseVersion)
			}
		}
	}

	opensearchHome := instance.Spec.General.GetOpenSearchHome()
	if isVersion2OrHigher {
		securityConfigPort = httpPort
		securityConfigPath = opensearchHome + "/config/opensearch-security"
	} else {
		securityConfigPort = 9300
		securityConfigPath = opensearchHome + "/plugins/opensearch-security/securityconfig"
	}
	return httpPort, securityConfigPort, securityConfigPath
}

// NodeAttributeEnvVar returns the shell- and OpenSearch-safe environment
// variable name used to carry the value of a node attribute from the init
// container to the OpenSearch process. OpenSearch resolves node.attr.<name>
// from this variable via the ${...} placeholder in opensearch.yml, so the name
// must not contain the dots or dashes that a raw attribute name may have.
// Hex-encoding the original name is less readable than replacing separators
// with underscores, but it avoids collisions between valid attributes such as
// "rack.id", "rack-id", and "rack_id".
func NodeAttributeEnvVar(attribute string) string {
	return "NODE_ATTR_" + strings.ToUpper(hex.EncodeToString([]byte(attribute)))
}

// BuildMainCommand returns the container command that installs the plugins and then runs the entrypoint.
// opensearch-plugin fails for a plugin that the image already contains, so plugins with a known name are
// only installed if plugins/<name> does not exist. The name of a plugin that is given as a URL or as Maven
// coordinates is only known if it is set in pluginNames (install source -> plugin name).
func BuildMainCommand(installerBinary string, pluginsList []string, pluginNames map[string]string, batchMode bool, entrypoint string) []string {
	if len(pluginsList) == 0 {
		return []string{"/bin/bash", "-c", entrypoint}
	}

	install := installerBinary + " install"
	if batchMode {
		install += " --batch"
	}

	sources := make([]string, 0, len(pluginsList))
	steps := []string{"plugins=()"}
	hasNamedPlugin := false
	for _, plugin := range pluginsList {
		source := shellQuote(plugin)
		sources = append(sources, source)

		name := pluginNames[plugin]
		if name == "" && !strings.ContainsAny(plugin, ":/") {
			name = plugin
		}
		if name == "" {
			steps = append(steps, fmt.Sprintf("plugins+=(%s)", source))
			continue
		}
		hasNamedPlugin = true
		steps = append(steps, fmt.Sprintf("{ [ -d %s ] || plugins+=(%s); }", shellQuote("plugins/"+name), source))
	}

	// Nothing to check: install the list as it is
	if !hasNamedPlugin {
		return []string{"/bin/bash", "-c", install + " " + strings.Join(sources, " ") + " && " + entrypoint}
	}

	steps = append(steps, fmt.Sprintf(`{ [ ${#plugins[@]} -eq 0 ] || %s "${plugins[@]}"; }`, install), entrypoint)
	return []string{"/bin/bash", "-c", strings.Join(steps, " && ")}
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "\\'") + "'"
}

func BuildMainCommandOSD(installerBinary string, pluginsList []string, entrypoint string) []string {
	var mainCommand []string
	mainCommand = append(mainCommand, "/bin/bash", "-c")

	var com string
	for _, plugin := range pluginsList {
		com = com + installerBinary + " install" + " '" + strings.ReplaceAll(plugin, "'", "\\'") + "'"
		com = com + " && "
	}
	com = com + entrypoint

	mainCommand = append(mainCommand, com)
	return mainCommand
}
