package service

import (
	"fmt"
	"os"
	"path"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"

	redisfailoverv1 "github.com/saremox/redis-operator/api/redisfailover/v1"
	"github.com/saremox/redis-operator/service/k8s"
	"github.com/saremox/redis-operator/version"
)

// This file holds what this fork adds to the Redis pods of upstream
// Saremox/redis-operator: the instance manager. It is in a file of its own, so
// that a merge of upstream keeps the fork delta in one place.
//
// An init container runs the redis-instance binary of the operator image,
// which copies itself to an emptyDir volume. The Redis container then runs
// that copy as PID 1 with
// redis-server as its child. The manager removes the old RDB tempfiles before
// Redis starts, so this fork needs no rdb-tempfile-cleanup init container. It
// also serves the health endpoints that the liveness and the readiness probes
// use, so these probes start no process in the Redis container.
const (
	instanceManagerVolumeName  = "instance-manager"
	instanceManagerMountPath   = "/controller"
	instanceManagerBinaryName  = "redis-instance"
	instanceManagerHealthPort  = 8080
	instanceManagerHealthzPath = "/healthz"
	instanceManagerReadyzPath  = "/readyz"

	redisAuthVolumeName = "redis-auth"
	redisAuthFile       = "/redis-auth/auth.conf"
	redisACLVolumeName  = "redis-acl"
	redisACLMountPath   = "/redis-acl"
)

// instanceManagerEnabled reports whether the Redis pods run the instance
// manager. A custom redis.command replaces the manager in the Redis container,
// so nothing would serve the HTTP probes. Such a pod keeps the exec probes and
// the rdb-tempfile-cleanup init container.
func instanceManagerEnabled(rf *redisfailoverv1.RedisFailover) bool {
	return len(rf.Spec.Redis.Command) == 0
}

// operatorImageVar holds the image of the operator itself, and
// operatorPullPolicyVar the policy that pulled it. The Deployment sets both
// to what it runs.
const (
	operatorImageVar      = "OPERATOR_IMAGE"
	operatorPullPolicyVar = "OPERATOR_IMAGE_PULL_POLICY"
)

// instanceManagerPullPolicy returns the pull policy of the init container.
// The init container runs the operator image, so the Redis pull policy does
// not describe it, and an image that is loaded into the node and never
// published cannot be pulled at all. Without the variable the behaviour does
// not change.
func instanceManagerPullPolicy(rf *redisfailoverv1.RedisFailover) corev1.PullPolicy {
	if policy := os.Getenv(operatorPullPolicyVar); policy != "" {
		return corev1.PullPolicy(policy)
	}
	return pullPolicy(rf.Spec.Redis.ImagePullPolicy)
}

// getInstanceManagerImage returns the image that holds the redis-instance
// binary.
//
// The init container pulls this image at run time, so a constant can only
// name an image that is already published. That makes the operator's own new
// code unreachable until the next release, and it makes CI test the previous
// release instead of the build under test. The operator therefore uses its
// own image, which the Deployment gives it in OPERATOR_IMAGE.
//
// spec.redis.instanceManagerImage wins over both, for a user who wants a
// different build in the Redis pods than in the operator.
func getInstanceManagerImage(rf *redisfailoverv1.RedisFailover) string {
	if rf.Spec.Redis.InstanceManagerImage != "" {
		return rf.Spec.Redis.InstanceManagerImage
	}
	if image := os.Getenv(operatorImageVar); image != "" {
		return image
	}
	return defaultInstanceManagerImage()
}

// defaultInstanceManagerImage is the release image of this operator build.
func defaultInstanceManagerImage() string {
	return redisfailoverv1.DefaultInstanceManagerRepository + ":" + version.Version
}

// instanceManagerPort is the container port of the health server.
func instanceManagerPort() corev1.ContainerPort {
	return corev1.ContainerPort{
		Name:          "health",
		ContainerPort: instanceManagerHealthPort,
		Protocol:      corev1.ProtocolTCP,
	}
}

// instanceManagerLivenessProbe asks the health server whether Redis answers.
// An HTTP probe starts no process, so it also works when the node has little
// memory left.
func instanceManagerLivenessProbe() *corev1.Probe {
	return &corev1.Probe{
		InitialDelaySeconds: graceTime,
		TimeoutSeconds:      5,
		FailureThreshold:    6,
		PeriodSeconds:       15,
		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{
				Path: instanceManagerHealthzPath,
				Port: intstr.FromInt32(instanceManagerHealthPort),
			},
		},
	}
}

// instanceManagerReadinessProbe asks the health server whether Redis can take
// the traffic: it does not load its dataset, it does not sync, and a replica
// has its link to the master.
func instanceManagerReadinessProbe() *corev1.Probe {
	return &corev1.Probe{
		InitialDelaySeconds: graceTime,
		TimeoutSeconds:      5,
		PeriodSeconds:       10,
		FailureThreshold:    3,
		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{
				Path: instanceManagerReadyzPath,
				Port: intstr.FromInt32(instanceManagerHealthPort),
			},
		},
	}
}

