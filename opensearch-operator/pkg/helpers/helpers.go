package helpers

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Masterminds/semver"
	"golang.org/x/crypto/bcrypt"
	"gopkg.in/yaml.v2"
	"k8s.io/apimachinery/pkg/api/resource"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	policyv1 "k8s.io/api/policy/v1"

	version "github.com/hashicorp/go-version"
	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	"github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/pkg/reconcilers/k8s"
	"github.com/samber/lo"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	stsUpdateWaitTime = 30
	updateStepTime    = 2

	stsRevisionLabel = "controller-revision-hash"

	// Default UID and GID for OpenSearch containers
	DefaultUID = int64(1000)
	DefaultGID = int64(1000)
)

type User struct {
	Hash         string   `yaml:"hash"`
	Reserved     bool     `yaml:"reserved"`
	BackendRoles []string `yaml:"backend_roles,omitempty"`
	Description  string   `yaml:"description"`
}

type Meta struct {
	Type          string `yaml:"type"`
	ConfigVersion int    `yaml:"config_version"`
}

type InternalUserConfig struct {
	Meta         Meta  `yaml:"_meta"`
	Admin        User  `yaml:"admin"`
	Kibanaserver *User `yaml:"kibanaserver,omitempty"`
}

func ContainsString(slice []string, s string) bool {
	for _, item := range slice {
		if item == s {
			return true
		}
	}
	return false
}

// IsHttpTlsEnabled determines if HTTP TLS is enabled for the cluster.
// If enabled is nil (not set): enabled by default if HTTP config exists.
// If enabled is true: explicitly enabled.
// If enabled is false: explicitly disabled.
func IsHttpTlsEnabled(cluster *opensearchv1.OpenSearchCluster) bool {
	if cluster == nil {
		return false
	}
	if cluster.Spec.Security == nil || cluster.Spec.Security.Tls == nil {
		return false
	}
	tlsConfig := cluster.Spec.Security.Tls.Http
	if tlsConfig == nil {
		return false
	}
	// If explicitly set, use that value
	if tlsConfig.Enabled != nil {
		return *tlsConfig.Enabled
	}
	// Default: enabled if HTTP config is provided
	return true
}

func CheckVersionConstraint(cluster *opensearchv1.OpenSearchCluster, constraint string, defaultOnError bool, errMsg string) bool {
	versionConstraint, err := semver.NewConstraint(constraint)
	if err != nil {
		panic(err)
	}

	version, err := semver.NewVersion(cluster.Spec.General.Version)
	if err != nil {
		log.Println(errMsg)
		return defaultOnError
	}
	return versionConstraint.Check(version)
}

func SecurityChangeVersion(cluster *opensearchv1.OpenSearchCluster) bool {
	return CheckVersionConstraint(
		cluster,
		">=2.0.0",
		true,
		"unable to parse version, assuming >= 2.0.0",
	)
}

// TlsCASecretRef returns the CA secret reference for admin and security operations.
// OpenSearch 2.x uses the HTTP CA; earlier versions use the transport CA.
func TlsCASecretRef(cluster *opensearchv1.OpenSearchCluster) corev1.LocalObjectReference {
	if cluster == nil || cluster.Spec.Security == nil || cluster.Spec.Security.Tls == nil {
		return corev1.LocalObjectReference{}
	}
	if SecurityChangeVersion(cluster) {
		if cluster.Spec.Security.Tls.Http != nil {
			return cluster.Spec.Security.Tls.Http.CaSecret
		}
		return corev1.LocalObjectReference{}
	}
	if cluster.Spec.Security.Tls.Transport != nil {
		return cluster.Spec.Security.Tls.Transport.CaSecret
	}
	return corev1.LocalObjectReference{}
}

func SupportsHotReload(cluster *opensearchv1.OpenSearchCluster) bool {
	return CheckVersionConstraint(
		cluster,
		">=2.19.1",
		false,
		"unable to parse version for hot reload check, assuming not supported",
	)
}

// HotReloadEnabled determines if TLS certificate hot reload should be active.
// An explicit enableHotReload value is honored (subject to version support);
// when unset it defaults to enabled on OpenSearch 3.x and above.
func HotReloadEnabled(cluster *opensearchv1.OpenSearchCluster, enableHotReload *bool) bool {
	if enableHotReload != nil {
		return *enableHotReload && SupportsHotReload(cluster)
	}
	return CheckVersionConstraint(
		cluster,
		">=3.0.0",
		false,
		"unable to parse version for hot reload check, assuming not supported",
	)
}

// IsTransportTlsEnabled determines if transport TLS should be enabled.
// If enabled is nil (not set): enabled by default if transport config exists.
// If enabled is true: explicitly enabled.
// If enabled is false: explicitly disabled.
func IsTransportTlsEnabled(cluster *opensearchv1.OpenSearchCluster) bool {
	if cluster == nil {
		return false
	}
	if cluster.Spec.Security == nil || cluster.Spec.Security.Tls == nil {
		return false
	}
	tlsConfig := cluster.Spec.Security.Tls.Transport
	if tlsConfig == nil {
		return false
	}
	// If explicitly set, use that value
	if tlsConfig.Enabled != nil {
		return *tlsConfig.Enabled
	}
	return true
}

// IsSecurityPluginEnabled determines if the security plugin is active in the cluster.
// The plugin handles both transport and HTTP TLS, so it is active if either is enabled.
// Note that this does not imply securityadmin can run; see CanRunSecurityAdmin.
func IsSecurityPluginEnabled(cr *opensearchv1.OpenSearchCluster) bool {
	return IsHttpTlsEnabled(cr) || IsTransportTlsEnabled(cr)
}

// CanRunSecurityAdmin determines if securityadmin.sh can be used to manage the
// securityconfig. securityadmin authenticates with the admin client certificate,
// which requires TLS on the port it connects to: the HTTP port for OpenSearch >= 2.0,
// the transport port for earlier versions. When the security plugin is enabled but
// securityadmin cannot run (HTTP TLS disabled on >= 2.0), the securityconfig is
// applied through the security plugin's default init instead (see the
// securityconfig reconciler).
func CanRunSecurityAdmin(cr *opensearchv1.OpenSearchCluster) bool {
	if SecurityChangeVersion(cr) {
		return IsHttpTlsEnabled(cr)
	}
	return IsTransportTlsEnabled(cr)
}

// ClusterURL returns the URL for communicating with the OpenSearch cluster.
// If OperatorClusterURL is specified, it uses that custom URL.
// Otherwise, it constructs the default internal Kubernetes service DNS name.
func ClusterURL(cluster *opensearchv1.OpenSearchCluster) string {
	if cluster == nil {
		return ""
	}

	namespace := cluster.Namespace
	serviceName := cluster.Spec.General.ServiceName
	httpPort := cluster.Spec.General.HttpPort
	operatorClusterURL := cluster.Spec.General.OperatorClusterURL

	if httpPort == 0 {
		httpPort = 9200 // default port
	}

	protocol := "https"
	// Check if HTTP TLS is enabled
	if !IsHttpTlsEnabled(cluster) {
		protocol = "http"
	}

	if operatorClusterURL != nil && *operatorClusterURL != "" {
		return fmt.Sprintf("%s://%s:%d", protocol, *operatorClusterURL, httpPort)
	}

	// Default internal Kubernetes service DNS name
	return fmt.Sprintf("%s://%s.%s.svc.%s:%d",
		protocol,
		serviceName,
		namespace,
		ClusterDnsBase(),
		httpPort,
	)
}

