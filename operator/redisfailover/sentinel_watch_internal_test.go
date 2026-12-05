package redisfailover

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	redisfailoverv1 "github.com/saremox/redis-operator/api/redisfailover/v1"
	"github.com/saremox/redis-operator/log"
)

// watchCall is one connection of the watcher to a fake Sentinel. The test
// ends the connection with an error on fail.
type watchCall struct {
	addr         string
	onSubscribed func()
	onSwitch     func()
	fail         chan error
	ended        chan struct{}
}

type fakeSentinel struct {
	calls chan *watchCall
}

func (f *fakeSentinel) watch(ctx context.Context, addr string, onSubscribed, onSwitch func()) error {
	call := &watchCall{addr: addr, onSubscribed: onSubscribed, onSwitch: onSwitch, fail: make(chan error), ended: make(chan struct{})}
	defer close(call.ended)
	select {
	case f.calls <- call:
	case <-ctx.Done():
		return nil
	}
	select {
	case err := <-call.fail:
		return err
	case <-ctx.Done():
		return nil
	}
}

func newWatcherForTest(t *testing.T) (*sentinelWatcher, *fakeSentinel, chan string) {
	t.Helper()
	oldMin, oldMax := sentinelWatchMinBackoff, sentinelWatchMaxBackoff
	sentinelWatchMinBackoff, sentinelWatchMaxBackoff = time.Millisecond, 4*time.Millisecond
	t.Cleanup(func() { sentinelWatchMinBackoff, sentinelWatchMaxBackoff = oldMin, oldMax })
	fake := &fakeSentinel{calls: make(chan *watchCall, 10)}
	queued := make(chan string, 10)
	return newSentinelWatcher(fake.watch, func(key string) { queued <- key }, log.Dummy), fake, queued
}

func watchedRF(annotations map[string]string, sentinel bool) *redisfailoverv1.RedisFailover {
	return &redisfailoverv1.RedisFailover{
		ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "shop", Annotations: annotations},
		Spec:       redisfailoverv1.RedisFailoverSpec{Sentinel: redisfailoverv1.SentinelSettings{Enabled: &sentinel}},
	}
}

func nextCall(t *testing.T, fake *fakeSentinel) *watchCall {
	t.Helper()
	select {
	case call := <-fake.calls:
		return call
	case <-time.After(5 * time.Second):
		t.Fatal("no connection to the Sentinel")
		return nil
	}
}

func TestSentinelWatcherQueuesTheFailover(t *testing.T) {
	w, fake, queued := newWatcherForTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	on := map[string]string{watchSentinelFailoverAnnotation: "true"}

	w.sync(ctx, "shop/cache", watchedRF(on, true))
	call := nextCall(t, fake)
	assert.Equal(t, "rfs-cache.shop.svc:26379", call.addr)
	call.onSubscribed()
	assert.Empty(t, queued, "the reconcile that started the watch already ran")
	call.onSwitch()
	assert.Equal(t, "shop/cache", <-queued)

	// A later reconcile keeps the running watch.
	w.sync(ctx, "shop/cache", watchedRF(on, true))
	assert.Empty(t, fake.calls)

	// After a lost connection, the watch connects again and queues a
	// reconcile, because it can have lost an event.
	call.fail <- errors.New("connection reset")
	call = nextCall(t, fake)
	call.onSubscribed()
	assert.Equal(t, "shop/cache", <-queued)
}

func TestSentinelWatcherStops(t *testing.T) {
	deleted := watchedRF(map[string]string{watchSentinelFailoverAnnotation: "true"}, true)
	deleted.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	tests := []struct {
		name string
		rf   *redisfailoverv1.RedisFailover
	}{
		{name: "without the annotation", rf: watchedRF(nil, true)},
		{name: "with another value", rf: watchedRF(map[string]string{watchSentinelFailoverAnnotation: "yes"}, true)},
		{name: "without Sentinel", rf: watchedRF(map[string]string{watchSentinelFailoverAnnotation: "true"}, false)},
		{name: "in deletion", rf: deleted},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			w, fake, _ := newWatcherForTest(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w.sync(ctx, "shop/cache", watchedRF(map[string]string{watchSentinelFailoverAnnotation: "true"}, true))
			call := nextCall(t, fake)

			w.sync(ctx, "shop/cache", test.rf)
			<-call.ended
			assert.Empty(t, fake.calls)
		})
	}
}

// A new leader term gets a new context, and the watch of the old term is done.
func TestSentinelWatcherRestartsAfterTheLeaderContext(t *testing.T) {
	w, fake, _ := newWatcherForTest(t)
	on := watchedRF(map[string]string{watchSentinelFailoverAnnotation: "true"}, true)
	first, cancel := context.WithCancel(context.Background())
	w.sync(first, "shop/cache", on)
	call := nextCall(t, fake)
	cancel()
	<-call.ended
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		select {
		case <-w.watches["shop/cache"].done:
			return true
		default:
			return false
		}
	}, 5*time.Second, time.Millisecond)

	second, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	w.sync(second, "shop/cache", on)
	nextCall(t, fake)
}
