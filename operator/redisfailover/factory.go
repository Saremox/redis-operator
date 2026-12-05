package redisfailover

import (
	"context"
	"regexp"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/tools/cache"

	redisfailoverv1 "github.com/saremox/redis-operator/api/redisfailover/v1"
	"github.com/saremox/redis-operator/log"
	"github.com/saremox/redis-operator/metrics"
	rfservice "github.com/saremox/redis-operator/operator/redisfailover/service"
	"github.com/saremox/redis-operator/service/k8s"
	"github.com/saremox/redis-operator/service/redis"
)

const (
	operatorName = "redis-operator"
	lockKey      = "redis-failover-lease"

	endpointRemovalTimeout = 10 * time.Second
	kubeProxySyncGrace     = 2 * time.Second
)

// New returns the controller that reconciles the RedisFailovers.
func New(cfg Config, k8sService k8s.Services, k8sClient kubernetes.Interface, metaClient metadata.Interface, lockNamespace string, redisClient redis.Client, metricsRecorder metrics.Recorder, logger log.Logger) (Controller, error) {
	// Create internal services.
	rfService := rfservice.NewRedisFailoverKubeClient(k8sService, logger, metricsRecorder)
	var opts []rfservice.Option
	if !cfg.KeepClientsOnDemotion {
		disconnector := rfservice.NewClientDisconnector(k8sService, redisClient, logger, endpointRemovalTimeout, kubeProxySyncGrace)
		opts = append(opts, rfservice.WithClientDisconnector(disconnector))
	}
	rfChecker := rfservice.NewRedisFailoverChecker(k8sService, redisClient, logger, metricsRecorder, opts...)
	rfHealer := rfservice.NewRedisFailoverHealer(k8sService, redisClient, logger, opts...)

	// Create the handlers.
	rfHandler := NewRedisFailoverHandler(cfg, rfService, rfChecker, rfHealer, k8sService, metricsRecorder, logger)
	rfRetriever := NewRedisFailoverRetriever(cfg, k8sService)

	logger = logger.WithField("operator", "redisfailover")
	leRunner, err := newLeaseRunner(lockKey, lockNamespace, cfg, k8sClient, logger)
	if err != nil {
		return nil, err
	}

	var secretLW cache.ListerWatcher
	if cfg.WatchAuthSecrets {
		secretLW = newSecretListWatch(metaClient)
	}
	c, err := newRFController(rfHandler, rfRetriever, newPodListWatch(k8sClient), secretLW, time.Duration(cfg.SyncInterval)*time.Second, cfg.Concurrency, leRunner, metricsRecorder, logger)
	if err != nil {
		return nil, err
	}
	// The handler requeues from checks that have no context.
	rfHandler.requeue = func(key string, after time.Duration) { c.enqueueAfter(context.Background(), key, after) }
	c.sentinelWatch = newSentinelWatcher(redis.WatchSwitchMaster, func(key string) { c.enqueue(context.Background(), key) }, logger)
	return c, nil
}

// NewRedisFailoverRetriever lists and watches the RedisFailovers in all
// namespaces, and drops the ones whose namespace does not match
// SupportedNamespacesRegex. The match is not anchored.
func NewRedisFailoverRetriever(cfg Config, cli k8s.Services) *cache.ListWatch {
	isNamespaceSupported := func(rf redisfailoverv1.RedisFailover) bool {
		// The flag parser rejects a regex that does not compile.
		match, _ := regexp.Match(cfg.SupportedNamespacesRegex, []byte(rf.Namespace))
		return match
	}

	return &cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
			rfList, err := cli.ListRedisFailovers(ctx, "", options)
			if err != nil {
				return rfList, err
			}

			targetRFList := make([]redisfailoverv1.RedisFailover, 0)
			for _, rf := range rfList.Items {
				if isNamespaceSupported(rf) {
					targetRFList = append(targetRFList, rf)
				}
			}
			rfList.Items = targetRFList

			return rfList, err
		},
		WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
			watcher, err := cli.WatchRedisFailovers(ctx, "", options)
			if err != nil || watcher == nil {
				return watcher, err
			}
			watcher = watch.Filter(watcher, func(event watch.Event) (watch.Event, bool) {
				// Bookmarks and errors belong to no namespace. The informer
				// needs them to finish its initial sync and to relist after
				// an expired watch.
				if event.Type == watch.Bookmark || event.Type == watch.Error {
					return event, true
				}
				rf, ok := event.Object.(*redisfailoverv1.RedisFailover)
				if !ok {
					return event, false
				}
				return event, isNamespaceSupported(*rf)
			})
			return watcher, err
		},
	}
}