func GetField(v *appsv1.StatefulSetSpec, field string) interface{} {
	r := reflect.ValueOf(v)
	f := reflect.Indirect(r).FieldByName(field).Interface()
	return f
}

// RemoveIt drops every entry identified by ss.Component+ss.Description from ssSlice.
// Status is deliberately not part of the match: the caller's "remove" value is usually
// a status snapshot taken at the start of the reconcile, which can be stale by the time
// this runs against a freshly-read object (informer cache lag, or a RetryOnConflict
// re-run). Matching on Status as well as identity would then miss the (already-updated)
// entry and leave the write to append a duplicate. Since callers key one status entry per
// component+description, keying removal on that identity alone also self-heals any
// duplicates already present.
func RemoveIt(ss opensearchv1.ComponentStatus, ssSlice []opensearchv1.ComponentStatus) []opensearchv1.ComponentStatus {
	out := ssSlice[:0:0]
	for _, v := range ssSlice {
		if ComponentIdentityEqual(v, ss) {
			continue
		}
		out = append(out, v)
	}
	return out
}

func Replace(remove opensearchv1.ComponentStatus, add opensearchv1.ComponentStatus, ssSlice []opensearchv1.ComponentStatus) []opensearchv1.ComponentStatus {
	removedSlice := RemoveIt(remove, ssSlice)
	fullSliced := append(removedSlice, add)
	return fullSliced
}

// ComponentIdentityEqual reports whether left and right refer to the same componentsStatus
// entry (Component+Description), regardless of Status.
func ComponentIdentityEqual(left opensearchv1.ComponentStatus, right opensearchv1.ComponentStatus) bool {
	return left.Component == right.Component && left.Description == right.Description
}

func FindFirstPartial(
	arr []opensearchv1.ComponentStatus,
	item opensearchv1.ComponentStatus,
	predicator func(opensearchv1.ComponentStatus, opensearchv1.ComponentStatus) (opensearchv1.ComponentStatus, bool),
) (opensearchv1.ComponentStatus, bool) {
	for i := 0; i < len(arr); i++ {
		itemInArr, found := predicator(arr[i], item)
		if found {
			return itemInArr, found
		}
	}
	return item, false
}

func FindAllPartial(
	arr []opensearchv1.ComponentStatus,
	item opensearchv1.ComponentStatus,
	predicator func(opensearchv1.ComponentStatus, opensearchv1.ComponentStatus) (opensearchv1.ComponentStatus, bool),
) []opensearchv1.ComponentStatus {
	var result []opensearchv1.ComponentStatus

	for i := 0; i < len(arr); i++ {
		itemInArr, found := predicator(arr[i], item)
		if found {
			result = append(result, itemInArr)
		}
	}
	return result
}

func FindByPath(obj interface{}, keys []string) (interface{}, bool) {
	mobj, ok := obj.(map[string]interface{})
	if !ok {
		return nil, false
	}
	for i := 0; i < len(keys)-1; i++ {
		if currentVal, found := mobj[keys[i]]; found {
			subPath, ok := currentVal.(map[string]interface{})
			if !ok {
				return nil, false
			}
			mobj = subPath
		}
	}
	val, ok := mobj[keys[len(keys)-1]]
	return val, ok
}

// GenerateSecurePassword returns a cryptographically secure random password
// that satisfies the OpenSearch security plugin's default password policy:
// minimum 8 characters with at least one uppercase letter, one lowercase
// letter, one digit and one special character. The entropy comes from the 26
// random base32 characters returned by rand.Text (130 bits); the fixed suffix
// only guarantees the required character classes. Shell glob characters
// (e.g. '*', '?', '[') are deliberately avoided so the password is not
// mangled by unquoted variable expansions in the OpenSearch image's startup
// scripts (see issue #955).
func GenerateSecurePassword() string {
	return rand.Text() + "aB3!"
}

func EnsureAdminCredentialsSecret(k8sClient k8s.K8sClient, cr *opensearchv1.OpenSearchCluster) (*corev1.Secret, bool, error) {
	// Check if user provided AdminCredentialsSecret via Security.Config
	if cr.Spec.Security != nil && cr.Spec.Security.Config != nil && cr.Spec.Security.Config.AdminCredentialsSecret.Name != "" {
		secret, err := k8sClient.GetSecret(cr.Spec.Security.Config.AdminCredentialsSecret.Name, cr.Namespace)
		return &secret, false, err
	}

	// Always generate/administer the admin credentials secret
	generatedName := GeneratedAdminCredentialsSecretName(cr)
	secret, err := k8sClient.GetSecret(generatedName, cr.Namespace)
	if err == nil {
		return &secret, true, nil
	}
	if !k8serrors.IsNotFound(err) {
		return nil, true, err
	}

	randomPassword := GenerateSecurePassword()

	adminSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      generatedName,
			Namespace: cr.Namespace,
		},
		StringData: map[string]string{
			"username": "admin",
			"password": randomPassword,
		},
	}
	if _, err := k8sClient.CreateSecret(adminSecret); err != nil {
		return nil, true, err
	}

	createdSecret, err := k8sClient.GetSecret(generatedName, cr.Namespace)
	if err != nil {
		return nil, true, err
	}
	return &createdSecret, true, nil
}

// SecurityConfigSource is the securityconfig as supplied by the user, layered over the bundled
// defaults, before the operator injects the admin and kibanaserver password hashes.
type SecurityConfigSource struct {
	Data map[string][]byte
	// UserKeys holds the files supplied by the user, as opposed to bundled defaults.
	UserKeys map[string]bool
}

// LoadSecurityConfigSource reads the user's securityconfig secret, if any, and layers it over the bundled defaults.
func LoadSecurityConfigSource(k8sClient k8s.K8sClient, cr *opensearchv1.OpenSearchCluster) (*SecurityConfigSource, error) {
	data, err := defaultSecurityconfigData()
	if err != nil {
		return nil, err
	}

	userKeys := map[string]bool{}
	if cr.Spec.Security != nil && cr.Spec.Security.Config != nil && cr.Spec.Security.Config.SecurityconfigSecret.Name != "" {
		userSecret, err := k8sClient.GetSecret(cr.Spec.Security.Config.SecurityconfigSecret.Name, cr.Namespace)
		if err != nil {
			return nil, err
		}
		for key, value := range userSecret.Data {
			data[key] = append([]byte(nil), value...)
			userKeys[key] = true
		}
	}

	return &SecurityConfigSource{Data: data, UserKeys: userKeys}, nil
}

