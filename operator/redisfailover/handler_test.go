package redisfailover_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	redisfailoverv1 "github.com/saremox/redis-operator/api/redisfailover/v1"
	"github.com/saremox/redis-operator/log"
	"github.com/saremox/redis-operator/metrics"
	mMetrics "github.com/saremox/redis-operator/mocks/metrics"
	mRFService "github.com/saremox/redis-operator/mocks/operator/redisfailover/service"
	mK8SService "github.com/saremox/redis-operator/mocks/service/k8s"
	rfOperator "github.com/saremox/redis-operator/operator/redisfailover"
	"github.com/saremox/redis-operator/service/k8s"
)

// redisFailoverFinalizerMirror mirrors the unexported constant of the same
// name defined in operator/redisfailover/handler.go.
const redisFailoverFinalizerMirror = "redisfailovers.databases.spotahome.com/finalizer"

// fakeRecorder wraps metrics.Dummy (whose concrete type is unexported, so it
// cannot be embedded directly) and records DeleteCluster calls, which is the
// one signal these tests need to observe.
type fakeRecorder struct {
	metrics.Recorder
	deleteClusterCalls []string // "namespace/name" per call
}

func (f *fakeRecorder) DeleteCluster(namespace, name string) {
	f.deleteClusterCalls = append(f.deleteClusterCalls, namespace+"/"+name)
}

// noAutoscalerState makes ms answer that the autoscaler state ConfigMap is
// missing. Handle looks for it one time without autoscaling.
func noAutoscalerState(ms *mK8SService.Services) *mK8SService.Services {
	ms.On("GetConfigMap", mock.Anything, mock.MatchedBy(func(name string) bool { return strings.HasPrefix(name, "rfa-") })).Maybe().
		Return(nil, apierrors.NewNotFound(corev1.Resource("configmaps"), "rfa"))
	return ms
}

// skipReconcileAnnotationKey mirrors the unexported constant of the same name
// defined in operator/redisfailover/handler.go.
const skipReconcileAnnotationKey = "redisfailovers.databases.spotahome.com/skip-reconcile"

// TestHandleSkipReconcileAnnotation verifies that Handle short-circuits (returns
// nil without calling Ensure/CheckAndHeal) when the skip-reconcile annotation is
// set to "true", and otherwise proceeds with normal reconciliation.
func TestHandleSkipReconcileAnnotation(t *testing.T) {
	tests := []struct {
		name          string
		hasAnnotation bool
		annotationVal string
		expectSkip    bool
	}{
		{
			name:          "annotation absent reconciles normally",
			hasAnnotation: false,
			expectSkip:    false,
		},
		{
			name:          "annotation true skips reconciliation",
			hasAnnotation: true,
			annotationVal: "true",
			expectSkip:    true,
		},
		{
			name:          "annotation false reconciles normally",
			hasAnnotation: true,
			annotationVal: "false",
			expectSkip:    false,
		},
		{
			name:          "annotation empty reconciles normally",
			hasAnnotation: true,
			annotationVal: "",
			expectSkip:    false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Bootstrapping, no exporter: the minimal path through Ensure and
			// CheckAndHeal, matching the "Only ensure Redis when bootstrapping"
			// case already exercised in ensurer_test.go.
			rf := generateRF(false, true)
			if test.hasAnnotation {
				rf.Annotations = map[string]string{
					skipReconcileAnnotationKey: test.annotationVal,
				}
			}

			config := generateConfig()
			mk := noAutoscalerState(noAppliedSecret(&mK8SService.Services{}))
			// CheckAndHeal always defers updateStatus, on every return path;
			// only reached when reconciliation is not skipped, hence Maybe().
			mk.On("UpdateRedisFailoverStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Maybe().Return()
			mrfc := &mRFService.RedisFailoverCheck{}
			mrfh := &mRFService.RedisFailoverHeal{}
			mrfh.On("AbortOrphanedFailover", mock.Anything, mock.Anything).Maybe().Return(false, nil)
			mrfh.On("ApplyPassword", mock.Anything, mock.Anything, mock.Anything).Maybe().Return(true, false, nil)
			mrfh.On("ApplySentinelPassword", mock.Anything, mock.Anything).Maybe().Return(true, nil)
			mrfs := &mRFService.RedisFailoverClient{}

			// Finalizer registration runs before the skip-reconcile check, so
			// every case (skipped or not) triggers it on this fixture, which
			// starts with no finalizers.
			mk.On("PatchRedisFailoverFinalizers", mock.Anything, rf.Namespace, rf.Name, mock.Anything, mock.Anything).Once().Return(nil)

			if !test.expectSkip {
				// Minimal Ensure() expectations for bootstrapping without exporter
				// or sentinels (see TestEnsure in ensurer_test.go).
				mrfs.On("EnsureRedisService", rf, mock.Anything, mock.Anything).Once().Return(nil)
				mrfs.On("EnsureNotPresentSentinelResources", rf).Once().Return(nil)
				mrfs.On("EnsureRedisMasterService", rf, mock.Anything, mock.Anything).Once().Return(nil)
				mrfs.On("EnsureRedisSlaveService", rf, mock.Anything, mock.Anything).Once().Return(nil)
				mrfs.On("EnsureRedisConfigMap", rf, mock.Anything, mock.Anything).Once().Return(nil)
				mrfs.On("EnsureRedisShutdownConfigMap", rf, mock.Anything, mock.Anything).Once().Return(nil)
				mrfs.On("EnsureRedisReadinessConfigMap", rf, mock.Anything, mock.Anything).Once().Return(nil)
				mrfs.On("EnsureRedisStatefulset", rf, mock.Anything, mock.Anything).Once().Return(nil)

				// Minimal CheckAndHeal() expectation: bootstrap mode bails out
				// early once IsRedisRunning reports false.
				mrfc.On("IsRedisRunning", rf).Once().Return(false)
				// No redis pod is a stale Pending pod to delete.
				mk.On("GetStatefulSetPods", rf.Namespace, mock.Anything).Once().Return(&corev1.PodList{}, nil)
			}

			handler := rfOperator.NewRedisFailoverHandler(config, mrfs, mrfc, mrfh, mk, metrics.Dummy, log.Dummy)
			err := handler.Handle(context.Background(), rf)

			require.NoError(t, err)

			if test.expectSkip {
				// None of Ensure/CheckAndHeal's underlying calls should have
				// happened.
				mrfs.AssertNotCalled(t, "EnsureRedisService", mock.Anything, mock.Anything, mock.Anything)
				mrfs.AssertNotCalled(t, "EnsureRedisStatefulset", mock.Anything, mock.Anything, mock.Anything)
				mrfc.AssertNotCalled(t, "IsRedisRunning", mock.Anything)
				mrfh.AssertNotCalled(t, "SetOldestAsMaster", mock.Anything)
			} else {
				mrfs.AssertExpectations(t)
				mrfc.AssertExpectations(t)
			}
			mk.AssertExpectations(t)
		})
	}
}

