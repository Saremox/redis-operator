package v1

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func generateRedisFailover(name string, bootstrapNode *BootstrapSettings) *RedisFailover {
	return &RedisFailover{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "namespace",
		},
		Spec: RedisFailoverSpec{
			BootstrapNode: bootstrapNode,
		},
	}
}

func generateRedisFailoverWithSentinel(name string, sentinelEnabled *bool) *RedisFailover {
	return &RedisFailover{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "namespace",
		},
		Spec: RedisFailoverSpec{
			Sentinel: SentinelSettings{
				Enabled: sentinelEnabled,
			},
		},
	}
}

func TestBootstrapping(t *testing.T) {
	tests := []struct {
		name              string
		expectation       bool
		bootstrapSettings *BootstrapSettings
	}{
		{
			name:        "without BootstrapSettings",
			expectation: false,
		},
		{
			name:        "with BootstrapSettings",
			expectation: true,
			bootstrapSettings: &BootstrapSettings{
				Host: "127.0.0.1",
				Port: "6379",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rf := generateRedisFailover("test", test.bootstrapSettings)
			assert.Equal(t, test.expectation, rf.Bootstrapping())
		})
	}
}

func TestSentinelsAllowed(t *testing.T) {
	tests := []struct {
		name              string
		expectation       bool
		sentinelEnabled   *bool
		bootstrapSettings *BootstrapSettings
	}{
		{
			name:            "without BootstrapSettings (sentinel disabled by default)",
			expectation:     false,
			sentinelEnabled: nil,
		},
		{
			name:            "sentinel explicitly enabled",
			expectation:     true,
			sentinelEnabled: new(true),
		},
		{
			name:            "sentinel enabled with BootstrapSettings",
			expectation:     false,
			sentinelEnabled: new(true),
			bootstrapSettings: &BootstrapSettings{
				Host: "127.0.0.1",
				Port: "6379",
			},
		},
		{
			name:            "sentinel enabled with BootstrapSettings that allows sentinels",
			expectation:     true,
			sentinelEnabled: new(true),
			bootstrapSettings: &BootstrapSettings{
				Host:           "127.0.0.1",
				Port:           "6379",
				AllowSentinels: true,
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rf := &RedisFailover{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "namespace",
				},
				Spec: RedisFailoverSpec{
					Sentinel: SentinelSettings{
						Enabled: test.sentinelEnabled,
					},
					BootstrapNode: test.bootstrapSettings,
				},
			}
			assert.Equal(t, test.expectation, rf.SentinelsAllowed())
		})
	}
}

func TestSentinelEnabled(t *testing.T) {
	tests := []struct {
		name            string
		sentinelEnabled *bool
		expectation     bool
	}{
		{
			name:            "nil (default false in v4.0.0+)",
			sentinelEnabled: nil,
			expectation:     false,
		},
		{
			name:            "explicitly true",
			sentinelEnabled: new(true),
			expectation:     true,
		},
		{
			name:            "explicitly false",
			sentinelEnabled: new(false),
			expectation:     false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rf := generateRedisFailoverWithSentinel("test", test.sentinelEnabled)
			assert.Equal(t, test.expectation, rf.SentinelEnabled())
		})
	}
}

func TestOperatorManagedFailover(t *testing.T) {
	tests := []struct {
		name            string
		sentinelEnabled *bool
		expectation     bool
	}{
		{
			name:            "nil (default - Sentinel disabled, operator IS managing in v4.0.0+)",
			sentinelEnabled: nil,
			expectation:     true,
		},
		{
			name:            "sentinel explicitly enabled - operator NOT managing",
			sentinelEnabled: new(true),
			expectation:     false,
		},
		{
			name:            "sentinel explicitly disabled - operator IS managing",
			sentinelEnabled: new(false),
			expectation:     true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rf := generateRedisFailoverWithSentinel("test", test.sentinelEnabled)
			assert.Equal(t, test.expectation, rf.OperatorManagedFailover())
		})
	}
}

func TestSentinelsAllowedWithSentinelEnabled(t *testing.T) {
	tests := []struct {
		name              string
		sentinelEnabled   *bool
		bootstrapSettings *BootstrapSettings
		expectation       bool
	}{
		{
			name:            "sentinel disabled explicitly - sentinels not allowed",
			sentinelEnabled: new(false),
			expectation:     false,
		},
		{
			name:            "sentinel disabled (default in v4.0.0+) - sentinels not allowed",
			sentinelEnabled: nil,
			expectation:     false,
		},
		{
			name:            "sentinel enabled explicitly - sentinels allowed",
			sentinelEnabled: new(true),
			expectation:     true,
		},
		{
			name:            "sentinel enabled but bootstrapping without allow",
			sentinelEnabled: new(true),
			bootstrapSettings: &BootstrapSettings{
				Host: "127.0.0.1",
				Port: "6379",
			},
			expectation: false,
		},
		{
			name:            "sentinel disabled with bootstrapping",
			sentinelEnabled: new(false),
			bootstrapSettings: &BootstrapSettings{
				Host:           "127.0.0.1",
				Port:           "6379",
				AllowSentinels: true,
			},
			expectation: false, // sentinel.enabled=false takes precedence
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rf := &RedisFailover{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: "namespace",
				},
				Spec: RedisFailoverSpec{
					Sentinel: SentinelSettings{
						Enabled: test.sentinelEnabled,
					},
					BootstrapNode: test.bootstrapSettings,
				},
			}
			assert.Equal(t, test.expectation, rf.SentinelsAllowed())
		})
	}
}

func TestGetFailoverTimeout(t *testing.T) {
	customTimeout := metav1.Duration{Duration: 30 * time.Second}

	tests := []struct {
		name            string
		failoverTimeout *metav1.Duration
		expectation     time.Duration
	}{
		{
			name:            "nil (default 10s)",
			failoverTimeout: nil,
			expectation:     10 * time.Second,
		},
		{
			name:            "custom 30s",
			failoverTimeout: &customTimeout,
			expectation:     30 * time.Second,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rf := &RedisFailover{
				Spec: RedisFailoverSpec{
					Sentinel: SentinelSettings{
						FailoverTimeout: test.failoverTimeout,
					},
				},
			}
			assert.Equal(t, test.expectation, rf.GetFailoverTimeoutDuration())
		})
	}
}

func TestSentinelStatefulSet(t *testing.T) {
	for workload, want := range map[SentinelWorkload]bool{
		"":                          false,
		SentinelWorkloadDeployment:  false,
		SentinelWorkloadStatefulSet: true,
	} {
		rf := &RedisFailover{}
		rf.Spec.Sentinel.Workload = workload
		assert.Equal(t, want, rf.SentinelStatefulSet(), "workload %q", workload)
	}
}