func BuildGeneratedSecurityConfigSecret(k8sClient k8s.K8sClient, cr *opensearchv1.OpenSearchCluster, adminSecret *corev1.Secret, source *SecurityConfigSource) (*corev1.Secret, error) {
	baseData := make(map[string][]byte, len(source.Data))
	for key, value := range source.Data {
		baseData[key] = value
	}

	adminPassword, passwordExists := adminSecret.Data["password"]
	if !passwordExists {
		return nil, errors.New("admin credentials secret missing password field")
	}

	dashboardsSecret, _, err := EnsureDashboardsCredentialsSecret(k8sClient, cr)
	if err != nil {
		return nil, err
	}
	var dashboardsPassword []byte
	dashboardsUsername := "kibanaserver"
	if dashboardsSecret != nil {
		if pwd, exists := dashboardsSecret.Data["password"]; exists {
			dashboardsPassword = pwd
		}
		if username, exists := dashboardsSecret.Data["username"]; exists && len(username) > 0 {
			dashboardsUsername = string(username)
		}
	}
	if len(dashboardsPassword) == 0 {
		return nil, errors.New("dashboards credentials secret missing password field")
	}

	internalUsers, ok := baseData["internal_users.yml"]
	if !ok {
		return nil, errors.New("securityconfig missing internal_users.yml")
	}

	generatedName := GeneratedSecurityConfigSecretName(cr)
	var existingGenerated *corev1.Secret
	existingSecret, err := k8sClient.GetSecret(generatedName, cr.Namespace)
	if err == nil {
		existingGenerated = &existingSecret
	} else if !k8serrors.IsNotFound(err) {
		return nil, err
	}

	var adminHashOverride, dashboardsHashOverride string
	if existingGenerated != nil {
		if existingInternal, exists := existingGenerated.Data["internal_users.yml"]; exists {
			// Generic map lookup rather than InternalUserConfig, since the Dashboards
			// user entry can live under any username (dashboardsUsername), not just
			// the hardcoded "kibanaserver" key.
			var existingConfig map[string]interface{}
			if err := yaml.Unmarshal(existingInternal, &existingConfig); err == nil {
				if hash := existingUserHash(existingConfig, "admin"); hash != "" && bcrypt.CompareHashAndPassword([]byte(hash), adminPassword) == nil {
					adminHashOverride = hash
				}
				if hash := existingUserHash(existingConfig, dashboardsUsername); hash != "" && bcrypt.CompareHashAndPassword([]byte(hash), dashboardsPassword) == nil {
					dashboardsHashOverride = hash
				}
			}
		}
	}

	internalUsers, err = applyUserHashes(internalUsers, adminPassword, adminHashOverride, dashboardsUsername, dashboardsPassword, dashboardsHashOverride)
	if err != nil {
		return nil, err
	}
	baseData["internal_users.yml"] = internalUsers

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      generatedName,
			Namespace: cr.Namespace,
		},
		Data: baseData,
		Type: corev1.SecretTypeOpaque,
	}

	return secret, nil
}

// existingUserHash returns the "hash" field of a user entry in an
// internal_users.yml document already unmarshalled into a generic map, or ""
// if the user or its hash field is not present.
func existingUserHash(data map[string]interface{}, username string) string {
	user, ok := data[username].(map[interface{}]interface{})
	if !ok {
		return ""
	}
	hash, _ := user["hash"].(string)
	return hash
}

func applyUserHashes(internalUserData []byte, adminPassword []byte, adminHashOverride string, dashboardsUsername string, dashboardsPassword []byte, dashboardsHashOverride string) ([]byte, error) {
	// Use a generic map to preserve all users (including custom ones).
	// Only "admin" and the Dashboards user (dashboardsUsername) are modified;
	// all other entries (including _meta and any custom users) pass through
	// unchanged.
	var data map[string]interface{}
	if err := yaml.Unmarshal(internalUserData, &data); err != nil {
		return nil, err
	}

	// Update admin user.
	// NOTE: yaml.v2 deserializes nested mappings as map[interface{}]interface{}.
	// If migrating to yaml.v3, these assertions must change to map[string]interface{}.
	adminUser, ok := data["admin"].(map[interface{}]interface{})
	if !ok {
		return nil, fmt.Errorf("admin user not found or has invalid format")
	}

	var adminHash string
	if adminHashOverride != "" {
		adminHash = adminHashOverride
	} else {
		hashed, err := bcrypt.GenerateFromPassword(adminPassword, 12)
		if err != nil {
			return nil, err
		}
		adminHash = string(hashed)
	}
	adminUser["hash"] = adminHash

	if reserved, ok := adminUser["reserved"].(bool); !ok || !reserved {
		adminUser["reserved"] = true
	}

	// Ensure admin has "admin" backend role
	var backendRoles []string
	if roles, ok := adminUser["backend_roles"].([]interface{}); ok {
		for _, role := range roles {
			if roleStr, ok := role.(string); ok {
				backendRoles = append(backendRoles, roleStr)
			}
		}
	}
	if len(backendRoles) == 0 {
		backendRoles = []string{"admin"}
	} else {
		found := false
		for _, role := range backendRoles {
			if role == "admin" {
				found = true
				break
			}
		}
		if !found {
			backendRoles = append(backendRoles, "admin")
		}
	}
	adminUser["backend_roles"] = backendRoles

	// Update the Dashboards user (same yaml.v2 map type as above)
	kibanaUser, ok := data[dashboardsUsername].(map[interface{}]interface{})
	if !ok {
		// Create the Dashboards user if it doesn't exist
		kibanaUser = make(map[interface{}]interface{})
		data[dashboardsUsername] = kibanaUser
	}

	var dashboardsHash string
	if dashboardsHashOverride != "" {
		dashboardsHash = dashboardsHashOverride
	} else {
		hashed, err := bcrypt.GenerateFromPassword(dashboardsPassword, 12)
		if err != nil {
			return nil, err
		}
		dashboardsHash = string(hashed)
	}
	kibanaUser["hash"] = dashboardsHash

	if reserved, ok := kibanaUser["reserved"].(bool); !ok || !reserved {
		kibanaUser["reserved"] = true
	}

	if description, ok := kibanaUser["description"].(string); !ok || description == "" {
		kibanaUser["description"] = "Demo user for the OpenSearch Dashboards server"
	}

	// The bundled default ships a kibanaserver entry with hash: "". We used to
	// always overwrite that hash; with a custom Dashboards username it would
	// otherwise be applied as an empty hash, which OpenSearch can reject.
	if dashboardsUsername != "kibanaserver" {
		if leftover, ok := data["kibanaserver"].(map[interface{}]interface{}); ok {
			hash, _ := leftover["hash"].(string)
			if strings.TrimSpace(hash) == "" {
				delete(data, "kibanaserver")
			}
		}
	}

	// Marshal back to YAML, preserving all users (base + custom)
	modifiedYaml, err := yaml.Marshal(data)
	if err != nil {
		return nil, err
	}
	return modifiedYaml, nil
}

func UsernameAndPassword(k8sClient k8s.K8sClient, cr *opensearchv1.OpenSearchCluster) (string, string, error) {
	// Check if user provided AdminCredentialsSecret via Security.Config
	var secretName string
	if cr.Spec.Security != nil && cr.Spec.Security.Config != nil && cr.Spec.Security.Config.AdminCredentialsSecret.Name != "" {
		secretName = cr.Spec.Security.Config.AdminCredentialsSecret.Name
	} else {
		secretName = GeneratedAdminCredentialsSecretName(cr)
	}

	credentialsSecret, err := k8sClient.GetSecret(secretName, cr.Namespace)
	if err != nil {
		if k8serrors.IsNotFound(err) && secretName == GeneratedAdminCredentialsSecretName(cr) {
			credentialsSecretPtr, _, createErr := EnsureAdminCredentialsSecret(k8sClient, cr)
			if createErr != nil {
				return "", "", createErr
			}
			credentialsSecret = *credentialsSecretPtr
		} else {
			return "", "", err
		}
	}
	username, usernameExists := credentialsSecret.Data["username"]
	password, passwordExists := credentialsSecret.Data["password"]
	if !usernameExists || !passwordExists {
		return "", "", errors.New("username or password field missing")
	}
	return string(username), string(password), nil
}