// instanceManagerCommand starts the manager. The password is in no ConfigMap
// and in no pod command: the manager reads REDIS_PASSWORD from its
// environment and writes requirepass and masterauth to the auth file, which
// redis-server includes. An argument of redis-server would show the password
// in /proc/<pid>/cmdline to each process in the pod.
//
// The flags carry what ready.sh and the probes of the pod would otherwise
// hold: the Redis port and the window in which a replica stays ready after
// it lost its master.
//
// The manager gets no shutdown timeout, so it sends no SIGKILL of its own.
// The kubelet ends the pod at terminationGracePeriodSeconds, and a stop-time
// save then keeps its whole window.
func instanceManagerCommand(rf *redisfailoverv1.RedisFailover) []string {
	cmd := []string{
		fmt.Sprintf("%s/%s", instanceManagerMountPath, instanceManagerBinaryName),
		"run",
		"--redis-conf", fmt.Sprintf("/redis/%s", redisConfigFileName),
		"--redis-port", strconv.Itoa(int(rf.Spec.Redis.Port)),
		"--max-link-down", fmt.Sprintf("%ds", redisReadinessMaxLinkDownSeconds(rf)),
	}
	if rf.Spec.Auth.SecretPath != "" {
		cmd = append(cmd, "--auth-file", redisAuthFile)
	}
	if rf.Spec.Auth.ACLSecretPath != "" {
		cmd = append(cmd, "--acl-users-file", redisACLMountPath+"/"+k8s.RedisACLUsersKey)
	}
	return cmd
}

// redisAuthVolumes returns the volumes of the auth file and of the ACL
// users. The auth file is on a tmpfs, so the password is never on a disk.
func redisAuthVolumes(rf *redisfailoverv1.RedisFailover) []corev1.Volume {
	var volumes []corev1.Volume
	if rf.Spec.Auth.SecretPath != "" {
		volumes = append(volumes, corev1.Volume{
			Name: redisAuthVolumeName,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{
					Medium:    corev1.StorageMediumMemory,
					SizeLimit: new(resource.MustParse("1Mi")),
				},
			},
		})
	}
	if rf.Spec.Auth.ACLSecretPath != "" {
		volumes = append(volumes, corev1.Volume{
			Name: redisACLVolumeName,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{SecretName: rf.Spec.Auth.ACLSecretPath},
			},
		})
	}
	return volumes
}

// redisAuthVolumeMounts mounts the volumes of redisAuthVolumes.
func redisAuthVolumeMounts(rf *redisfailoverv1.RedisFailover) []corev1.VolumeMount {
	var mounts []corev1.VolumeMount
	if rf.Spec.Auth.SecretPath != "" {
		mounts = append(mounts, corev1.VolumeMount{Name: redisAuthVolumeName, MountPath: path.Dir(redisAuthFile)})
	}
	if rf.Spec.Auth.ACLSecretPath != "" {
		mounts = append(mounts, corev1.VolumeMount{Name: redisACLVolumeName, MountPath: redisACLMountPath, ReadOnly: true})
	}
	return mounts
}

// instanceManagerVolume is the emptyDir volume that holds the binary between
// the init container and the Redis container.
func instanceManagerVolume() corev1.Volume {
	return corev1.Volume{
		Name: instanceManagerVolumeName,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	}
}

// instanceManagerVolumeMount mounts that volume in a container.
func instanceManagerVolumeMount() corev1.VolumeMount {
	return corev1.VolumeMount{
		Name:      instanceManagerVolumeName,
		MountPath: instanceManagerMountPath,
	}
}

// createInstanceManagerInitContainer puts the redis-instance binary of the
// operator image on the shared volume. The binary copies itself, with its own
// bootstrap subcommand, so the operator image needs no shell and no cp and can
// stay the distroless image that upstream uses.
func createInstanceManagerInitContainer(rf *redisfailoverv1.RedisFailover) corev1.Container {
	return corev1.Container{
		Name:            "instance-manager-init",
		Image:           getInstanceManagerImage(rf),
		ImagePullPolicy: instanceManagerPullPolicy(rf),
		// The same context as the rdb-tempfile-cleanup container that this one
		// replaces, and it honours spec.redis.containerSecurityContext in the
		// same way. The copy goes to the mounted volume and not to the root
		// filesystem, so readOnlyRootFilesystem holds.
		SecurityContext: getContainerSecurityContext(rf.Spec.Redis.ContainerSecurityContext),
		Command: []string{
			fmt.Sprintf("/usr/local/bin/%s", instanceManagerBinaryName),
			"bootstrap",
			fmt.Sprintf("%s/%s", instanceManagerMountPath, instanceManagerBinaryName),
		},
		VolumeMounts: []corev1.VolumeMount{instanceManagerVolumeMount()},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10m"),
				corev1.ResourceMemory: resource.MustParse("16Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("100m"),
				corev1.ResourceMemory: resource.MustParse("64Mi"),
			},
		},
	}
}
