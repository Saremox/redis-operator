package redis

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSentinelPassword covers the Sentinel password of each Sentinel call: a
// Sentinel with requirepass needs it, and a Sentinel without one, still
// waiting for its restart, accepts the call with it.
func TestSentinelPassword(t *testing.T) {
	requireRedisServer(t)
	master := startRedisProcess(t)
	tests := []struct {
		name        string
		ip          string
		requirepass string
		password    string
		wantErr     string
	}{
		{name: "right password", ip: "127.0.0.4", requirepass: "s3cret", password: "s3cret"},
		{name: "no password", ip: "127.0.0.5", requirepass: "s3cret", wantErr: "NOAUTH"},
		{name: "wrong password", ip: "127.0.0.6", requirepass: "s3cret", password: "other", wantErr: "WRONGPASS"},
		{name: "Sentinel without requirepass", ip: "127.0.0.7", password: "s3cret"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var conf []string
			if tt.requirepass != "" {
				conf = append(conf, `requirepass "`+tt.requirepass+`"`)
			}
			startSentinelOnAddr(t, tt.ip, master, conf...)
			ip, _, err := newTestClient().GetSentinelMonitor(tt.ip, tt.password)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.True(t, IsAuthError(err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, master.IP, ip)
		})
	}
}