func GetByDescriptionAndComponent(left opensearchv1.ComponentStatus, right opensearchv1.ComponentStatus) (opensearchv1.ComponentStatus, bool) {
	if left.Description == right.Description && left.Component == right.Component {
		return left, true
	}
	return right, false
}

func GetByComponent(left opensearchv1.ComponentStatus, right opensearchv1.ComponentStatus) (opensearchv1.ComponentStatus, bool) {
	if left.Component == right.Component {
		return left, true
	}
	return right, false
}

func MergeConfigs(left map[string]string, right map[string]string) map[string]string {
	result := make(map[string]string)
	for k, v := range left {
		result[k] = v
	}
	for k, v := range right {
		result[k] = v
	}
	return result
}

// Return the keys of the input map in sorted order
// Can be used if you want to iterate over a map but have a stable order
func SortedKeys(input map[string]string) []string {
	keys := make([]string, 0, len(input))
	for key := range input {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// SortedJsonKeys helps to sort JSON object keys
// E.g. if API returns unsorted JSON object like this: {"resp": {"b": "2", "a": "1"}}
// this function could sort it and return {"resp": {"a": "1", "b": "2"}}
// This is useful for comparing Opensearch CRD objects and API responses
func SortedJsonKeys(obj *apiextensionsv1.JSON) (*apiextensionsv1.JSON, error) {
	m := make(map[string]interface{})
	if err := json.Unmarshal(obj.Raw, &m); err != nil {
		return nil, err
	}
	rawBytes, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return &apiextensionsv1.JSON{Raw: rawBytes}, err
}

// ValidNodeRoles is the set of node pool roles the operator understands and renders into
// node.roles. Shared by the StatefulSet builder (which silently drops anything not on this
// list) and the validating webhook (which rejects it instead).
var ValidNodeRoles = []string{
	"master",
	"data",
	"data_content",
	"data_hot",
	"data_warm",
	"data_cold",
	"data_frozen",
	"ingest",
	"ml",
	"remote_cluster_client",
	"transform",
	"cluster_manager",
	"search",
	"warm",
}

func ResolveClusterManagerRole(ver string) string {
	masterRole := "master"
	osVer, err := version.NewVersion(ver)

	clusterManagerVer, _ := version.NewVersion("2.0.0")
	if err == nil && osVer.GreaterThanOrEqual(clusterManagerVer) {
		masterRole = "cluster_manager"
	}
	return masterRole
}

// Map any cluster roles that have changed between major OpenSearch versions
func MapClusterRole(role string, ver string) string {
	osVer, err := version.NewVersion(ver)
	if err != nil {
		return role
	}

	majorVersion := osVer.Segments()[0]
	roleMap := map[int]map[string]string{
		1: {
			"cluster_manager": "master",
		},
		2: {
			"master": "cluster_manager",
			"warm":   "search",
		},
		3: {
			"master": "cluster_manager",
		},
	}

	if mappedRole, ok := roleMap[majorVersion][role]; ok {
		return mappedRole
	}

	return role
}

func MapClusterRoles(roles []string, version string) []string {
	mapped_roles := []string{}
	for _, role := range roles {
		mapped_roles = append(mapped_roles, MapClusterRole(role, version))
	}
	return mapped_roles
}

// SearchCacheSizeSetting sizes the file cache of a warm node.
const SearchCacheSizeSetting = "node.search.cache.size"

var byteSizeUnits = []string{"kb", "k", "mb", "m", "gb", "g", "tb", "t", "pb", "p", "b"}

// ValidateSearchCacheSize accepts what OpenSearch's Node.calculateFileCacheSize accepts and
// later checks against the disk: a ratio or percentage above 0 and below 100%, or a whole,
// positive byte size with a unit.
func ValidateSearchCacheSize(value string) error {
	v := strings.ToLower(strings.TrimSpace(value))
	if percent, ok := strings.CutSuffix(v, "%"); ok {
		p, err := strconv.ParseFloat(strings.TrimSpace(percent), 64)
		if err != nil || !(p > 0 && p < 100) {
			return fmt.Errorf("%s '%s' must be a percentage above 0%% and below 100%%", SearchCacheSizeSetting, value)
		}
		return nil
	}
	if ratio, err := strconv.ParseFloat(v, 64); err == nil {
		if !(ratio > 0 && ratio < 1) {
			return fmt.Errorf("%s '%s' must be a byte size with a unit (such as 50gb) or a percentage (such as 80%%)", SearchCacheSizeSetting, value)
		}
		return nil
	}
	for _, unit := range byteSizeUnits {
		if number, ok := strings.CutSuffix(v, unit); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(number), 10, 64)
			if err != nil || n <= 0 {
				return fmt.Errorf("%s '%s' must be a positive whole number of %s", SearchCacheSizeSetting, value, unit)
			}
			return nil
		}
	}
	return fmt.Errorf("%s '%s' must be a byte size with a unit (such as 50gb) or a percentage (such as 80%%)", SearchCacheSizeSetting, value)
}

// Get leftSlice strings not in rightSlice
func DiffSlice(leftSlice, rightSlice []string) []string {
	// diff := []string{}
	var diff []string

	for _, leftSliceString := range leftSlice {
		if !ContainsString(rightSlice, leftSliceString) {
			diff = append(diff, leftSliceString)
		}
	}
	return diff
}

