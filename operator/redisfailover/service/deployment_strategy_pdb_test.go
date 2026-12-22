package service_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/saremox/redis-operator/log"
	"github.com/saremox/redis-operator/metrics"
	mK8SService "github.com/saremox/redis-operator/mocks/service/k8s"
	rfservice "github.com/saremox/redis-operator/operator/redisfailover/service"
)

func TestSentinelDeploymentStrategy(t *testing.T) {
	assert := assert.New(t)

	maxSurge := intstr.FromInt32(1)
	maxUnavailable := intstr.FromInt32(0)
	strategy := appsv1.DeploymentStrategy{
		Type: appsv1.RollingUpdateDeploymentStrategyType,
		RollingUpdate: &appsv1.RollingUpdateDeployment{
			MaxSurge:       &maxSurge,
			MaxUnavailable: &maxUnavailable,
		},
	}

	rf := generateRF()
	rf.Spec.Sentinel.Strategy = strategy

	var gotStrategy appsv1.DeploymentStrategy
	ms := &mK8SService.Services{}
	ms.On("CreateOrUpdatePodDisruptionBudget", namespace, mock.Anything).Once().Return(nil, nil)
	ms.On("CreateOrUpdateServiceAccount", namespace, mock.Anything).Once().Return(nil)
	noSentinelWorkloads(ms)
	ms.On("CreateOrUpdateDeployment", namespace, mock.Anything).Once().Run(func(args mock.Arguments) {
		gotStrategy = args.Get(1).(*appsv1.Deployment).Spec.Strategy
	}).Return(nil)

	client := rfservice.NewRedisFailoverKubeClient(ms, log.Dummy, metrics.Dummy)
	err := client.EnsureSentinelWorkload(rf, nil, []metav1.OwnerReference{})

	require.NoError(t, err)
	assert.Equal(strategy, gotStrategy)
}

func TestPodDisruptionBudgetMinAvailableOverride(t *testing.T) {
	tests := []struct {
		name        string
		override    *intstr.IntOrString
		redisReplic int32
		expected    intstr.IntOrString
	}{
		{
			name:        "default with >2 replicas is 2",
			override:    nil,
			redisReplic: 3,
			expected:    intstr.FromInt32(2),
		},
		{
			name:        "default with <=2 replicas is 1",
			override:    nil,
			redisReplic: 2,
			expected:    intstr.FromInt32(1),
		},
		{
			name:        "explicit override wins",
			override:    new(intstr.FromString("60%")),
			redisReplic: 3,
			expected:    intstr.FromString("60%"),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)

			rf := generateRF()
			rf.Spec.Redis.Replicas = test.redisReplic
			rf.Spec.Redis.PodDisruptionBudgetMinAvailable = test.override

			var gotMinAvailable *intstr.IntOrString
			ms := &mK8SService.Services{}
			ms.On("CreateOrUpdatePodDisruptionBudget", namespace, mock.Anything).Once().Run(func(args mock.Arguments) {
				gotMinAvailable = args.Get(1).(*policyv1.PodDisruptionBudget).Spec.MinAvailable
			}).Return(nil)
			ms.On("CreateOrUpdateStatefulSet", namespace, mock.Anything).Once().Return(nil)

			client := rfservice.NewRedisFailoverKubeClient(ms, log.Dummy, metrics.Dummy)
			err := client.EnsureRedisStatefulset(rf, nil, []metav1.OwnerReference{})

			require.NoError(t, err)
			assert.NotNil(gotMinAvailable)
			assert.Equal(test.expected, *gotMinAvailable)
		})
	}
}

func TestSentinelPodDisruptionBudgetMinAvailable(t *testing.T) {
	tests := []struct {
		name     string
		replicas int32
		override *intstr.IntOrString
		expected intstr.IntOrString
	}{
		{name: "defaults from the sentinel replicas, not the redis ones", replicas: 2, expected: intstr.FromInt32(1)},
		{name: "one replica", replicas: 1, expected: intstr.FromInt32(1)},
		{name: "quorum of 3 replicas", replicas: 3, expected: intstr.FromInt32(2)},
		{name: "quorum of 4 replicas", replicas: 4, expected: intstr.FromInt32(3)},
		{name: "quorum of 5 replicas", replicas: 5, expected: intstr.FromInt32(3)},
		{name: "quorum of 7 replicas", replicas: 7, expected: intstr.FromInt32(4)},
		{name: "explicit override wins", replicas: 5, override: new(intstr.FromString("60%")), expected: intstr.FromString("60%")},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)

			rf := generateRF()
			rf.Spec.Redis.Replicas = 5
			rf.Spec.Sentinel.Replicas = test.replicas
			rf.Spec.Sentinel.PodDisruptionBudgetMinAvailable = test.override

			var gotMinAvailable *intstr.IntOrString
			ms := &mK8SService.Services{}
			ms.On("CreateOrUpdatePodDisruptionBudget", namespace, mock.Anything).Once().Run(func(args mock.Arguments) {
				gotMinAvailable = args.Get(1).(*policyv1.PodDisruptionBudget).Spec.MinAvailable
			}).Return(nil)
			ms.On("CreateOrUpdateServiceAccount", namespace, mock.Anything).Once().Return(nil)
			noSentinelWorkloads(ms)
			ms.On("CreateOrUpdateDeployment", namespace, mock.Anything).Once().Return(nil)

			client := rfservice.NewRedisFailoverKubeClient(ms, log.Dummy, metrics.Dummy)
			require.NoError(t, client.EnsureSentinelWorkload(rf, nil, []metav1.OwnerReference{}))

			if assert.NotNil(gotMinAvailable) {
				assert.Equal(test.expected, *gotMinAvailable)
			}
		})
	}
}

func TestEnsurePodDisruptionBudgetError(t *testing.T) {
	tests := []struct {
		name   string
		ensure func(*rfservice.RedisFailoverKubeClient) error
	}{
		{name: "sentinel", ensure: func(c *rfservice.RedisFailoverKubeClient) error {
			return c.EnsureSentinelWorkload(generateRF(), nil, []metav1.OwnerReference{})
		}},
		{name: "redis", ensure: func(c *rfservice.RedisFailoverKubeClient) error {
			return c.EnsureRedisStatefulset(generateRF(), nil, []metav1.OwnerReference{})
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			wantErr := errors.New("pdb failed")
			ms := &mK8SService.Services{}
			ms.On("CreateOrUpdatePodDisruptionBudget", namespace, mock.Anything).Once().Return(wantErr)

			err := test.ensure(rfservice.NewRedisFailoverKubeClient(ms, log.Dummy, metrics.Dummy))

			require.ErrorIs(t, err, wantErr)
			ms.AssertExpectations(t)
		})
	}
}
