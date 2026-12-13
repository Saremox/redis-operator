package service

import (
	corev1 "k8s.io/api/core/v1"

	redisfailoverv1 "github.com/saremox/redis-operator/api/redisfailover/v1"
	"github.com/saremox/redis-operator/operator/redisfailover/util"
)

const (
	// sentinelAuthSecretChecksumAnnotation holds an HMAC of the Sentinel
	// password on the Sentinel pod template. A Sentinel reads requirepass only
	// at start, so a new password restarts the Sentinel pods.
	sentinelAuthSecretChecksumAnnotation = "redisfailovers.databases.spotahome.com/sentinel-secret-checksum"
	sentinelAuthVolumeName               = "sentinel-auth"
	sentinelAuthMountPath                = "/sentinel-auth"
	// sentinelPasswordFile is the path of the Sentinel password in a Redis pod.
	sentinelPasswordFile = sentinelAuthMountPath + "/password"
)

// sentinelPasswordSecretKey returns the Secret key of the Sentinel password,
// or nil without sentinel.auth.secretPath.
func sentinelPasswordSecretKey(rf *redisfailoverv1.RedisFailover) *corev1.SecretKeySelector {
	if rf.Spec.Sentinel.Auth.SecretPath == "" {
		return nil
	}
	return &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: rf.Spec.Sentinel.Auth.SecretPath},
		Key:                  "password",
	}
}

// sentinelPasswordEnv returns an env var with the Sentinel password, or no
// env var when the user already set name or without sentinel.auth.secretPath.
func sentinelPasswordEnv(rf *redisfailoverv1.RedisFailover, name string, userEnv []corev1.EnvVar) []corev1.EnvVar {
	ref := sentinelPasswordSecretKey(rf)
	if ref == nil || envExists(userEnv, name) {
		return nil
	}
	return []corev1.EnvVar{{Name: name, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: ref}}}
}

// sentinelConfigCopyScript copies sentinel.conf and adds requirepass from
// SENTINEL_PASSWORD. The password stays out of the ConfigMap and out of the
// command line of redis-server, where ps shows it. sentinel.conf takes a
// quoted value with \\ and \" escapes.
const sentinelConfigCopyScript = `set -e
cp /redis/%[1]s /redis-writable/%[1]s
pw=$(printf '%%s' "$SENTINEL_PASSWORD" | sed 's/[\\"]/\\&/g')
printf 'requirepass "%%s"\n' "$pw" >> /redis-writable/%[1]s
`

// setSentinelAuthChecksum puts the checksum of password on the Sentinel pod
// template. Without sentinel.auth.secretPath the template stays as it was.
func setSentinelAuthChecksum(rf *redisfailoverv1.RedisFailover, template *corev1.PodTemplateSpec, password string) {
	if rf.Spec.Sentinel.Auth.SecretPath == "" {
		return
	}
	template.Annotations = util.MergeAnnotations(template.Annotations, map[string]string{
		sentinelAuthSecretChecksumAnnotation: redisAuthSecretChecksum(rf, password),
	})
}

// redisSentinelAuth reports whether the Redis pods mount the Sentinel
// password for the preStop script. The test is SentinelEnabled, as in
// redisLifecycle, so a bootstrap does not change the pod template.
func redisSentinelAuth(rf *redisfailoverv1.RedisFailover) bool {
	return rf.SentinelEnabled() && rf.Spec.Sentinel.Auth.SecretPath != ""
}

// The Redis pods read the Sentinel password from a Secret volume, not from an
// env var. The kubelet updates the file when the Secret changes, so a new
// Sentinel password needs no restart of the Redis pods.
func redisSentinelAuthVolume(rf *redisfailoverv1.RedisFailover) corev1.Volume {
	return corev1.Volume{
		Name: sentinelAuthVolumeName,
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName: rf.Spec.Sentinel.Auth.SecretPath,
				Items:      []corev1.KeyToPath{{Key: "password", Path: "password"}},
			},
		},
	}
}

func redisSentinelAuthVolumeMount() corev1.VolumeMount {
	return corev1.VolumeMount{Name: sentinelAuthVolumeName, MountPath: sentinelAuthMountPath, ReadOnly: true}
}