// ListPodsForNodePool returns all pods belonging to the given cluster and nodePool.
func ListPodsForNodePool(k8sClient k8s.K8sClient, cr *opensearchv1.OpenSearchCluster, nodePool *opensearchv1.NodePool) ([]corev1.Pod, error) {
	clusterReq, err := labels.NewRequirement(ClusterLabel, selection.Equals, []string{cr.Name})
	if err != nil {
		return nil, err
	}
	componentReq, err := labels.NewRequirement(NodePoolLabel, selection.Equals, []string{nodePool.Component})
	if err != nil {
		return nil, err
	}
	selector := labels.NewSelector()
	selector = selector.Add(*clusterReq, *componentReq)
	list, err := k8sClient.ListPods(&client.ListOptions{Namespace: cr.Namespace, LabelSelector: selector})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

// IsPodReady reports whether the pod's Ready condition is currently true.
func IsPodReady(pod corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// CountExistingPodsForNodePool returns the number of non-terminating pods for a node pool,
// regardless of readiness. emptyDir data survives in-place pod restarts while the pod exists.
func CountExistingPodsForNodePool(k8sClient k8s.K8sClient, cr *opensearchv1.OpenSearchCluster, nodePool *opensearchv1.NodePool) (int, error) {
	pods, err := ListPodsForNodePool(k8sClient, cr, nodePool)
	if err != nil {
		return 0, err
	}
	numExistingPods := 0
	for _, pod := range pods {
		if pod.DeletionTimestamp != nil {
			continue
		}
		numExistingPods++
	}
	return numExistingPods, nil
}

// Count the number of pods running and ready and not terminating for a given nodePool.
// A terminating pod counts against the result: it is still a cluster member on its way
// out, so a pool with one is not settled even when the ready count already matches
// spec.replicas (e.g. right after the scaler lowered the StatefulSet). Otherwise a
// rolling restart or upgrade could delete a second pod while the first is still leaving.
func CountRunningPodsForNodePool(k8sClient k8s.K8sClient, cr *opensearchv1.OpenSearchCluster, nodePool *opensearchv1.NodePool) (int, error) {
	pods, err := ListPodsForNodePool(k8sClient, cr, nodePool)
	if err != nil {
		return 0, err
	}
	numReadyPods := 0
	for _, pod := range pods {
		if pod.DeletionTimestamp != nil {
			numReadyPods--
			continue
		}
		if IsPodReady(pod) {
			numReadyPods++
		}
	}
	return max(numReadyPods, 0), nil
}

// ReadyReplicasForNodePool returns the number of ready replicas derived from the actual running pods.
func ReadyReplicasForNodePool(k8sClient k8s.K8sClient, cr *opensearchv1.OpenSearchCluster, nodePool *opensearchv1.NodePool) (int32, error) {
	numReadyPods, err := CountRunningPodsForNodePool(k8sClient, cr, nodePool)
	if err != nil {
		return 0, err
	}
	return int32(numReadyPods), nil
}

// Delete a STS with cascade=orphan and wait until it is actually deleted from the kubernetes API
func WaitForSTSDelete(ctx context.Context, k8sClient k8s.K8sClient, obj *appsv1.StatefulSet) error {
	cond := func(ctx context.Context) (bool, error) {
		_, err := k8sClient.GetStatefulSet(obj.Name, obj.Namespace)
		if k8serrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}
	if err := k8sClient.DeleteStatefulSet(obj, true); err != nil {
		return err
	}
	return wait.PollUntilContextTimeout(ctx, time.Second*updateStepTime, time.Second*stsUpdateWaitTime, true, cond)
}

// GetSTSForNodePool returns the corresponding sts for a given nodePool and cluster name
func GetSTSForNodePool(k8sClient k8s.K8sClient, nodePool opensearchv1.NodePool, clusterName, clusterNamespace string) (*appsv1.StatefulSet, error) {
	stsName := clusterName + "-" + nodePool.Component
	existing, err := k8sClient.GetStatefulSet(stsName, clusterNamespace)
	return &existing, err
}

// DeleteSTSForNodePool deletes the sts for the corresponding nodePool
func DeleteSTSForNodePool(ctx context.Context, k8sClient k8s.K8sClient, nodePool opensearchv1.NodePool, clusterName, clusterNamespace string) error {
	sts, err := GetSTSForNodePool(k8sClient, nodePool, clusterName, clusterNamespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	if err := k8sClient.DeleteStatefulSet(sts, false); err != nil {
		return err
	}

	// Wait for the STS to actually be deleted using context-aware polling
	return wait.PollUntilContextTimeout(ctx, time.Second*updateStepTime, time.Second*stsUpdateWaitTime, true,
		func(ctx context.Context) (bool, error) {
			_, err := k8sClient.GetStatefulSet(sts.Name, sts.Namespace)
			if k8serrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		},
	)
}

// DeleteSecurityUpdateJob deletes the securityconfig update job
func DeleteSecurityUpdateJob(k8sClient k8s.K8sClient, clusterName, clusterNamespace string) error {
	jobName := clusterName + "-securityconfig-update"
	job, err := k8sClient.GetJob(jobName, clusterNamespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	return k8sClient.DeleteJob(&job)
}

// dataRoles is the subset of ValidNodeRoles that makes a node hold shards, i.e. the
// roles OpenSearch counts in cluster health's number_of_data_nodes (every role whose
// DiscoveryNodeRole can contain data). Matching that set matters wherever the operator
// compares its own node count against the cluster's, and wherever "this pool holds
// data" decides whether a pod can be restarted or its storage lost.
var dataRoles = []string{
	"data",
	"data_content",
	"data_hot",
	"data_warm",
	"data_cold",
	"data_frozen",
	"search",
	"warm",
}

func HasDataRole(nodePool *opensearchv1.NodePool) bool {
	for _, role := range dataRoles {
		if ContainsString(nodePool.Roles, role) {
			return true
		}
	}
	return false
}

func HasManagerRole(nodePool *opensearchv1.NodePool) bool {
	return ContainsString(nodePool.Roles, "master") || ContainsString(nodePool.Roles, "cluster_manager")
}

// IsMasterStatefulSet returns true if the StatefulSet belongs to a master-eligible node pool.
// The opensearch.role label is checked first. User-supplied nodePool labels are merged
// after it and older StatefulSets may predate it, so the OpenSearch container's node.roles
// env is the fallback. When that container sets node.roles more than once, the last value
// wins, matching the kubelet. Other containers are ignored.
func IsMasterStatefulSet(sts appsv1.StatefulSet) bool {
	role := sts.Labels["opensearch.role"]
	if role == "master" || role == "cluster_manager" {
		return true
	}
	for _, container := range sts.Spec.Template.Spec.Containers {
		if container.Name != "opensearch" {
			continue
		}
		var roles string
		found := false
		for _, env := range container.Env {
			if env.Name == "node.roles" {
				roles = env.Value
				found = true
			}
		}
		if !found {
			continue
		}
		for _, r := range strings.Split(roles, ",") {
			r = strings.TrimSpace(r)
			if r == "master" || r == "cluster_manager" {
				return true
			}
		}
	}
	return false
}

func RemoveDuplicateStrings(strSlice []string) []string {
	allKeys := make(map[string]bool)
	list := []string{}
	for _, item := range strSlice {
		if _, value := allKeys[item]; !value {
			allKeys[item] = true
			list = append(list, item)
		}
	}
	return list
}

// Compares whether v1 is LessThan v2
func CompareVersions(v1 string, v2 string) bool {
	ver1, err := version.NewVersion(v1)
	ver2, _ := version.NewVersion(v2)
	return err == nil && ver1.LessThan(ver2)
}

func ComposePDB(cr *opensearchv1.OpenSearchCluster, nodepool *opensearchv1.NodePool) policyv1.PodDisruptionBudget {
	if cr == nil || nodepool == nil {
		return policyv1.PodDisruptionBudget{}
	}

	clusterName := cr.Name
	namespace := cr.Namespace
	component := nodepool.Component

	matchLabels := map[string]string{
		ClusterLabel:  clusterName,
		NodePoolLabel: component,
	}
	newpdb := policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{
			Name:      clusterName + "-" + component + "-pdb",
			Namespace: namespace,
		},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable:   nodepool.Pdb.MinAvailable,
			MaxUnavailable: nodepool.Pdb.MaxUnavailable,
			Selector: &metav1.LabelSelector{
				MatchLabels: matchLabels,
			},
		},
	}
	return newpdb
}

func AppendJvmHeapSizeSettings(jvm string, heapSizeSettings string) string {
	if strings.Contains(jvm, "Xms") || strings.Contains(jvm, "Xmx") {
		return jvm
	}
	if jvm == "" {
		return heapSizeSettings
	}
	return fmt.Sprintf("%s %s", jvm, heapSizeSettings)
}

func CalculateJvmHeapSizeSettings(memoryRequest *resource.Quantity) string {
	var memoryRequestMb int64 = 512
	if memoryRequest != nil && !memoryRequest.IsZero() {
		memoryRequestMb = ((memoryRequest.Value() / 2.0) / 1024.0) / 1024.0
	}
	// Set Java Heap size to half of the node pool memory request for both Xms and Xmx
	return fmt.Sprintf("-Xms%dM -Xmx%dM", memoryRequestMb, memoryRequestMb)
}

func IsUpgradeInProgress(status opensearchv1.ClusterStatus) bool {
	componentStatus := opensearchv1.ComponentStatus{
		Component: "Upgrader",
	}
	foundStatus := FindAllPartial(status.ComponentsStatus, componentStatus, GetByComponent)
	inProgress := false

	// check all statuses if any of the nodepools are still in progress or pending
	for i := 0; i < len(foundStatus); i++ {
		if foundStatus[i].Status != "Upgraded" && foundStatus[i].Status != "Finished" {
			inProgress = true
		}
	}

	return inProgress
}

func ReplicaHostName(currentSts appsv1.StatefulSet, repNum int32) string {
	return fmt.Sprintf("%s-%d", currentSts.Name, repNum)
}

func WorkingPodForRollingRestart(k8sClient k8s.K8sClient, sts *appsv1.StatefulSet) (string, error) {
	// If there are potentially mixed revisions we need to check each pod
	podWithOlderRevision, err := GetPodWithOlderRevision(k8sClient, sts)
	if err != nil {
		return "", err
	}
	if podWithOlderRevision != nil {
		return podWithOlderRevision.Name, nil
	}
	return "", errors.New("unable to calculate the working pod for rolling restart")
}

// stuckWaitingReasons are container waiting reasons a pod does not recover from on its own.
// A pod on a stale StatefulSet revision in one of these states is safe to delete because
// the StatefulSet recreates it from the current template (issue #1531).
var stuckWaitingReasons = map[string]bool{
	"CrashLoopBackOff": true,
	"ImagePullBackOff": true,
	"ErrImagePull":     true,
	"InvalidImageName": true,
}

// stuckRestartThreshold is the number of restarts a container that has not passed its startup
// probe must accumulate, with a recorded last-terminated state, before it is treated as stuck
// even though it never sits in one of stuckWaitingReasons. This catches a container that is
// repeatedly killed while Running-but-not-ready (e.g. by a failing startup probe) and immediately
// restarted, so kubelet only reports it as Waiting/CrashLoopBackOff for brief moments between
// attempts.
const stuckRestartThreshold = 3

// StuckContainerReason returns the reason the first non-ready container of the pod is
// stuck in a non-recoverable state, or "" if the pod is not stuck.
func StuckContainerReason(pod *corev1.Pod) string {
	for _, container := range pod.Status.ContainerStatuses {
		if container.Ready {
			continue
		}
		if container.State.Waiting != nil && stuckWaitingReasons[container.State.Waiting.Reason] {
			return container.State.Waiting.Reason
		}
		// Started is false while the current attempt has not passed its startup probe, and is reset
		// on every restart. Gating on it keeps the restart count from firing on a container that
		// did start up and only later went not-ready: restart count and last-terminated state stick
		// around from earlier restarts and would otherwise look identical to a kill loop.
		if container.Started != nil && !*container.Started &&
			container.RestartCount >= stuckRestartThreshold && container.LastTerminationState.Terminated != nil {
			return "RepeatedlyFailing"
		}
	}
	return ""
}

// DeleteStuckPodWithOlderRevision deletes a stuck pod (see StuckContainerReason) that is still on an
// older StatefulSet revision so the update can proceed. Returns the deleted pod name when a delete occurs.
func DeleteStuckPodWithOlderRevision(k8sClient k8s.K8sClient, sts *appsv1.StatefulSet) (string, error) {
	podWithOlderRevision, err := GetPodWithOlderRevision(k8sClient, sts)
	if err != nil {
		return "", err
	}
	if podWithOlderRevision == nil || StuckContainerReason(podWithOlderRevision) == "" {
		return "", nil
	}
	err = k8sClient.DeletePod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podWithOlderRevision.Name,
			Namespace: sts.Namespace,
		},
	})
	if err != nil {
		return "", err
	}
	return podWithOlderRevision.Name, nil
}

