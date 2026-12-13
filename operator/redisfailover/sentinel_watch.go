package redisfailover

import (
	"context"
	"net"
	"sync"
	"time"

	redisfailoverv1 "github.com/saremox/redis-operator/api/redisfailover/v1"
	"github.com/saremox/redis-operator/log"
	rfservice "github.com/saremox/redis-operator/operator/redisfailover/service"
)

// watchSentinelFailoverAnnotation lets the Sentinels of a RedisFailover
// queue a reconcile at a failover. A failover between two healthy pods changes
// no Kubernetes object, so without it the master label and the master Service
// change only at the next resync.
const watchSentinelFailoverAnnotation = "redisfailovers.databases.spotahome.com/watch-sentinel-failover"

// The backoff between two connections to the Sentinel Service. A Service
// without a ready Sentinel refuses each connection at once.
var (
	sentinelWatchMinBackoff = time.Second
	sentinelWatchMaxBackoff = time.Minute
)

// switchMasterWatch is redis.WatchSwitchMaster.
type switchMasterWatch func(ctx context.Context, addr string, onSubscribed, onSwitch func()) error

// sentinelWatcher keeps one subscription to the Sentinel events for each RedisFailover
// with the annotation. It only queues reconciles. The reconcile stays the
// source of truth, and the resync covers an event that the watch lost.
type sentinelWatcher struct {
	watch   switchMasterWatch
	enqueue func(key string)
	logger  log.Logger

	mu      sync.Mutex
	watches map[string]*sentinelWatch
}

type sentinelWatch struct {
	addr   string
	cancel context.CancelFunc
	done   chan struct{}
}

func newSentinelWatcher(watch switchMasterWatch, enqueue func(key string), logger log.Logger) *sentinelWatcher {
	return &sentinelWatcher{watch: watch, enqueue: enqueue, logger: logger, watches: map[string]*sentinelWatch{}}
}

// sync starts or stops the watch of rf. ctx is the context of the leader, so
// the watches stop when the operator loses the lease.
func (w *sentinelWatcher) sync(ctx context.Context, key string, rf *redisfailoverv1.RedisFailover) {
	if rf.DeletionTimestamp != nil || !rf.SentinelEnabled() || rf.Annotations[watchSentinelFailoverAnnotation] != "true" {
		w.stop(key)
		return
	}
	// The Service sends the connection to one ready Sentinel. Each Sentinel
	// publishes the events, so one Sentinel is sufficient.
	addr := net.JoinHostPort(rfservice.GetSentinelName(rf)+"."+rf.Namespace+".svc", "26379")

	w.mu.Lock()
	defer w.mu.Unlock()
	if old, ok := w.watches[key]; ok {
		select {
		case <-old.done:
		default:
			if old.addr == addr {
				return
			}
		}
		old.cancel()
	}
	watchCtx, cancel := context.WithCancel(ctx)
	watch := &sentinelWatch{addr: addr, cancel: cancel, done: make(chan struct{})}
	w.watches[key] = watch
	go w.run(watchCtx, key, watch)
}

func (w *sentinelWatcher) stop(key string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if watch, ok := w.watches[key]; ok {
		watch.cancel()
		delete(w.watches, key)
	}
}

func (w *sentinelWatcher) run(ctx context.Context, key string, watch *sentinelWatch) {
	defer close(watch.done)
	logger := w.logger.WithField("object-key", key)
	backoff := sentinelWatchMinBackoff
	subscriptions := 0
	failing := false
	for {
		var subscribedAt time.Time
		err := w.watch(ctx, watch.addr, func() {
			// The reconcile that started the watch ran before the first
			// subscription. After a reconnect, an event can be lost.
			if subscriptions > 0 {
				w.enqueue(key)
			}
			subscriptions++
			subscribedAt = time.Now()
			if failing {
				logger.Infof("the watch of the Sentinel failovers at %s works again", watch.addr)
				failing = false
			}
		}, func() { w.enqueue(key) })
		if ctx.Err() != nil {
			return
		}
		// A Sentinel that drops each subscription at once must not queue a
		// reconcile each second.
		if !subscribedAt.IsZero() && time.Since(subscribedAt) >= sentinelWatchMaxBackoff {
			backoff = sentinelWatchMinBackoff
		}
		if !failing {
			// The resync still heals, so a failed watch is no fault.
			logger.Infof("the watch of the Sentinel failovers at %s failed, it connects again with a backoff: %v", watch.addr, err)
			failing = true
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = min(2*backoff, sentinelWatchMaxBackoff)
	}
}
