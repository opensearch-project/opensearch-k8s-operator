/*
Copyright 2021.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package webhook

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	version "github.com/hashicorp/go-version"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/helpers"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

//+kubebuilder:webhook:path=/validate-opensearch-org-v1-opensearchcluster,mutating=false,failurePolicy=fail,sideEffects=None,groups=opensearch.org,resources=opensearchclusters,verbs=create;update,versions=v1,name=vopensearchcluster.opensearch.org,admissionReviewVersions=v1

type OpenSearchClusterValidator struct {
	Client  client.Client
	decoder admission.Decoder
}

func (v *OpenSearchClusterValidator) SetupWithManager(mgr ctrl.Manager) error {
	v.Client = mgr.GetClient()
	v.decoder = admission.NewDecoder(mgr.GetScheme())
	return ctrl.NewWebhookManagedBy(mgr).
		For(&opensearchv1.OpenSearchCluster{}).
		WithValidator(v).
		Complete()
}

func (v *OpenSearchClusterValidator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	cluster := obj.(*opensearchv1.OpenSearchCluster)
	if err := validateNodePoolComponentUniqueness(cluster); err != nil {
		return nil, err
	}
	warnings, err := validateNodePools(cluster)
	if err != nil {
		return nil, err
	}
	if err := validateStoppedPersistence(cluster); err != nil {
		return nil, err
	}
	tlsWarnings, err := v.validateTlsConfig(cluster)
	if err != nil {
		return nil, err
	}
	return append(warnings, tlsWarnings...), nil
}

func (v *OpenSearchClusterValidator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	oldCluster := oldObj.(*opensearchv1.OpenSearchCluster)
	newCluster := newObj.(*opensearchv1.OpenSearchCluster)

	if !newCluster.DeletionTimestamp.IsZero() {
		return nil, nil
	}

	// Validate no duplicate node pool component names (component is used for K8s resource names)
	if err := validateNodePoolComponentUniqueness(newCluster); err != nil {
		return nil, err
	}

	if err := validateStoppedPersistence(newCluster); err != nil {
		return nil, err
	}
	if err := validateStoppedClusterChanges(oldCluster, newCluster); err != nil {
		return nil, err
	}

	// Reject invalid spec.general.version transitions (bad semver, downgrade, more than one
	// major version jump) before they can be admitted and rendered into the StatefulSet pod
	// template. This runs regardless of whether a custom image is pinned: the version field
	// also drives role mapping, security config paths, and settings cleanup elsewhere even when
	// the image itself is fixed, so it needs to stay valid on its own. It runs before the node
	// pool checks because those map roles based on the version, so an unparsable version
	// would otherwise surface as a misleading node pool error.
	if err := validateVersionTransition(oldCluster, newCluster); err != nil {
		return nil, err
	}

	if err := validateSearchRoleUpgrade(oldCluster, newCluster); err != nil {
		return nil, err
	}

	warnings, err := validateNodePools(newCluster)
	if err != nil {
		return nil, err
	}

	// Validate storage class changes - storage class is immutable in StatefulSets
	if err := v.validateStorageClassChanges(oldCluster, newCluster); err != nil {
		return nil, err
	}

	// Reject version-only changes when a custom image pins the running image (version is ignored).
	if err := validateCustomImageVersionChange(oldCluster, newCluster); err != nil {
		return nil, err
	}

	tlsWarnings, err := v.validateTlsConfig(newCluster)
	if err != nil {
		return nil, err
	}
	return append(warnings, tlsWarnings...), nil
}

// validateStoppedPersistence rejects spec.stopped on a cluster with an emptyDir node pool, whose
// data would go with its pods.
func validateStoppedPersistence(cluster *opensearchv1.OpenSearchCluster) error {
	if !cluster.Spec.Stopped {
		return nil
	}
	for _, pool := range cluster.Spec.NodePools {
		if pool.Persistence != nil && pool.Persistence.EmptyDir != nil {
			return fmt.Errorf("cannot set spec.stopped: node pool '%s' uses emptyDir, which loses its data when its pods are removed", pool.Component)
		}
	}
	return nil
}

// validateStoppedClusterChanges rejects, on a stopped cluster, the changes a start would apply
// without a drain or an upgrade: removing a node pool, lowering its replicas below what it had
// when the cluster was stopped, and changing general.version away from the running version. A
// start goes straight back to the spec's replicas. It also rejects moving a node pool to another
// data volume, which every node would start on at once. Adding node pools or replicas is fine.
// The reconciler refuses such a start too (helpers.StartBlocker), for when the webhook is
// disabled.
func validateStoppedClusterChanges(oldCluster, newCluster *opensearchv1.OpenSearchCluster) error {
	if !helpers.IsStopInEffect(oldCluster) {
		return nil
	}
	// Only what the update itself changes is rejected, so a spec that went wrong while the webhook
	// was disabled can be fixed one change at a time.
	if version := newCluster.Spec.General.Version; version != oldCluster.Spec.General.Version && version != oldCluster.Status.Version {
		return fmt.Errorf("cannot change spec.general.version while the cluster is stopped; start it first")
	}
	oldReplicas := nodePoolReplicas(oldCluster)
	newReplicas := nodePoolReplicas(newCluster)
	stopped := helpers.StoppedReplicas(oldCluster)
	components := make([]string, 0, len(stopped))
	for component := range stopped {
		components = append(components, component)
	}
	sort.Strings(components)
	for _, component := range components {
		oldCount, inOld := oldReplicas[component]
		newCount, inNew := newReplicas[component]
		if inOld && !inNew {
			return fmt.Errorf("cannot remove node pool '%s' while the cluster is stopped; start it first", component)
		}
		if inNew && newCount < stopped[component] && (!inOld || newCount < oldCount) {
			return fmt.Errorf("cannot lower the replicas of node pool '%s' below %d while the cluster is stopped; start it first", component, stopped[component])
		}
	}
	oldVolumes := nodePoolDataVolumes(oldCluster)
	stoppedVolumes := helpers.StoppedPersistence(oldCluster)
	for i := range newCluster.Spec.NodePools {
		pool := &newCluster.Spec.NodePools[i]
		stoppedVolume, recorded := stoppedVolumes[pool.Component]
		oldVolume, inOld := oldVolumes[pool.Component]
		if volume := helpers.NodePoolDataVolume(pool); recorded && volume != stoppedVolume && (!inOld || volume != oldVolume) {
			return fmt.Errorf("cannot change the persistence of node pool '%s' while the cluster is stopped; start it first", pool.Component)
		}
	}
	return nil
}

func nodePoolDataVolumes(cluster *opensearchv1.OpenSearchCluster) map[string]string {
	volumes := make(map[string]string, len(cluster.Spec.NodePools))
	for i := range cluster.Spec.NodePools {
		volumes[cluster.Spec.NodePools[i].Component] = helpers.NodePoolDataVolume(&cluster.Spec.NodePools[i])
	}
	return volumes
}

func nodePoolReplicas(cluster *opensearchv1.OpenSearchCluster) map[string]int32 {
	replicas := make(map[string]int32, len(cluster.Spec.NodePools))
	for _, pool := range cluster.Spec.NodePools {
		replicas[pool.Component] = pool.Replicas
	}
	return replicas
}

// validateVersionTransition rejects a spec.general.version change that the upgrade reconciler
// would refuse (downgrade, more than one major version jump, or invalid semver), so a bad
// version never lands in the spec in the first place. Before the cluster has finished its
// initial bring-up, status.Version is not yet a meaningful baseline, so nothing is checked then.
func validateVersionTransition(oldCluster, newCluster *opensearchv1.OpenSearchCluster) error {
	// Only guard actual transitions. A cluster whose spec already holds a rejected version
	// (created before this webhook existed, or while it was disabled) must stay editable for
	// everything else, otherwise unrelated changes - replica counts, a full manifest re-apply
	// from GitOps - are blocked too.
	if oldCluster.Spec.General.Version == newCluster.Spec.General.Version {
		return nil
	}
	if !oldCluster.Status.Initialized || oldCluster.Status.Version == "" {
		return nil
	}
	// Returning to the version that is actually running is always allowed, so a pending bad
	// change can be rolled back.
	if oldCluster.Status.Version == newCluster.Spec.General.Version {
		return nil
	}
	err := helpers.ValidateVersionTransition(oldCluster.Status.Version, newCluster.Spec.General.Version)
	// An unparsable baseline is not something the user can fix by picking a different target, and
	// blocking on it would wedge the object; leave that case to the reconciler.
	if err == nil || errors.Is(err, helpers.ErrInvalidExistingVersion) {
		return nil
	}
	return fmt.Errorf("invalid spec.general.version change from %s to %s: %w", oldCluster.Status.Version, newCluster.Spec.General.Version, err)
}

// validateCustomImageVersionChange rejects bumping spec.general.version while a custom image remains
// pinned unchanged. In that case ResolveImage ignores version, so an "upgrade" would be a silent no-op.
func validateCustomImageVersionChange(oldCluster, newCluster *opensearchv1.OpenSearchCluster) error {
	if !helpers.HasPinnedCustomImage(newCluster) {
		return nil
	}
	if oldCluster.Spec.General.Version == newCluster.Spec.General.Version {
		return nil
	}
	oldImage := helpers.PinnedCustomImage(oldCluster)
	newImage := helpers.PinnedCustomImage(newCluster)
	if oldImage == newImage {
		return fmt.Errorf("cannot change spec.general.version from %s to %s while a custom image is pinned (%s); update imageSpec.image (or remove it) to change the running image, since version is ignored when a custom image is set",
			oldCluster.Spec.General.Version, newCluster.Spec.General.Version, newImage)
	}
	return nil
}

// validateNodePoolComponentUniqueness ensures no two node pools share the same component name,
// since component is used to name K8s resources (StatefulSets, Services, ConfigMaps, Secrets) per node pool.
func validateNodePoolComponentUniqueness(cluster *opensearchv1.OpenSearchCluster) error {
	seen := make(map[string]struct{})
	for i := range cluster.Spec.NodePools {
		component := cluster.Spec.NodePools[i].Component
		if component == "" {
			return fmt.Errorf("node pool at index %d has an empty component name", i)
		}
		if _, exists := seen[component]; exists {
			return fmt.Errorf("duplicate node pool component name '%s': each node pool must have a unique component name (used for K8s resource naming)", component)
		}
		seen[component] = struct{}{}
	}
	return nil
}

// validateNodePools rejects unknown node pool roles (the StatefulSet builder silently drops
// anything not on helpers.ValidNodeRoles), clusters with no cluster-manager-eligible node
// pool that has replicas >= 1 (such a cluster can never form a quorum) and, on OpenSearch
// 3.x, search and warm role setups that fail at node startup.
func validateNodePools(cluster *opensearchv1.OpenSearchCluster) (admission.Warnings, error) {
	managerRole := helpers.ResolveClusterManagerRole(cluster.Spec.General.Version)
	isV3 := isOpenSearch3OrLater(cluster.Spec.General.Version)
	hasManager := false
	var warnings admission.Warnings
	for i := range cluster.Spec.NodePools {
		pool := &cluster.Spec.NodePools[i]
		for _, role := range pool.Roles {
			if !helpers.ContainsString(helpers.ValidNodeRoles, role) {
				return nil, fmt.Errorf("node pool '%s' has unknown role '%s' (valid roles: %s)", pool.Component, role, strings.Join(helpers.ValidNodeRoles, ", "))
			}
		}
		if isV3 {
			warning, err := validateSearchAndWarmRoles(cluster, pool)
			if err != nil {
				return nil, err
			}
			if warning != "" {
				warnings = append(warnings, warning)
			}
		}
		if pool.Replicas >= 1 && helpers.ContainsString(helpers.MapClusterRoles(pool.Roles, cluster.Spec.General.Version), managerRole) {
			hasManager = true
		}
	}
	if !hasManager {
		return nil, fmt.Errorf("at least one node pool must have the %s role and replicas >= 1", managerRole)
	}
	return warnings, nil
}

// validateSearchAndWarmRoles applies the OpenSearch 3.x node startup rules: 'search' can't be
// combined with another role, and only a dedicated warm node gets a default file cache size.
func validateSearchAndWarmRoles(cluster *opensearchv1.OpenSearchCluster, pool *opensearchv1.NodePool) (string, error) {
	if helpers.ContainsString(pool.Roles, "search") {
		for _, role := range pool.Roles {
			if role != "search" {
				return "", fmt.Errorf("node pool '%s': the 'search' role cannot be combined with other roles on OpenSearch 3.x", pool.Component)
			}
		}
		return fmt.Sprintf("node pool '%s': on OpenSearch 3.x the 'search' role hosts search replicas; for searchable snapshots use the 'warm' role", pool.Component), nil
	}

	if !helpers.ContainsString(pool.Roles, "warm") {
		return "", nil
	}
	cacheSize, ok := pool.AdditionalConfig[helpers.SearchCacheSizeSetting]
	if !ok {
		cacheSize, ok = cluster.Spec.General.AdditionalConfig[helpers.SearchCacheSizeSetting]
	}
	if !ok {
		// Match OpenSearch DiscoveryNode.isDedicatedWarmNode: every role is warm.
		for _, role := range pool.Roles {
			if role != "warm" {
				return "", fmt.Errorf("node pool '%s': a 'warm' node pool with other roles must set %s in its additionalConfig or in general.additionalConfig; see 'Searchable snapshots (warm nodes)' in the user guide", pool.Component, helpers.SearchCacheSizeSetting)
			}
		}
		return "", nil
	}
	if err := helpers.ValidateSearchCacheSize(cacheSize); err != nil {
		return "", fmt.Errorf("node pool '%s': %w", pool.Component, err)
	}
	return "", nil
}

// validateSearchRoleUpgrade rejects moving spec.general.version from 2.x to 3.x while a pool has
// the 'search' role: on 2.x it serves searchable snapshots, on 3.x it hosts search replicas.
func validateSearchRoleUpgrade(oldCluster, newCluster *opensearchv1.OpenSearchCluster) error {
	oldVersion := oldCluster.Spec.General.Version
	newVersion := newCluster.Spec.General.Version
	if _, err := version.NewVersion(oldVersion); err != nil || isOpenSearch3OrLater(oldVersion) || !isOpenSearch3OrLater(newVersion) {
		return nil
	}
	for _, pool := range newCluster.Spec.NodePools {
		if helpers.ContainsString(pool.Roles, "search") {
			return fmt.Errorf("cannot change spec.general.version from %s to %s while node pool '%s' has the 'search' role: on OpenSearch 3.x it hosts search replicas instead of searchable snapshots; change the pool's role to 'warm' in the same update", oldVersion, newVersion, pool.Component)
		}
	}
	return nil
}

// isOpenSearch3OrLater is false for an unparsable version; 3.x prereleases count as 3.x.
func isOpenSearch3OrLater(ver string) bool {
	v, err := version.NewVersion(ver)
	return err == nil && v.Segments()[0] >= 3
}

func (v *OpenSearchClusterValidator) validateStorageClassChanges(oldCluster, newCluster *opensearchv1.OpenSearchCluster) error {
	// Create a map of old node pools by component name for easy lookup
	oldNodePools := make(map[string]*opensearchv1.NodePool)
	for i := range oldCluster.Spec.NodePools {
		nodePool := &oldCluster.Spec.NodePools[i]
		oldNodePools[nodePool.Component] = nodePool
	}

	// Check each new node pool for storage class changes
	for _, newNodePool := range newCluster.Spec.NodePools {
		oldNodePool, exists := oldNodePools[newNodePool.Component]
		if !exists {
			// New node pool, no validation needed
			continue
		}

		// Get old storage class
		var oldStorageClass *string
		if oldNodePool.Persistence != nil && oldNodePool.Persistence.PVC != nil {
			oldStorageClass = oldNodePool.Persistence.PVC.StorageClassName
		}

		// Get new storage class
		var newStorageClass *string
		if newNodePool.Persistence != nil && newNodePool.Persistence.PVC != nil {
			newStorageClass = newNodePool.Persistence.PVC.StorageClassName
		}

		// Compare storage classes (handling nil cases)
		oldSC := ""
		if oldStorageClass != nil {
			oldSC = *oldStorageClass
		}
		newSC := ""
		if newStorageClass != nil {
			newSC = *newStorageClass
		}

		// Reject if storage class has changed
		if oldSC != newSC {
			return fmt.Errorf("storage class cannot be changed for node pool '%s' (was '%s', attempting to change to '%s'). Storage class is immutable in StatefulSets. Please delete the cluster and recreate it with the new storage class", newNodePool.Component, oldSC, newSC)
		}
	}

	return nil
}

func (v *OpenSearchClusterValidator) validateTlsConfig(cluster *opensearchv1.OpenSearchCluster) (admission.Warnings, error) {
	if cluster.Spec.Security == nil || cluster.Spec.Security.Tls == nil {
		return nil, nil
	}

	tlsConfig := cluster.Spec.Security.Tls

	// Validate transport TLS: enabled defaults to true when the transport block is present
	// (see helpers.IsTransportTlsEnabled), so use the shared helper rather than the raw pointer.
	if helpers.IsTransportTlsEnabled(cluster) && tlsConfig.Transport != nil {
		// Validation: if enabled, we need either Generate=true or existing certs via Secret
		if !tlsConfig.Transport.Generate && tlsConfig.Transport.Secret.Name == "" {
			return nil, fmt.Errorf("transport TLS is enabled but neither generate nor secret is provided")
		}
	}

	// Validate HTTP TLS: enabled defaults to true when the http block is present
	// (see helpers.IsHttpTlsEnabled), so use the shared helper rather than the raw pointer.
	if helpers.IsHttpTlsEnabled(cluster) && tlsConfig.Http != nil {
		// Validation: if enabled, we need either Generate=true or existing certs via Secret
		if !tlsConfig.Http.Generate && tlsConfig.Http.Secret.Name == "" {
			return nil, fmt.Errorf("HTTP TLS is enabled but neither generate nor secret is provided")
		}
	}

	// Validate admin secret name: if AdminSecret is empty, tls generate should be true.
	// The admin certificate is only needed when securityadmin is used; with default init
	// (security plugin enabled but securityadmin unavailable) no admin cert is required.
	if helpers.CanRunSecurityAdmin(cluster) {
		if cluster.Spec.Security.Config != nil && cluster.Spec.Security.Config.AdminSecret.Name != "" {
			return nil, nil
		} else {
			if helpers.SecurityChangeVersion(cluster) {
				if tlsConfig.Http != nil && tlsConfig.Http.Generate {
					return nil, nil
				} else {
					return nil, fmt.Errorf("admin secret name is not provided but http.tls generate is not true")
				}
			} else {
				if tlsConfig.Transport != nil && tlsConfig.Transport.Generate {
					return nil, nil
				} else {
					return nil, fmt.Errorf("admin secret name is not provided but transport.tls generate is not true")
				}
			}
		}
	}

	return nil, nil
}

func (v *OpenSearchClusterValidator) ValidateDelete(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	return nil, nil
}