// TestHandleNotARedisFailover ensures Handle still rejects objects that are not
// a *RedisFailover, independent of the skip-reconcile short-circuit added above.
func TestHandleNotARedisFailover(t *testing.T) {
	assert := assert.New(t)

	config := generateConfig()
	mk := noAutoscalerState(noAppliedSecret(&mK8SService.Services{}))
	mrfc := &mRFService.RedisFailoverCheck{}
	mrfh := &mRFService.RedisFailoverHeal{}
	mrfh.On("AbortOrphanedFailover", mock.Anything, mock.Anything).Maybe().Return(false, nil)
	mrfh.On("ApplyPassword", mock.Anything, mock.Anything, mock.Anything).Maybe().Return(true, false, nil)
	mrfh.On("ApplySentinelPassword", mock.Anything, mock.Anything).Maybe().Return(true, nil)
	mrfs := &mRFService.RedisFailoverClient{}

	handler := rfOperator.NewRedisFailoverHandler(config, mrfs, mrfc, mrfh, mk, metrics.Dummy, log.Dummy)
	err := handler.Handle(context.Background(), nil)

	assert.Error(err)
}

type reconcileKey struct{}

// reconcileCtx returns a cancelled context with a value, as Handle gets it
// from a reconcile that runs on shutdown.
func reconcileCtx() context.Context {
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), reconcileKey{}, "reconcile"))
	cancel()
	return ctx
}

// fromReconcile matches a context that keeps the value of reconcileCtx, but
// not its cancel: the writes of a running reconcile finish on shutdown.
var fromReconcile = mock.MatchedBy(func(ctx context.Context) bool {
	return ctx.Value(reconcileKey{}) == "reconcile" && ctx.Err() == nil
})