// StuckPods returns the pods in the StatefulSet that have a stuck container (see
// StuckContainerReason), keyed by pod name with the waiting reason as value.
func StuckPods(k8sClient k8s.K8sClient, sts *appsv1.StatefulSet) (map[string]string, error) {
	pods := map[string]string{}
	for i := int32(0); i < lo.FromPtrOr(sts.Spec.Replicas, 1); i++ {
		podName := ReplicaHostName(*sts, i)
		pod, err := k8sClient.GetPod(podName, sts.Namespace)
		if err != nil {
			return nil, err
		}
		if reason := StuckContainerReason(&pod); reason != "" {
			pods[pod.Name] = reason
		}
	}
	return pods, nil
}

// ClearUpgraderComponentStatuses removes all Upgrader entries from componentsStatus,
// including entries for node pools that no longer exist in the spec.
func ClearUpgraderComponentStatuses(statuses []opensearchv1.ComponentStatus) []opensearchv1.ComponentStatus {
	result := make([]opensearchv1.ComponentStatus, 0, len(statuses))
	for _, status := range statuses {
		if status.Component != "Upgrader" {
			result = append(result, status)
		}
	}
	return result
}

// StopComponent is the componentsStatus entry for spec.stopped. Its status is StopStatusWaiting
// while the stop waits for work in flight, and StopStatusStopped from the moment the stop takes
// effect until the cluster has been started again. A Stopped entry lists each node pool's
// replicas at the time of the stop in its conditions, as "<component>=<replicas>".
const (
	StopComponent     = "Stop"
	StopStatusWaiting = "Waiting"
	StopStatusStopped = "Stopped"
)

// NodePoolDataVolume describes the data volume the node pool's spec asks for: "pvc", "emptyDir",
// "hostPath:" and the path, or "" when it has none.
func NodePoolDataVolume(nodePool *opensearchv1.NodePool) string {
	persistence := nodePool.Persistence
	switch {
	case persistence == nil || persistence.PVC != nil:
		return "pvc"
	case persistence.HostPath != nil:
		return "hostPath:" + persistence.HostPath.Path
	case persistence.EmptyDir != nil:
		return "emptyDir"
	}
	return ""
}

// PodDataVolume describes the pod's data volume in the same way as NodePoolDataVolume.
func PodDataVolume(pod corev1.Pod) string {
	for _, volume := range pod.Spec.Volumes {
		if volume.Name != "data" {
			continue
		}
		switch {
		case volume.PersistentVolumeClaim != nil:
			return "pvc"
		case volume.HostPath != nil:
			return "hostPath:" + volume.HostPath.Path
		case volume.EmptyDir != nil:
			return "emptyDir"
		}
	}
	return ""
}

// IsStopInEffect reports whether the cluster has been stopped and not started again yet.
func IsStopInEffect(cluster *opensearchv1.OpenSearchCluster) bool {
	entry, found := FindFirstPartial(cluster.Status.ComponentsStatus, opensearchv1.ComponentStatus{Component: StopComponent}, GetByComponent)
	return found && entry.Status == StopStatusStopped
}

