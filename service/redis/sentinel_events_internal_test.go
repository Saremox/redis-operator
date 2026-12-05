package redis

import (
	"context"
	"syscall"
	"testing"
	"time"

	rediscli "github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A plain redis-server has the same SUBSCRIBE and PUBLISH as a Sentinel, so a
// PUBLISH can stand in for the event of a failover.
func TestWatchSwitchMaster(t *testing.T) {
	requireRedisServer(t)
	old := switchMasterIdle
	switchMasterIdle = 200 * time.Millisecond
	t.Cleanup(func() { switchMasterIdle = old })

	tests := []struct {
		name string
		// end ends the watch after the first event.
		end     func(proc *redisProc, cancel context.CancelFunc)
		wantErr bool
	}{
		{
			name: "the context ends the watch without an error",
			end:  func(_ *redisProc, cancel context.CancelFunc) { cancel() },
		},
		{
			name:    "a stopped Sentinel ends the watch with an error",
			end:     func(proc *redisProc, _ context.CancelFunc) { killProc(proc) },
			wantErr: true,
		},
		{
			// A lost node keeps the TCP connection open, and only the PING
			// finds it.
			name: "a Sentinel without an answer ends the watch with an error",
			end: func(proc *redisProc, _ context.CancelFunc) {
				require.NoError(t, proc.cmd.Process.Signal(syscall.SIGSTOP))
				t.Cleanup(func() { _ = proc.cmd.Process.Signal(syscall.SIGCONT) })
			},
			wantErr: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			proc := startRedisProcess(t)
			publisher := rediscli.NewClient(&rediscli.Options{Addr: proc.Addr()})
			t.Cleanup(func() { _ = publisher.Close() })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			subscribed := make(chan struct{}, 1)
			switched := make(chan struct{}, 10)
			result := make(chan error, 1)
			go func() {
				result <- WatchSwitchMaster(ctx, proc.Addr(),
					func() { subscribed <- struct{}{} },
					func() { switched <- struct{}{} })
			}()
			<-subscribed

			// An idle time of several PINGs keeps the watch.
			require.Never(t, func() bool { return len(result) > 0 }, 3*switchMasterIdle, 10*time.Millisecond)
			require.NoError(t, publisher.Publish(ctx, "+sdown", "master mymaster 10.0.0.1 6379").Err())
			require.NoError(t, publisher.Publish(ctx, "-role-change", "slave 10.0.0.1:6379 10.0.0.1 6379 @ mymaster 10.0.0.2 6379 new reported role is master").Err())
			require.NoError(t, publisher.Publish(ctx, switchMasterChannel, "mymaster 10.0.0.1 6379 10.0.0.2 6379").Err())
			require.NoError(t, publisher.Publish(ctx, roleChangeChannel, "slave 10.0.0.1:6379 10.0.0.1 6379 @ mymaster 10.0.0.2 6379 new reported role is slave").Err())
			for range 2 {
				select {
				case <-switched:
				case err := <-result:
					t.Fatalf("the watch ended before the event: %v", err)
				case <-time.After(5 * time.Second):
					t.Fatal("no event")
				}
			}
			assert.Empty(t, switched, "only +switch-master and +role-change are events")

			test.end(proc, cancel)
			select {
			case err := <-result:
				if test.wantErr {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the watch did not end")
			}
		})
	}
}

func TestWatchSwitchMasterWithoutSentinel(t *testing.T) {
	port, err := findFreePort()
	require.NoError(t, err)
	called := false
	err = WatchSwitchMaster(context.Background(), (&redisProc{IP: testLoopbackIP, Port: port}).Addr(), func() { called = true }, func() { called = true })
	require.Error(t, err)
	assert.False(t, called)
}