// TestHandleValidateError verifies that Handle rejects a RedisFailover that
// fails Validate() (here, a name longer than the 48-char limit) before ever
// reaching Ensure or CheckAndHeal.
func TestHandleValidateError(t *testing.T) {
	assert := assert.New(t)

	rf := generateRF(false, true)
	rf.Name = "this-name-is-far-too-long-to-pass-the-forty-eight-character-limit"

	config := generateConfig()
	mk := noAutoscalerState(noAppliedSecret(&mK8SService.Services{}))
	mrfc := &mRFService.RedisFailoverCheck{}
	mrfh := &mRFService.RedisFailoverHeal{}
	mrfh.On("AbortOrphanedFailover", mock.Anything, mock.Anything).Maybe().Return(false, nil)
	mrfh.On("ApplyPassword", mock.Anything, mock.Anything, mock.Anything).Maybe().Return(true, false, nil)
	mrfh.On("ApplySentinelPassword", mock.Anything, mock.Anything).Maybe().Return(true, nil)
	mrfs := &mRFService.RedisFailoverClient{}

	// Finalizer registration runs before Validate(), so it is still expected
	// even though this RF fails validation.
	mk.On("PatchRedisFailoverFinalizers", fromReconcile, rf.Namespace, rf.Name, mock.Anything, mock.Anything).Twice().Return(nil)
	// The status shows the error, because the last status is not correct.
	var written redisfailoverv1.RedisFailoverStatus
	mk.On("UpdateRedisFailoverStatus", fromReconcile, rf.Namespace, rf, mock.Anything).Once().Run(func(args mock.Arguments) {
		written = args.Get(2).(*redisfailoverv1.RedisFailover).Status
	})
	rf.Status = redisfailoverv1.RedisFailoverStatus{State: redisfailoverv1.HealthyState, LastChanged: "2026-01-01T00:00:00Z"}

	handler := rfOperator.NewRedisFailoverHandler(config, mrfs, mrfc, mrfh, mk, metrics.Dummy, log.Dummy)
	err := handler.Handle(reconcileCtx(), rf)

	require.Error(t, err)
	assert.Equal(redisfailoverv1.NotHealthyState, written.State)
	assert.Equal(err.Error(), written.Message)
	assert.NotEqual("2026-01-01T00:00:00Z", written.LastChanged)
	mrfs.AssertNotCalled(t, "EnsureRedisService", mock.Anything, mock.Anything, mock.Anything)
	mrfc.AssertNotCalled(t, "IsRedisRunning", mock.Anything)

	// An unchanged error is not written again.
	require.Error(t, handler.Handle(reconcileCtx(), rf))
	mk.AssertExpectations(t)
}

// TestHandleEnsureError verifies that Handle propagates an error from Ensure
// (the first sub-call it makes) without ever calling CheckAndHeal.
func TestHandleEnsureError(t *testing.T) {
	assert := assert.New(t)

	rf := generateRF(false, true) // bootstrapping, no exporter, no sentinels allowed
	ensureErr := errors.New("ensure boom")

	config := generateConfig()
	mk := noAutoscalerState(noAppliedSecret(&mK8SService.Services{}))
	mrfc := &mRFService.RedisFailoverCheck{}
	mrfh := &mRFService.RedisFailoverHeal{}
	mrfh.On("AbortOrphanedFailover", mock.Anything, mock.Anything).Maybe().Return(false, nil)
	mrfh.On("ApplyPassword", mock.Anything, mock.Anything, mock.Anything).Maybe().Return(true, false, nil)
	mrfh.On("ApplySentinelPassword", mock.Anything, mock.Anything).Maybe().Return(true, nil)
	mrfs := &mRFService.RedisFailoverClient{}

	// Only the very first Ensure() call is mocked, and it fails - nothing
	// after it (in Ensure or CheckAndHeal) should ever be invoked.
	mrfs.On("EnsureRedisService", rf, mock.Anything, mock.Anything).Once().Return(ensureErr)
	mk.On("PatchRedisFailoverFinalizers", mock.Anything, rf.Namespace, rf.Name, mock.Anything, mock.Anything).Once().Return(nil)

	handler := rfOperator.NewRedisFailoverHandler(config, mrfs, mrfc, mrfh, mk, metrics.Dummy, log.Dummy)
	err := handler.Handle(context.Background(), rf)

	assert.Equal(ensureErr, err)
	mrfc.AssertNotCalled(t, "IsRedisRunning", mock.Anything)
	mrfs.AssertExpectations(t)
	mk.AssertExpectations(t)
}

// TestHandleEnsureNameConflict verifies that the status of a RedisFailover
// shows an error when another RedisFailover controls an object that Ensure
// must write, and that Handle does not call CheckAndHeal.
func TestHandleEnsureNameConflict(t *testing.T) {
	assert := assert.New(t)

	rf := generateRF(false, true)
	conflict := fmt.Errorf("ensure: %w", &k8s.ControlledByOtherError{Kind: "ConfigMap", Name: "rfr-s-foo", OwnerKind: "RedisFailover", OwnerName: "foo"})

	mk := noAutoscalerState(noAppliedSecret(&mK8SService.Services{}))
	mrfc := &mRFService.RedisFailoverCheck{}
	mrfh := &mRFService.RedisFailoverHeal{}
	mrfh.On("AbortOrphanedFailover", mock.Anything, mock.Anything).Maybe().Return(false, nil)
	mrfs := &mRFService.RedisFailoverClient{}
	mrfs.On("EnsureRedisService", rf, mock.Anything, mock.Anything).Once().Return(conflict)
	mk.On("PatchRedisFailoverFinalizers", fromReconcile, rf.Namespace, rf.Name, mock.Anything, mock.Anything).Once().Return(nil)
	var written redisfailoverv1.RedisFailoverStatus
	mk.On("UpdateRedisFailoverStatus", fromReconcile, rf.Namespace, rf, mock.Anything).Once().Run(func(args mock.Arguments) {
		written = args.Get(2).(*redisfailoverv1.RedisFailover).Status
	})

	handler := rfOperator.NewRedisFailoverHandler(generateConfig(), mrfs, mrfc, mrfh, mk, metrics.Dummy, log.Dummy)
	err := handler.Handle(reconcileCtx(), rf)

	assert.Equal(conflict, err)
	assert.Equal(redisfailoverv1.NotHealthyState, written.State)
	assert.Equal(conflict.Error(), written.Message)
	mrfc.AssertNotCalled(t, "IsRedisRunning", mock.Anything)
	mk.AssertExpectations(t)
}

