package service_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	redisfailoverv1 "github.com/saremox/redis-operator/api/redisfailover/v1"
	"github.com/saremox/redis-operator/log"
	"github.com/saremox/redis-operator/metrics"
	mK8SService "github.com/saremox/redis-operator/mocks/service/k8s"
	mRedisService "github.com/saremox/redis-operator/mocks/service/redis"
	rfservice "github.com/saremox/redis-operator/operator/redisfailover/service"
)

// TestSentinelCallsReturnTheSentinelSecretError shows that no Sentinel call
// goes out without the Sentinel password: an unreadable Secret stops each
// check and heal step before it talks to a Sentinel.
func TestSentinelCallsReturnTheSentinelSecretError(t *testing.T) {
	type call func(c *rfservice.RedisFailoverChecker, h *rfservice.RedisFailoverHealer, rf *redisfailoverv1.RedisFailover) error
	tests := map[string]call{
		"CheckSentinelNumberInMemory": func(c *rfservice.RedisFailoverChecker, _ *rfservice.RedisFailoverHealer, rf *redisfailoverv1.RedisFailover) error {
			return c.CheckSentinelNumberInMemory("1.1.1.1", rf)
		},
		"CheckSentinelsCannotFailover": func(c *rfservice.RedisFailoverChecker, _ *rfservice.RedisFailoverHealer, rf *redisfailoverv1.RedisFailover) error {
			_, err := c.CheckSentinelsCannotFailover(rf)
			return err
		},
		"CheckSentinelQuorum": func(c *rfservice.RedisFailoverChecker, _ *rfservice.RedisFailoverHealer, rf *redisfailoverv1.RedisFailover) error {
			_, err := c.CheckSentinelQuorum(rf)
			return err
		},
		"CheckSentinelSlavesNumberInMemory": func(c *rfservice.RedisFailoverChecker, _ *rfservice.RedisFailoverHealer, rf *redisfailoverv1.RedisFailover) error {
			return c.CheckSentinelSlavesNumberInMemory("1.1.1.1", rf)
		},
		"CheckSentinelSlavesNumberQuorumInMemory": func(c *rfservice.RedisFailoverChecker, _ *rfservice.RedisFailoverHealer, rf *redisfailoverv1.RedisFailover) error {
			return c.CheckSentinelSlavesNumberQuorumInMemory("1.1.1.1", rf)
		},
		"CheckSentinelMonitor": func(c *rfservice.RedisFailoverChecker, _ *rfservice.RedisFailoverHealer, rf *redisfailoverv1.RedisFailover) error {
			return c.CheckSentinelMonitor("1.1.1.1", rf, "2.2.2.2")
		},
		"GetSentinelFailover": func(c *rfservice.RedisFailoverChecker, _ *rfservice.RedisFailoverHealer, rf *redisfailoverv1.RedisFailover) error {
			_, err := c.GetSentinelFailover("1.1.1.1", rf)
			return err
		},
		"GetSentinelMasterIPs": func(c *rfservice.RedisFailoverChecker, _ *rfservice.RedisFailoverHealer, rf *redisfailoverv1.RedisFailover) error {
			_, err := c.GetSentinelMasterIPs(rf)
			return err
		},
		"GetUnknownSentinelAddrs": func(c *rfservice.RedisFailoverChecker, _ *rfservice.RedisFailoverHealer, rf *redisfailoverv1.RedisFailover) error {
			_, err := c.GetUnknownSentinelAddrs(rf)
			return err
		},
		"NewSentinelMonitor": func(_ *rfservice.RedisFailoverChecker, h *rfservice.RedisFailoverHealer, rf *redisfailoverv1.RedisFailover) error {
			return h.NewSentinelMonitor("1.1.1.1", "2.2.2.2", rf)
		},
		"NewSentinelMonitorWithPort": func(_ *rfservice.RedisFailoverChecker, h *rfservice.RedisFailoverHealer, rf *redisfailoverv1.RedisFailover) error {
			return h.NewSentinelMonitorWithPort("1.1.1.1", "2.2.2.2", "6379", rf)
		},
		"RestoreSentinel": func(_ *rfservice.RedisFailoverChecker, h *rfservice.RedisFailoverHealer, rf *redisfailoverv1.RedisFailover) error {
			return h.RestoreSentinel("1.1.1.1", rf)
		},
		"SetSentinelCustomConfig": func(_ *rfservice.RedisFailoverChecker, h *rfservice.RedisFailoverHealer, rf *redisfailoverv1.RedisFailover) error {
			return h.SetSentinelCustomConfig("1.1.1.1", rf)
		},
		"ApplySentinelPassword": func(_ *rfservice.RedisFailoverChecker, h *rfservice.RedisFailoverHealer, rf *redisfailoverv1.RedisFailover) error {
			_, err := h.ApplySentinelPassword(rf, "redis-pass")
			return err
		},
	}
	running := func(ip string) corev1.Pod {
		return corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ip}}
	}
	for name, run := range tests {
		t.Run(name, func(t *testing.T) {
			rf := generateRF()
			rf.Spec.Sentinel.Enabled = new(true)
			rf.Spec.Sentinel.Auth.SecretPath = "sentinel-secret"
			secretErr := errors.New("secret unavailable")
			ms := &mK8SService.Services{}
			ms.On("GetSentinelPods", namespace, mock.Anything).Maybe().Return(&corev1.PodList{Items: []corev1.Pod{running("1.1.1.1"), running("1.1.1.2"), running("1.1.1.3")}}, nil)
			ms.On("GetStatefulSetPods", namespace, mock.Anything).Maybe().Return(&corev1.PodList{}, nil)
			ms.On("GetSecret", namespace, "sentinel-secret").Once().Return(nil, secretErr)
			mr := &mRedisService.Client{}
			c := rfservice.NewRedisFailoverChecker(ms, mr, log.DummyLogger{}, metrics.Dummy)
			h := rfservice.NewRedisFailoverHealer(ms, mr, log.DummyLogger{})

			require.ErrorIs(t, run(c, h, rf), secretErr)
			mr.AssertExpectations(t)
		})
	}
}