// stoppedPersistencePrefix marks the Stop entry's conditions that record a node pool's data
// volume, next to the ones that record its replicas.
const stoppedPersistencePrefix = "persistence:"

// StopConditions returns the conditions of the Stop entry, which record each node pool's replicas
// and data volume at the time the cluster is stopped.
func StopConditions(cluster *opensearchv1.OpenSearchCluster) []string {
	conditions := make([]string, 0, 2*len(cluster.Spec.NodePools))
	for i := range cluster.Spec.NodePools {
		nodePool := &cluster.Spec.NodePools[i]
		conditions = append(conditions,
			fmt.Sprintf("%s=%d", nodePool.Component, nodePool.Replicas),
			fmt.Sprintf("%s%s=%s", stoppedPersistencePrefix, nodePool.Component, NodePoolDataVolume(nodePool)))
	}
	return conditions
}

// StoppedReplicas returns each node pool's replicas at the time the cluster was stopped. The
// conditions that record data volumes don't parse as numbers, so they are left out.
func StoppedReplicas(cluster *opensearchv1.OpenSearchCluster) map[string]int32 {
	entry, _ := FindFirstPartial(cluster.Status.ComponentsStatus, opensearchv1.ComponentStatus{Component: StopComponent}, GetByComponent)
	replicas := map[string]int32{}
	for _, condition := range entry.Conditions {
		component, value, found := strings.Cut(condition, "=")
		if n, err := strconv.ParseInt(value, 10, 32); found && err == nil {
			replicas[component] = int32(n)
		}
	}
	return replicas
}

// StoppedPersistence returns each node pool's data volume (see NodePoolDataVolume) at the time
// the cluster was stopped.
func StoppedPersistence(cluster *opensearchv1.OpenSearchCluster) map[string]string {
	entry, _ := FindFirstPartial(cluster.Status.ComponentsStatus, opensearchv1.ComponentStatus{Component: StopComponent}, GetByComponent)
	volumes := map[string]string{}
	for _, condition := range entry.Conditions {
		if rest, ok := strings.CutPrefix(condition, stoppedPersistencePrefix); ok {
			if component, volume, found := strings.Cut(rest, "="); found {
				volumes[component] = volume
			}
		}
	}
	return volumes
}

// StartBlocker returns why a stopped cluster can't start, or "" if it can. A start goes straight
// back to the spec's replicas, without the scaler or the upgrader, so a node pool that was
// removed or shrunk while the cluster was stopped would lose its nodes without a drain, and a new
// version would come up as a full restart. A node pool whose persistence changed would start every
// node on a new data volume at once, without the data the cluster formed from. The webhook rejects
// these changes; this backs it when the webhook is disabled.
func StartBlocker(cluster *opensearchv1.OpenSearchCluster) string {
	if !IsStopInEffect(cluster) {
		return ""
	}
	if running := cluster.Status.Version; running != "" && running != cluster.Spec.General.Version {
		return fmt.Sprintf("general.version was changed from %s to %s while the cluster was stopped; set it back, start the cluster, then upgrade it", running, cluster.Spec.General.Version)
	}
	specReplicas := map[string]int32{}
	for _, nodePool := range cluster.Spec.NodePools {
		specReplicas[nodePool.Component] = nodePool.Replicas
	}
	stopped := StoppedReplicas(cluster)
	components := make([]string, 0, len(stopped))
	for component := range stopped {
		components = append(components, component)
	}
	sort.Strings(components)
	for _, component := range components {
		replicas, ok := specReplicas[component]
		if !ok {
			return fmt.Sprintf("node pool %s was removed while the cluster was stopped; add it back, start the cluster, then remove it", component)
		}
		if replicas < stopped[component] {
			return fmt.Sprintf("the replicas of node pool %s were lowered from %d to %d while the cluster was stopped; set them back, start the cluster, then scale it down", component, stopped[component], replicas)
		}
	}
	volumes := StoppedPersistence(cluster)
	for i := range cluster.Spec.NodePools {
		nodePool := &cluster.Spec.NodePools[i]
		if volume, ok := volumes[nodePool.Component]; ok && volume != NodePoolDataVolume(nodePool) {
			return fmt.Sprintf("the persistence of node pool %s was changed while the cluster was stopped; set it back, start the cluster, then change it", nodePool.Component)
		}
	}
	return ""
}

// IsClusterStopped reports whether the node pools and Dashboards are kept at zero pods: spec.stopped
// has taken effect, and it is still set or the cluster can't start.
func IsClusterStopped(cluster *opensearchv1.OpenSearchCluster) bool {
	return IsStopInEffect(cluster) && (cluster.Spec.Stopped || StartBlocker(cluster) != "")
}

// IsClusterStarting reports whether spec.stopped was cleared on a stopped cluster that can start
// and whose node pools have not been scaled back up yet.
func IsClusterStarting(cluster *opensearchv1.OpenSearchCluster) bool {
	return IsStopInEffect(cluster) && !cluster.Spec.Stopped && StartBlocker(cluster) == ""
}

// GetPodWithOlderRevision fetches the pod that is not having the updated revision.
func GetPodWithOlderRevision(k8sClient k8s.K8sClient, sts *appsv1.StatefulSet) (*corev1.Pod, error) {
	for i := int32(0); i < lo.FromPtrOr(sts.Spec.Replicas, 1); i++ {
		podName := ReplicaHostName(*sts, i)
		pod, err := k8sClient.GetPod(podName, sts.Namespace)
		if err != nil {
			return nil, err
		}
		podRevision, ok := pod.Labels[stsRevisionLabel]
		if !ok {
			return nil, fmt.Errorf("pod %s has no revision label", podName)
		}
		if podRevision != sts.Status.UpdateRevision {
			return &pod, nil
		}
	}
	return nil, nil
}

func GetDashboardsDeployment(k8sClient k8s.K8sClient, clusterName, clusterNamespace string) (*appsv1.Deployment, error) {
	deploy, err := k8sClient.GetDeployment(clusterName+"-dashboards", clusterNamespace)
	return &deploy, err
}

// DeleteDashboardsDeployment deletes the OSD deployment along with all its pods
func DeleteDashboardsDeployment(ctx context.Context, k8sClient k8s.K8sClient, clusterName, clusterNamespace string) error {
	deploy, err := GetDashboardsDeployment(k8sClient, clusterName, clusterNamespace)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	if err := k8sClient.DeleteDeployment(deploy, false); err != nil {
		return err
	}

	// Wait for Dashboards deploy to delete using context-aware polling
	return wait.PollUntilContextTimeout(ctx, time.Second*updateStepTime, time.Second*stsUpdateWaitTime, true,
		func(ctx context.Context) (bool, error) {
			_, err := k8sClient.GetDeployment(deploy.Name, clusterNamespace)
			if k8serrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		},
	)
}

func SafeClose(c io.Closer) {
	if err := c.Close(); err != nil {
		log.Println("SafeClose error:", err)
	}
}