// TestHandleCheckAndHealError verifies that Handle propagates an error from
// CheckAndHeal once Ensure has completed successfully.
func TestHandleCheckAndHealError(t *testing.T) {
	assert := assert.New(t)

	// Operator-managed mode (sentinel disabled), not bootstrapping: the
	// minimal Ensure() call graph (see TestEnsure `don't use exporter` case,
	// with sentinels also disabled).
	rf := generateRF(false, false)
	rf.Spec.Sentinel.Enabled = new(false)

	checkErr := errors.New("get number masters boom")

	config := generateConfig()
	mk := noAutoscalerState(noAppliedSecret(&mK8SService.Services{}))
	// CheckAndHeal always defers updateStatus, on every return path.
	mk.On("UpdateRedisFailoverStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mrfc := &mRFService.RedisFailoverCheck{}
	mrfh := &mRFService.RedisFailoverHeal{}
	mrfh.On("AbortOrphanedFailover", mock.Anything, mock.Anything).Maybe().Return(false, nil)
	mrfh.On("ApplyPassword", mock.Anything, mock.Anything, mock.Anything).Maybe().Return(true, false, nil)
	mrfh.On("ApplySentinelPassword", mock.Anything, mock.Anything).Maybe().Return(true, nil)
	mrfs := &mRFService.RedisFailoverClient{}

	mrfs.On("EnsureRedisService", rf, mock.Anything, mock.Anything).Once().Return(nil)
	mrfs.On("EnsureNotPresentSentinelResources", rf).Once().Return(nil)
	mrfs.On("EnsureRedisMasterService", rf, mock.Anything, mock.Anything).Once().Return(nil)
	mrfs.On("EnsureRedisSlaveService", rf, mock.Anything, mock.Anything).Once().Return(nil)
	mrfs.On("EnsureRedisShutdownConfigMap", rf, mock.Anything, mock.Anything).Once().Return(nil)
	mrfs.On("EnsureRedisReadinessConfigMap", rf, mock.Anything, mock.Anything).Once().Return(nil)
	mrfs.On("EnsureRedisConfigMap", rf, mock.Anything, mock.Anything).Once().Return(nil)
	mrfs.On("EnsureRedisStatefulset", rf, mock.Anything, mock.Anything).Once().Return(nil)
	mk.On("PatchRedisFailoverFinalizers", mock.Anything, rf.Namespace, rf.Name, mock.Anything, mock.Anything).Once().Return(nil)

	// CheckAndHeal routes to checkAndHealOperatorManagedMode, finds no
	// FAILOVER to abort, and fails at GetNumberMasters.
	mk.On("GetStatefulSetPods", rf.Namespace, mock.Anything).Return(&corev1.PodList{}, nil)
	mrfc.On("IsRedisRunning", rf).Once().Return(true)
	mrfc.On("GetNumberMasters", rf).Once().Return(0, checkErr)

	handler := rfOperator.NewRedisFailoverHandler(config, mrfs, mrfc, mrfh, mk, metrics.Dummy, log.Dummy)
	err := handler.Handle(context.Background(), rf)

	assert.Equal(checkErr, err)
	mrfs.AssertExpectations(t)
	mrfc.AssertExpectations(t)
	mk.AssertExpectations(t)
}

// rfLabelManagedByKeyMirror, rfLabelNameKeyMirror and operatorNameMirror
// mirror the unexported constants of the same purpose defined in
// operator/redisfailover/{handler,factory}.go, so tests in this external
// test package can assert on the labels getLabels() produces.
const (
	rfLabelManagedByKeyMirror = "app.kubernetes.io/managed-by"
	rfLabelNameKeyMirror      = "redisfailovers.databases.spotahome.com/name"
	operatorNameMirror        = "redis-operator"
)

// TestHandleGetLabelsWhitelistFiltering exercises getLabels' LabelWhitelist
// handling (operator/redisfailover/handler.go). getLabels is unexported, so
// it is reached indirectly through Handle, capturing the labels map Handle
// passes into Ensure's EnsureRedisMasterService call (which every Ensure()
// path calls unconditionally).
func TestHandleGetLabelsWhitelistFiltering(t *testing.T) {
	tests := []struct {
		name           string
		rfLabels       map[string]string
		whitelist      []string
		wantIncluded   map[string]string
		wantExcludedAt []string
	}{
		{
			name:           "no whitelist keeps every custom label",
			rfLabels:       map[string]string{"team": "cache", "app": "myapp"},
			whitelist:      nil,
			wantIncluded:   map[string]string{"team": "cache", "app": "myapp"},
			wantExcludedAt: nil,
		},
		{
			name:           "whitelist keeps only matching labels",
			rfLabels:       map[string]string{"team": "cache", "app": "myapp", "unrelated": "x"},
			whitelist:      []string{"^team$"},
			wantIncluded:   map[string]string{"team": "cache"},
			wantExcludedAt: []string{"app", "unrelated"},
		},
		{
			name:           "invalid regex entries are skipped, valid ones still applied",
			rfLabels:       map[string]string{"app": "myapp", "other": "y"},
			whitelist:      []string{"(invalid", "^app$"},
			wantIncluded:   map[string]string{"app": "myapp"},
			wantExcludedAt: []string{"other"},
		},
		{
			name:           "whitelist matching nothing yields no custom labels",
			rfLabels:       map[string]string{"app": "myapp"},
			whitelist:      []string{"^nomatch$"},
			wantIncluded:   map[string]string{},
			wantExcludedAt: []string{"app"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)

			// Bootstrapping, no exporter, no sentinels: minimal Ensure()
			// call graph (mirrors TestHandleSkipReconcileAnnotation).
			rf := generateRF(false, true)
			rf.Labels = test.rfLabels
			rf.Spec.LabelWhitelist = test.whitelist

			config := generateConfig()
			mk := noAutoscalerState(noAppliedSecret(&mK8SService.Services{}))
			// CheckAndHeal always defers updateStatus, on every return path.
			mk.On("UpdateRedisFailoverStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
			mrfc := &mRFService.RedisFailoverCheck{}
			mrfh := &mRFService.RedisFailoverHeal{}
			mrfh.On("AbortOrphanedFailover", mock.Anything, mock.Anything).Maybe().Return(false, nil)
			mrfh.On("ApplyPassword", mock.Anything, mock.Anything, mock.Anything).Maybe().Return(true, false, nil)
			mrfh.On("ApplySentinelPassword", mock.Anything, mock.Anything).Maybe().Return(true, nil)
			mrfs := &mRFService.RedisFailoverClient{}

			var gotLabels map[string]string
			captureLabels := mock.MatchedBy(func(labels map[string]string) bool {
				gotLabels = labels
				return true
			})

			mrfs.On("EnsureRedisService", rf, mock.Anything, mock.Anything).Once().Return(nil)
			mrfs.On("EnsureNotPresentSentinelResources", rf).Once().Return(nil)
			mrfs.On("EnsureRedisMasterService", rf, captureLabels, mock.Anything).Once().Return(nil)
			mrfs.On("EnsureRedisSlaveService", rf, mock.Anything, mock.Anything).Once().Return(nil)
			mrfs.On("EnsureRedisConfigMap", rf, mock.Anything, mock.Anything).Once().Return(nil)
			mrfs.On("EnsureRedisShutdownConfigMap", rf, mock.Anything, mock.Anything).Once().Return(nil)
			mrfs.On("EnsureRedisReadinessConfigMap", rf, mock.Anything, mock.Anything).Once().Return(nil)
			mrfs.On("EnsureRedisStatefulset", rf, mock.Anything, mock.Anything).Once().Return(nil)
			mk.On("PatchRedisFailoverFinalizers", mock.Anything, rf.Namespace, rf.Name, mock.Anything, mock.Anything).Once().Return(nil)

			mrfc.On("IsRedisRunning", rf).Once().Return(false)
			// No redis pod is a stale Pending pod to delete.
			mk.On("GetStatefulSetPods", rf.Namespace, mock.Anything).Once().Return(&corev1.PodList{}, nil)

			handler := rfOperator.NewRedisFailoverHandler(config, mrfs, mrfc, mrfh, mk, metrics.Dummy, log.Dummy)
			err := handler.Handle(context.Background(), rf)
			require.NoError(t, err)

			if assert.NotNil(gotLabels) {
				assert.Equal(operatorNameMirror, gotLabels[rfLabelManagedByKeyMirror])
				assert.Equal(rf.Name, gotLabels[rfLabelNameKeyMirror])
				for k, v := range test.wantIncluded {
					assert.Equal(v, gotLabels[k], "expected label %q=%q to be kept", k, v)
				}
				for _, k := range test.wantExcludedAt {
					_, ok := gotLabels[k]
					assert.False(ok, "expected label %q to be filtered out", k)
				}
			}

			mrfs.AssertExpectations(t)
			mrfc.AssertExpectations(t)
			mk.AssertExpectations(t)
		})
	}
}

// TestHandleAddsFinalizerOnFreshRF verifies that Handle registers
// redisFailoverFinalizer on a RedisFailover that does not yet have it, adding
// it to whatever finalizers were already present rather than replacing them.
func TestHandleAddsFinalizerOnFreshRF(t *testing.T) {
	rf := generateRF(false, true)
	rf.Finalizers = []string{"some.other/finalizer"}

	config := generateConfig()
	mk := noAutoscalerState(noAppliedSecret(&mK8SService.Services{}))
	mrfc := &mRFService.RedisFailoverCheck{}
	mrfh := &mRFService.RedisFailoverHeal{}
	mrfh.On("AbortOrphanedFailover", mock.Anything, mock.Anything).Maybe().Return(false, nil)
	mrfh.On("ApplyPassword", mock.Anything, mock.Anything, mock.Anything).Maybe().Return(true, false, nil)
	mrfh.On("ApplySentinelPassword", mock.Anything, mock.Anything).Maybe().Return(true, nil)
	mrfs := &mRFService.RedisFailoverClient{}

	mk.On("PatchRedisFailoverFinalizers", fromReconcile, rf.Namespace, rf.Name,
		[]string{"some.other/finalizer", redisFailoverFinalizerMirror}, mock.Anything).Once().Return(nil)
	// CheckAndHeal always defers updateStatus, on every return path.
	mk.On("UpdateRedisFailoverStatus", fromReconcile, mock.Anything, mock.Anything, mock.Anything).Return()

	mrfs.On("EnsureRedisService", rf, mock.Anything, mock.Anything).Once().Return(nil)
	mrfs.On("EnsureNotPresentSentinelResources", rf).Once().Return(nil)
	mrfs.On("EnsureRedisMasterService", rf, mock.Anything, mock.Anything).Once().Return(nil)
	mrfs.On("EnsureRedisSlaveService", rf, mock.Anything, mock.Anything).Once().Return(nil)
	mrfs.On("EnsureRedisConfigMap", rf, mock.Anything, mock.Anything).Once().Return(nil)
	mrfs.On("EnsureRedisShutdownConfigMap", rf, mock.Anything, mock.Anything).Once().Return(nil)
	mrfs.On("EnsureRedisReadinessConfigMap", rf, mock.Anything, mock.Anything).Once().Return(nil)
	mrfs.On("EnsureRedisStatefulset", rf, mock.Anything, mock.Anything).Once().Return(nil)
	mrfc.On("IsRedisRunning", rf).Once().Return(false)
	// No redis pod is a stale Pending pod to delete.
	mk.On("GetStatefulSetPods", rf.Namespace, mock.Anything).Once().Return(&corev1.PodList{}, nil)

	handler := rfOperator.NewRedisFailoverHandler(config, mrfs, mrfc, mrfh, mk, metrics.Dummy, log.Dummy)
	err := handler.Handle(reconcileCtx(), rf)

	require.NoError(t, err)
	mk.AssertExpectations(t)
	mrfs.AssertExpectations(t)
	mrfc.AssertExpectations(t)
}

// TestHandleDeletionCleansUpMetricsAndRemovesFinalizer verifies that Handle,
// when given a RedisFailover with a DeletionTimestamp and the finalizer still
// present, cleans up its cluster_ok metrics series and removes the finalizer
// (leaving any other finalizers intact) without ever calling Ensure or
// CheckAndHeal.
func TestHandleDeletionCleansUpMetricsAndRemovesFinalizer(t *testing.T) {
	assert := assert.New(t)

	rf := generateRF(false, true)
	now := metav1.NewTime(time.Now())
	rf.DeletionTimestamp = &now
	rf.Finalizers = []string{"some.other/finalizer", redisFailoverFinalizerMirror}

	config := generateConfig()
	mk := noAutoscalerState(noAppliedSecret(&mK8SService.Services{}))
	mrfc := &mRFService.RedisFailoverCheck{}
	mrfh := &mRFService.RedisFailoverHeal{}
	mrfh.On("AbortOrphanedFailover", mock.Anything, mock.Anything).Maybe().Return(false, nil)
	mrfh.On("ApplyPassword", mock.Anything, mock.Anything, mock.Anything).Maybe().Return(true, false, nil)
	mrfh.On("ApplySentinelPassword", mock.Anything, mock.Anything).Maybe().Return(true, nil)
	mrfs := &mRFService.RedisFailoverClient{}
	mClient := &fakeRecorder{Recorder: metrics.Dummy}

	mk.On("PatchRedisFailoverFinalizers", fromReconcile, rf.Namespace, rf.Name,
		[]string{"some.other/finalizer"}, mock.Anything).Once().Return(nil)

	handler := rfOperator.NewRedisFailoverHandler(config, mrfs, mrfc, mrfh, mk, mClient, log.Dummy)
	err := handler.Handle(reconcileCtx(), rf)

	require.NoError(t, err)
	assert.Equal([]string{rf.Namespace + "/" + rf.Name}, mClient.deleteClusterCalls)
	mk.AssertExpectations(t)
	mrfs.AssertNotCalled(t, "EnsureRedisService", mock.Anything, mock.Anything, mock.Anything)
	mrfc.AssertNotCalled(t, "IsRedisRunning", mock.Anything)
}

// TestHandleDeletionWithoutFinalizerIsNoop verifies that Handle does nothing
// (no metrics cleanup, no finalizer patch) for a RedisFailover that already
// has its DeletionTimestamp set but no longer carries redisFailoverFinalizer -
// i.e. cleanup already ran on a previous reconcile.
func TestHandleDeletionWithoutFinalizerIsNoop(t *testing.T) {
	assert := assert.New(t)

	rf := generateRF(false, true)
	now := metav1.NewTime(time.Now())
	rf.DeletionTimestamp = &now
	rf.Finalizers = []string{"some.other/finalizer"}

	config := generateConfig()
	mk := noAutoscalerState(noAppliedSecret(&mK8SService.Services{}))
	mrfc := &mRFService.RedisFailoverCheck{}
	mrfh := &mRFService.RedisFailoverHeal{}
	mrfh.On("AbortOrphanedFailover", mock.Anything, mock.Anything).Maybe().Return(false, nil)
	mrfh.On("ApplyPassword", mock.Anything, mock.Anything, mock.Anything).Maybe().Return(true, false, nil)
	mrfh.On("ApplySentinelPassword", mock.Anything, mock.Anything).Maybe().Return(true, nil)
	mrfs := &mRFService.RedisFailoverClient{}
	mClient := &fakeRecorder{Recorder: metrics.Dummy}

	handler := rfOperator.NewRedisFailoverHandler(config, mrfs, mrfc, mrfh, mk, mClient, log.Dummy)
	err := handler.Handle(context.Background(), rf)

	require.NoError(t, err)
	assert.Empty(mClient.deleteClusterCalls)
	mk.AssertNotCalled(t, "PatchRedisFailoverFinalizers", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	mrfs.AssertNotCalled(t, "EnsureRedisService", mock.Anything, mock.Anything, mock.Anything)
	mrfc.AssertNotCalled(t, "IsRedisRunning", mock.Anything)
}

// TestHandleFinalizerRegistrationErrorPropagates verifies that Handle stops
// and returns the error when adding the finalizer to a fresh RedisFailover
// fails, without going on to Validate/Ensure/CheckAndHeal.
func TestHandleFinalizerRegistrationErrorPropagates(t *testing.T) {
	assert := assert.New(t)

	rf := generateRF(false, true)
	patchErr := errors.New("patch boom")

	config := generateConfig()
	mk := noAutoscalerState(noAppliedSecret(&mK8SService.Services{}))
	mrfc := &mRFService.RedisFailoverCheck{}
	mrfh := &mRFService.RedisFailoverHeal{}
	mrfh.On("AbortOrphanedFailover", mock.Anything, mock.Anything).Maybe().Return(false, nil)
	mrfh.On("ApplyPassword", mock.Anything, mock.Anything, mock.Anything).Maybe().Return(true, false, nil)
	mrfh.On("ApplySentinelPassword", mock.Anything, mock.Anything).Maybe().Return(true, nil)
	mrfs := &mRFService.RedisFailoverClient{}

	mk.On("PatchRedisFailoverFinalizers", mock.Anything, rf.Namespace, rf.Name,
		[]string{redisFailoverFinalizerMirror}, mock.Anything).Once().Return(patchErr)

	handler := rfOperator.NewRedisFailoverHandler(config, mrfs, mrfc, mrfh, mk, metrics.Dummy, log.Dummy)
	err := handler.Handle(context.Background(), rf)

	assert.Equal(patchErr, err)
	mk.AssertExpectations(t)
	mrfs.AssertNotCalled(t, "EnsureRedisService", mock.Anything, mock.Anything, mock.Anything)
	mrfc.AssertNotCalled(t, "IsRedisRunning", mock.Anything)
}

// TestHandleDeletionFinalizerRemovalErrorPropagates verifies that Handle
// propagates an error from removing the finalizer during deletion cleanup,
// after DeleteCluster has already been called.
func TestHandleDeletionFinalizerRemovalErrorPropagates(t *testing.T) {
	assert := assert.New(t)

	rf := generateRF(false, true)
	now := metav1.NewTime(time.Now())
	rf.DeletionTimestamp = &now
	rf.Finalizers = []string{redisFailoverFinalizerMirror}
	patchErr := errors.New("patch boom")

	config := generateConfig()
	mk := noAutoscalerState(noAppliedSecret(&mK8SService.Services{}))
	mrfc := &mRFService.RedisFailoverCheck{}
	mrfh := &mRFService.RedisFailoverHeal{}
	mrfh.On("AbortOrphanedFailover", mock.Anything, mock.Anything).Maybe().Return(false, nil)
	mrfh.On("ApplyPassword", mock.Anything, mock.Anything, mock.Anything).Maybe().Return(true, false, nil)
	mrfh.On("ApplySentinelPassword", mock.Anything, mock.Anything).Maybe().Return(true, nil)
	mrfs := &mRFService.RedisFailoverClient{}
	mClient := &fakeRecorder{Recorder: metrics.Dummy}

	mk.On("PatchRedisFailoverFinalizers", mock.Anything, rf.Namespace, rf.Name, []string{}, mock.Anything).Once().Return(patchErr)

	handler := rfOperator.NewRedisFailoverHandler(config, mrfs, mrfc, mrfh, mk, mClient, log.Dummy)
	err := handler.Handle(context.Background(), rf)

	assert.Equal(patchErr, err)
	assert.Equal([]string{rf.Namespace + "/" + rf.Name}, mClient.deleteClusterCalls)
	mk.AssertExpectations(t)
}

// TestHandleRecordsClusterMetrics verifies Handle reports the RedisFailover's
// health via mClient.SetClusterOK/SetClusterError - the signal actually used
// to know a failover succeeded or failed - rather than just exercising these
// as no-ops against metrics.Dummy like every other test in this package.
func TestHandleRecordsClusterMetrics(t *testing.T) {
	tests := []struct {
		name             string
		setup            func(rf *redisfailoverv1.RedisFailover, mrfs *mRFService.RedisFailoverClient, mrfc *mRFService.RedisFailoverCheck)
		extraMetricsStub func(mrec *mMetrics.Recorder)
		wantMethod       string
	}{
		{
			name: "successful reconcile reports cluster OK",
			setup: func(rf *redisfailoverv1.RedisFailover, mrfs *mRFService.RedisFailoverClient, mrfc *mRFService.RedisFailoverCheck) {
				mrfs.On("EnsureRedisService", rf, mock.Anything, mock.Anything).Once().Return(nil)
				mrfs.On("EnsureNotPresentSentinelResources", rf).Once().Return(nil)
				mrfs.On("EnsureRedisMasterService", rf, mock.Anything, mock.Anything).Once().Return(nil)
				mrfs.On("EnsureRedisSlaveService", rf, mock.Anything, mock.Anything).Once().Return(nil)
				mrfs.On("EnsureRedisConfigMap", rf, mock.Anything, mock.Anything).Once().Return(nil)
				mrfs.On("EnsureRedisShutdownConfigMap", rf, mock.Anything, mock.Anything).Once().Return(nil)
				mrfs.On("EnsureRedisReadinessConfigMap", rf, mock.Anything, mock.Anything).Once().Return(nil)
				mrfs.On("EnsureRedisStatefulset", rf, mock.Anything, mock.Anything).Once().Return(nil)
				mrfc.On("IsRedisRunning", rf).Once().Return(false)
			},
			extraMetricsStub: func(mrec *mMetrics.Recorder) {
				// checkAndHealBootstrapMode also records a redis-check metric
				// for the "not all replicas running" branch it takes here.
				mrec.On("RecordRedisCheck", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Once()
			},
			wantMethod: "SetClusterOK",
		},
		{
			name: "validation failure reports cluster error",
			setup: func(rf *redisfailoverv1.RedisFailover, _ *mRFService.RedisFailoverClient, _ *mRFService.RedisFailoverCheck) {
				rf.Name = "this-name-is-far-too-long-to-pass-the-forty-eight-character-limit"
			},
			wantMethod: "SetClusterError",
		},
		{
			name: "ensure failure reports cluster error",
			setup: func(rf *redisfailoverv1.RedisFailover, mrfs *mRFService.RedisFailoverClient, _ *mRFService.RedisFailoverCheck) {
				mrfs.On("EnsureRedisService", rf, mock.Anything, mock.Anything).Once().Return(errors.New("ensure boom"))
			},
			wantMethod: "SetClusterError",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rf := generateRF(false, true)
			config := generateConfig()
			mk := noAutoscalerState(noAppliedSecret(&mK8SService.Services{}))
			// Reached only by the successful-reconcile case (CheckAndHeal always
			// defers updateStatus), but harmless to configure unconditionally.
			mk.On("UpdateRedisFailoverStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
			// No redis pod is a stale Pending pod to delete.
			mk.On("GetStatefulSetPods", rf.Namespace, mock.Anything).Maybe().Return(&corev1.PodList{}, nil)
			mrfc := &mRFService.RedisFailoverCheck{}
			mrfh := &mRFService.RedisFailoverHeal{}
			mrfh.On("AbortOrphanedFailover", mock.Anything, mock.Anything).Maybe().Return(false, nil)
			mrfh.On("ApplyPassword", mock.Anything, mock.Anything, mock.Anything).Maybe().Return(true, false, nil)
			mrfh.On("ApplySentinelPassword", mock.Anything, mock.Anything).Maybe().Return(true, nil)
			mrfs := &mRFService.RedisFailoverClient{}
			test.setup(rf, mrfs, mrfc)

			// Finalizer registration runs before validation/Ensure/CheckAndHeal,
			// so every case here triggers it on this fixture, which starts with
			// no finalizers.
			mk.On("PatchRedisFailoverFinalizers", mock.Anything, rf.Namespace, rf.Name, mock.Anything, mock.Anything).Once().Return(nil)

			mrec := &mMetrics.Recorder{}
			mrec.On(test.wantMethod, rf.Namespace, rf.Name).Once()
			if test.extraMetricsStub != nil {
				test.extraMetricsStub(mrec)
			}

			handler := rfOperator.NewRedisFailoverHandler(config, mrfs, mrfc, mrfh, mk, mrec, log.Dummy)
			_ = handler.Handle(context.Background(), rf)

			mrec.AssertExpectations(t)
		})
	}
}
