package utils

import (
	"flag"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestToRedisOperatorConfigDisconnectClientsOnDemotion(t *testing.T) {
	enabled := (&CMDFlags{DisconnectClientsOnDemotion: true}).ToRedisOperatorConfig()
	assert.False(t, enabled.KeepClientsOnDemotion)

	disabled := (&CMDFlags{DisconnectClientsOnDemotion: false}).ToRedisOperatorConfig()
	assert.True(t, disabled.KeepClientsOnDemotion)
}

func TestInitDisconnectClientsOnDemotion(t *testing.T) {
	tests := map[string]struct {
		args []string
		want bool
	}{
		"on by default": {want: true},
		"turned off":    {args: []string{"--disconnect-clients-on-demotion=false"}, want: false},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			defer func(args []string, commandLine *flag.FlagSet) {
				os.Args, flag.CommandLine = args, commandLine
			}(os.Args, flag.CommandLine)
			os.Args = append([]string{"redis-operator"}, test.args...)
			flag.CommandLine = flag.NewFlagSet("redis-operator", flag.ContinueOnError)

			var flags CMDFlags
			flags.Init()

			assert.Equal(t, test.want, flags.DisconnectClientsOnDemotion)
		})
	}
}

func TestInitWatchAuthSecrets(t *testing.T) {
	tests := map[string]struct {
		args []string
		want bool
	}{
		"off by default": {want: false},
		"turned on":      {args: []string{"--watch-auth-secrets"}, want: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			defer func(args []string, commandLine *flag.FlagSet) {
				os.Args, flag.CommandLine = args, commandLine
			}(os.Args, flag.CommandLine)
			os.Args = append([]string{"redis-operator"}, test.args...)
			flag.CommandLine = flag.NewFlagSet("redis-operator", flag.ContinueOnError)

			var flags CMDFlags
			flags.Init()

			assert.Equal(t, test.want, flags.WatchAuthSecrets)
			assert.Equal(t, test.want, flags.ToRedisOperatorConfig().WatchAuthSecrets)
		})
	}
}

func TestInitEnablePprof(t *testing.T) {
	tests := map[string]struct {
		args []string
		want bool
	}{
		"off by default": {want: false},
		"turned on":      {args: []string{"--enable-pprof"}, want: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			defer func(args []string, commandLine *flag.FlagSet) {
				os.Args, flag.CommandLine = args, commandLine
			}(os.Args, flag.CommandLine)
			os.Args = append([]string{"redis-operator"}, test.args...)
			flag.CommandLine = flag.NewFlagSet("redis-operator", flag.ContinueOnError)

			var flags CMDFlags
			flags.Init()

			assert.Equal(t, test.want, flags.EnablePprof)
		})
	}
}

func TestInitLeaderElectionTimings(t *testing.T) {
	tests := map[string]struct {
		args                []string
		lease, renew, retry time.Duration
	}{
		"defaults": {lease: 15 * time.Second, renew: 10 * time.Second, retry: 2 * time.Second},
		"set": {
			args:  []string{"--leader-election-lease-duration=1m", "--leader-election-renew-deadline=40s", "--leader-election-retry-period=5s"},
			lease: time.Minute, renew: 40 * time.Second, retry: 5 * time.Second,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			defer func(args []string, commandLine *flag.FlagSet) {
				os.Args, flag.CommandLine = args, commandLine
			}(os.Args, flag.CommandLine)
			os.Args = append([]string{"redis-operator"}, test.args...)
			flag.CommandLine = flag.NewFlagSet("redis-operator", flag.ContinueOnError)

			var flags CMDFlags
			flags.Init()
			cfg := flags.ToRedisOperatorConfig()

			assert.Equal(t, test.lease, cfg.LeaderElectionLeaseDuration)
			assert.Equal(t, test.renew, cfg.LeaderElectionRenewDeadline)
			assert.Equal(t, test.retry, cfg.LeaderElectionRetryPeriod)
		})
	}
}
