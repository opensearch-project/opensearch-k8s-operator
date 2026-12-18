package builders

import (
	"fmt"
	"strings"

	opensearchv1 "github.com/opensearch-project/opensearch-k8s-operator/opensearch-operator/api/opensearch.org/v1"
	corev1 "k8s.io/api/core/v1"
)

const (
	truststoreVolumeName      = "truststore"
	truststoreInitMountPath   = "/tmp/truststore"
	trustedCertsInitMountPath = "/tmp/trusted-certs"
	truststoreFileName        = "cacerts"
)

// trustedCertificatesVolumeName names the volume of the i-th trusted certificate
// source. An index keeps the name a valid DNS label whatever the referenced name is.
func trustedCertificatesVolumeName(i int) string {
	return fmt.Sprintf("trusted-certs-%d", i)
}

// bootstrapTrustedCertificates returns the trusted certificates of the bootstrap
// pod: bootstrap.trustedCertificates if set, general.trustedCertificates otherwise.
func bootstrapTrustedCertificates(cr *opensearchv1.OpenSearchCluster) []opensearchv1.TrustedCertificate {
	if len(cr.Spec.Bootstrap.TrustedCertificates) > 0 {
		return cr.Spec.Bootstrap.TrustedCertificates
	}
	return cr.Spec.General.TrustedCertificates
}

// keytool -importcert only reads the first certificate of a file, so every PEM
// bundle is split and each certificate is imported under its own alias.
const truststoreInitScriptTemplate = `#!/usr/bin/env bash
set -euo pipefail

java_home=__JAVA_HOME__
truststore=__TRUSTSTORE__
cert_file="$(dirname "$truststore")/import.pem"

if [ ! -f "$java_home/lib/security/cacerts" ]; then
  echo "truststore: $java_home/lib/security/cacerts not found" >&2
  exit 1
fi
cp "$java_home/lib/security/cacerts" "$truststore"

count=0
for file in __CERTS_DIR__/*/*; do
  [ -f "$file" ] || continue
  src="$(basename "$(dirname "$file")")"
  key="$(basename "$file")"
  index=0
  in_cert=0
  pem=""
  while IFS= read -r line || [ -n "$line" ]; do
    line="${line%$'\r'}"
    line="${line#"${line%%[![:space:]]*}"}"
    line="${line%"${line##*[![:space:]]}"}"
    if [ "$line" = "-----BEGIN CERTIFICATE-----" ]; then
      in_cert=1
      pem=""
    fi
    if [ "$in_cert" -eq 1 ]; then
      pem+="$line"$'\n'
    fi
    if [ "$in_cert" -eq 1 ] && [ "$line" = "-----END CERTIFICATE-----" ]; then
      in_cert=0
      alias="opensearch-operator-$src-$key-$index"
      printf '%s' "$pem" > "$cert_file"
      echo "truststore: importing certificate $index of $src/$key as $alias"
      "$java_home/bin/keytool" -importcert -noprompt -keystore "$truststore" -storepass changeit -alias "$alias" -file "$cert_file"
      index=$((index + 1))
      count=$((count + 1))
    fi
  done < "$file"
done
rm -f "$cert_file"

if [ "$count" -eq 0 ]; then
  echo "truststore: no PEM certificates found in trustedCertificates" >&2
  exit 1
fi
echo "truststore: imported $count certificate(s)"
`

func truststoreInitScript(cr *opensearchv1.OpenSearchCluster) string {
	return strings.NewReplacer(
		"__JAVA_HOME__", fmt.Sprintf("%q", cr.Spec.General.GetOpenSearchHome()+"/jdk"),
		"__TRUSTSTORE__", fmt.Sprintf("%q", truststoreInitMountPath+"/"+truststoreFileName),
		"__CERTS_DIR__", trustedCertsInitMountPath,
	).Replace(truststoreInitScriptTemplate)
}

// trustedCertificatesTruststore builds the volumes, the OpenSearch container
// mount and the init container that add the given CA certificates to a copy of
// the image's JDK cacerts. The copy is mounted over cacerts alone, so the
// default CAs and the rest of jdk/lib/security stay in place and no JVM option
// is needed.
func trustedCertificatesTruststore(
	cr *opensearchv1.OpenSearchCluster,
	certs []opensearchv1.TrustedCertificate,
	image opensearchv1.ImageSpec,
	resources corev1.ResourceRequirements,
	securityContext *corev1.SecurityContext,
) ([]corev1.Volume, corev1.VolumeMount, corev1.Container) {
	volumes := []corev1.Volume{
		{
			Name:         truststoreVolumeName,
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		},
	}
	initMounts := []corev1.VolumeMount{
		{
			Name:      truststoreVolumeName,
			MountPath: truststoreInitMountPath,
		},
	}

	for i, cert := range certs {
		var source corev1.VolumeSource
		switch {
		case cert.Secret != nil:
			source.Secret = &corev1.SecretVolumeSource{
				SecretName: cert.Secret.Name,
				Items:      trustedCertificateItems(cert.Secret.Key),
			}
		case cert.ConfigMap != nil:
			source.ConfigMap = &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: cert.ConfigMap.Name},
				Items:                trustedCertificateItems(cert.ConfigMap.Key),
			}
		default:
			continue
		}

		name := trustedCertificatesVolumeName(i)
		volumes = append(volumes, corev1.Volume{Name: name, VolumeSource: source})
		initMounts = append(initMounts, corev1.VolumeMount{
			Name:      name,
			MountPath: fmt.Sprintf("%s/%d", trustedCertsInitMountPath, i),
			ReadOnly:  true,
		})
	}

	mount := corev1.VolumeMount{
		Name:      truststoreVolumeName,
		MountPath: cr.Spec.General.GetOpenSearchHome() + "/jdk/lib/security/" + truststoreFileName,
		SubPath:   truststoreFileName,
		ReadOnly:  true,
	}

	initContainer := corev1.Container{
		Name:            truststoreVolumeName,
		Image:           image.GetImage(),
		ImagePullPolicy: image.GetImagePullPolicy(),
		Resources:       resources,
		Command:         []string{"/bin/bash", "-c", truststoreInitScript(cr)},
		VolumeMounts:    initMounts,
		SecurityContext: securityContext,
	}

	return volumes, mount, initContainer
}

func trustedCertificateItems(key string) []corev1.KeyToPath {
	if key == "" {
		return nil
	}
	return []corev1.KeyToPath{{Key: key, Path: key}}
}