// ResolveUidGid resolves the UID and GID using security context hierarchy
// Priority: securityContext.runAsUser/Group > podSecurityContext.runAsUser/Group > defaults (1000:1000)
func ResolveUidGid(cr *opensearchv1.OpenSearchCluster) (uid, gid int64) {
	uid = DefaultUID
	gid = DefaultGID

	if cr.Spec.General.SecurityContext != nil && cr.Spec.General.SecurityContext.RunAsUser != nil {
		uid = *cr.Spec.General.SecurityContext.RunAsUser
	} else if cr.Spec.General.PodSecurityContext != nil && cr.Spec.General.PodSecurityContext.RunAsUser != nil {
		uid = *cr.Spec.General.PodSecurityContext.RunAsUser
	}

	if cr.Spec.General.SecurityContext != nil && cr.Spec.General.SecurityContext.RunAsGroup != nil {
		gid = *cr.Spec.General.SecurityContext.RunAsGroup
	} else if cr.Spec.General.PodSecurityContext != nil && cr.Spec.General.PodSecurityContext.RunAsGroup != nil {
		gid = *cr.Spec.General.PodSecurityContext.RunAsGroup
	}

	return uid, gid
}

// GetChownCommand creates a chown command with the given UID, GID, and path
func GetChownCommand(uid, gid int64, path string) string {
	return fmt.Sprintf("chown -R %d:%d %s", uid, gid, path)
}

// GenComponentTemplateName generates the component template name from the resource
func GenComponentTemplateName(template *opensearchv1.OpensearchComponentTemplate) string {
	if template.Spec.Name != "" {
		return template.Spec.Name
	}
	return template.Name
}

// GenIndexTemplateName generates the index template name from the resource
func GenIndexTemplateName(template *opensearchv1.OpensearchIndexTemplate) string {
	if template.Spec.Name != "" {
		return template.Spec.Name
	}
	return template.Name
}

func DiscoverRandomAdminSecret(k8sClient k8s.K8sClient, cr *opensearchv1.OpenSearchCluster) (*corev1.Secret, error) {
	if cr.Spec.Security == nil || cr.Spec.Security.Config == nil {
		return nil, fmt.Errorf("security config is not defined")
	}
	if cr.Spec.Security.Config.AdminCredentialsSecret.Name != "" {
		return nil, fmt.Errorf("admin credentials secret managed by user")
	}
	secret, err := k8sClient.GetSecret(GeneratedAdminCredentialsSecretName(cr), cr.Namespace)
	return &secret, err
}

func DiscoverRandomContextSecret(k8sClient k8s.K8sClient, cr *opensearchv1.OpenSearchCluster) (*corev1.Secret, error) {
	secret, err := k8sClient.GetSecret(GeneratedSecurityConfigSecretName(cr), cr.Namespace)
	return &secret, err
}

// EnsureDashboardsCredentialsSecret ensures a credentials secret exists for Dashboards.
// It generates a separate password for Dashboards (not the admin password).
func EnsureDashboardsCredentialsSecret(k8sClient k8s.K8sClient, cr *opensearchv1.OpenSearchCluster) (*corev1.Secret, bool, error) {
	// Check if user provided OpensearchCredentialsSecret via Dashboards config
	if cr.Spec.Dashboards.OpensearchCredentialsSecret.Name != "" {
		secret, err := k8sClient.GetSecret(cr.Spec.Dashboards.OpensearchCredentialsSecret.Name, cr.Namespace)
		return &secret, false, err
	}

	// Always generate/administer the Dashboards credentials secret
	generatedName := GeneratedDashboardsCredentialsSecretName(cr)
	secret, err := k8sClient.GetSecret(generatedName, cr.Namespace)
	if err == nil {
		return &secret, true, nil
	}
	if !k8serrors.IsNotFound(err) {
		return nil, true, err
	}

	randomPassword := GenerateSecurePassword()
	// NOTE(joseb): we cannot set random password when security plugin is disabled.
	if !IsSecurityPluginEnabled(cr) {
		randomPassword = "kibanaserver"
	}

	dashboardsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      generatedName,
			Namespace: cr.Namespace,
		},
		StringData: map[string]string{
			"username": "kibanaserver",
			"password": randomPassword,
		},
	}
	if _, err := k8sClient.CreateSecret(dashboardsSecret); err != nil {
		return nil, true, err
	}

	createdSecret, err := k8sClient.GetSecret(generatedName, cr.Namespace)
	if err != nil {
		return nil, true, err
	}
	return &createdSecret, true, nil
}

func dashboardsCredentialsSecretName(cr *opensearchv1.OpenSearchCluster) string {
	if cr.Spec.Dashboards.OpensearchCredentialsSecret.Name != "" {
		return cr.Spec.Dashboards.OpensearchCredentialsSecret.Name
	}
	return GeneratedDashboardsCredentialsSecretName(cr)
}

// DashboardsUsername returns the username Dashboards authenticates to
// OpenSearch with, i.e. the "username" field of its credentials secret
// (custom or operator-generated), defaulting to "kibanaserver" if absent.
// This only reads an existing secret; it never creates one.
func DashboardsUsername(k8sClient k8s.K8sClient, cr *opensearchv1.OpenSearchCluster) (string, error) {
	secret, err := k8sClient.GetSecret(dashboardsCredentialsSecretName(cr), cr.Namespace)
	if err != nil {
		return "", err
	}
	if username := secret.Data["username"]; len(username) > 0 {
		return string(username), nil
	}
	return "kibanaserver", nil
}

// DashboardsUserMapped reports whether the Dashboards user is authorized by a
// roles_mapping.yml document: listed under any role's "users", or any of the
// user's backend_roles (from internal_users.yml) is listed under a role's
// backend_roles. Hosts-based mappings are not checked.
func DashboardsUserMapped(rolesMappingData, internalUsersData []byte, username string) (bool, error) {
	return RolesMappingAuthorizes(rolesMappingData, username, userBackendRoles(internalUsersData, username))
}

// RolesMappingAuthorizes reports whether username is listed under any role's
// "users", or any of backendRoles is listed under any role's "backend_roles".
func RolesMappingAuthorizes(rolesMappingData []byte, username string, backendRoles []string) (bool, error) {
	var data map[string]interface{}
	if err := yaml.Unmarshal(rolesMappingData, &data); err != nil {
		return false, err
	}
	backendWant := make(map[string]struct{}, len(backendRoles))
	for _, role := range backendRoles {
		if role != "" {
			backendWant[role] = struct{}{}
		}
	}
	for key, value := range data {
		if key == "_meta" {
			continue
		}
		role, ok := value.(map[interface{}]interface{})
		if !ok {
			continue
		}
		if users, ok := role["users"].([]interface{}); ok {
			for _, u := range users {
				if s, ok := u.(string); ok && s == username {
					return true, nil
				}
			}
		}
		if len(backendWant) == 0 {
			continue
		}
		mappedRoles, ok := role["backend_roles"].([]interface{})
		if !ok {
			continue
		}
		for _, br := range mappedRoles {
			if s, ok := br.(string); ok {
				if _, found := backendWant[s]; found {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

func userBackendRoles(internalUsersData []byte, username string) []string {
	if len(internalUsersData) == 0 || username == "" {
		return nil
	}
	var data map[string]interface{}
	if err := yaml.Unmarshal(internalUsersData, &data); err != nil {
		return nil
	}
	user, ok := data[username].(map[interface{}]interface{})
	if !ok {
		return nil
	}
	roles, ok := user["backend_roles"].([]interface{})
	if !ok {
		return nil
	}
	var out []string
	for _, role := range roles {
		if s, ok := role.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}
