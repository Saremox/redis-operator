package service_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	redisfailoverv1 "github.com/saremox/redis-operator/api/redisfailover/v1"
	"github.com/saremox/redis-operator/log"
	"github.com/saremox/redis-operator/metrics"
	mK8SService "github.com/saremox/redis-operator/mocks/service/k8s"
	rfservice "github.com/saremox/redis-operator/operator/redisfailover/service"
)

func TestRedisConfigMapExcludesPassword(t *testing.T) {
	assert := assert.New(t)

	rf := generateRF()
	rf.Spec.Auth = redisfailoverv1.AuthSettings{SecretPath: "my-redis-secret"}

	var cm *corev1.ConfigMap
	ms := &mK8SService.Services{}
	ms.On("CreateOrUpdateConfigMap", namespace, mock.Anything).Once().Run(func(args mock.Arguments) {
		cm = args.Get(1).(*corev1.ConfigMap)
	}).Return(nil)

	client := rfservice.NewRedisFailoverKubeClient(ms, log.Dummy, metrics.Dummy)
	err := client.EnsureRedisConfigMap(rf, nil, []metav1.OwnerReference{})

	require.NoError(t, err)
	for key, value := range cm.Data {
		assert.NotContains(value, "requirepass", "%s must not embed requirepass", key)
		assert.NotContains(value, "masterauth", "%s must not embed masterauth", key)
	}
}

func TestRedisCommandUsesEnvAuthWhenSecretConfigured(t *testing.T) {
	assert := assert.New(t)

	rf := generateRF()
	rf.Spec.Auth = redisfailoverv1.AuthSettings{SecretPath: "my-redis-secret"}

	var gotCommand []string
	ms := &mK8SService.Services{}
	ms.On("CreateOrUpdatePodDisruptionBudget", namespace, mock.Anything).Once().Return(nil, nil)
	// Unlike upstream dnse-tech, this fork's EnsureRedisStatefulset still
	// eagerly fetches the password for the liveness-probe/pinger ACL setup
	// (generateRedisStatefulSet embeds it into probe commands), even though
	// the redis command itself now sources REDIS_PASSWORD from the env.
	ms.On("GetSecret", namespace, "my-redis-secret").Once().Return(&corev1.Secret{
		Data: map[string][]byte{"password": []byte("pw1")},
	}, nil)
	ms.On("CreateOrUpdateStatefulSet", namespace, mock.Anything).Once().Run(func(args mock.Arguments) {
		gotCommand = args.Get(1).(*appsv1.StatefulSet).Spec.Template.Spec.Containers[0].Command
	}).Return(nil)

	client := rfservice.NewRedisFailoverKubeClient(ms, log.Dummy, metrics.Dummy)
	err := client.EnsureRedisStatefulset(rf, nil, []metav1.OwnerReference{})

	require.NoError(t, err)
	// This fork runs the instance manager as PID 1 instead of the shell
	// wrapper that upstream Saremox uses. The manager reads REDIS_PASSWORD
	// from the environment and writes requirepass and masterauth to a tmpfs
	// file that redis-server includes, so the password reaches no ConfigMap
	// and no command line. See cmd/instance/run.
	joined := strings.Join(gotCommand, " ")
	assert.Contains(joined, "redis-instance")
	assert.Contains(joined, "run")
	assert.Contains(joined, "--redis-conf")
	assert.NotContains(joined, "pw1", "the password must not appear in the pod command")
}

func TestRedisStatefulSetACLUsers(t *testing.T) {
	tests := []struct {
		name    string
		users   string
		wantErr string
	}{
		{name: "valid users", users: "user app on >x ~app:* +@read\n"},
		{name: "reserved user", users: "user default on nopass +@all\n", wantErr: `secret "my-acl": line 1: the operator configures user default itself`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rf := generateRF()
			rf.Spec.Auth = redisfailoverv1.AuthSettings{SecretPath: "my-redis-secret", ACLSecretPath: "my-acl"}

			var ss *appsv1.StatefulSet
			ms := &mK8SService.Services{}
			ms.On("CreateOrUpdatePodDisruptionBudget", namespace, mock.Anything).Once().Return(nil, nil)
			ms.On("GetSecret", namespace, "my-redis-secret").Once().Return(&corev1.Secret{
				Data: map[string][]byte{"password": []byte("pw1")},
			}, nil)
			ms.On("GetSecret", namespace, "my-acl").Once().Return(&corev1.Secret{
				Data: map[string][]byte{"users.acl": []byte(tt.users)},
			}, nil)
			ms.On("CreateOrUpdateStatefulSet", namespace, mock.Anything).Maybe().Run(func(args mock.Arguments) {
				ss = args.Get(1).(*appsv1.StatefulSet)
			}).Return(nil)

			client := rfservice.NewRedisFailoverKubeClient(ms, log.Dummy, metrics.Dummy)
			err := client.EnsureRedisStatefulset(rf, nil, []metav1.OwnerReference{})

			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				assert.Nil(t, ss, "a bad users file must not restart the pods")
				return
			}
			require.NoError(t, err)
			pod := ss.Spec.Template
			assert.NotEmpty(t, pod.Annotations["redisfailovers.databases.spotahome.com/acl-checksum"])
			joined := strings.Join(pod.Spec.Containers[0].Command, " ")
			assert.Contains(t, joined, "--auth-file /redis-auth/auth.conf")
			assert.Contains(t, joined, "--acl-users-file /redis-acl/users.acl")
			assert.Contains(t, pod.Spec.Volumes, corev1.Volume{
				Name:         "redis-acl",
				VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "my-acl"}},
			})
		})
	}
}
