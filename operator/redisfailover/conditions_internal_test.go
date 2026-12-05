package redisfailover

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	redisfailoverv1 "github.com/saremox/redis-operator/api/redisfailover/v1"
	"github.com/saremox/redis-operator/log"
	mMetrics "github.com/saremox/redis-operator/mocks/metrics"
	mRFService "github.com/saremox/redis-operator/mocks/operator/redisfailover/service"
	mK8SService "github.com/saremox/redis-operator/mocks/service/k8s"
)

func condition(conditionType string, status bool, reason string) metav1.Condition {
	c := metav1.Condition{Type: conditionType, Status: metav1.ConditionFalse, Reason: reason, LastTransitionTime: metav1.Unix(100, 0), ObservedGeneration: 1}
	if status {
		c.Status = metav1.ConditionTrue
	}
	return c
}

var readyConditions = []metav1.Condition{
	condition(redisfailoverv1.ConditionReady, true, redisfailoverv1.ReasonHealthy),
	condition(redisfailoverv1.ConditionProgressing, false, redisfailoverv1.ReasonReconcileComplete),
	condition(redisfailoverv1.ConditionDegraded, false, redisfailoverv1.ReasonHealthy),
}

func TestSetConditions(t *testing.T) {
	type want struct {
		ready, progressing, degraded string // "True:Reason", or "" for no condition
	}
	tests := []struct {
		name     string
		observed redisfailoverv1.RedisFailoverStatus
		status   redisfailoverv1.RedisFailoverStatus
		invalid  bool
		want     want
		events   []string
	}{
		{
			name:   "new and healthy",
			status: redisfailoverv1.RedisFailoverStatus{State: redisfailoverv1.HealthyState},
			want:   want{"True:Healthy", "False:ReconcileComplete", "False:Healthy"},
			events: []string{"Normal Healthy The master and its replicas are healthy"},
		},
		{
			name:     "healthy with a rollout wait",
			observed: redisfailoverv1.RedisFailoverStatus{State: redisfailoverv1.HealthyState, Conditions: readyConditions},
			status:   redisfailoverv1.RedisFailoverStatus{State: redisfailoverv1.HealthyState, Message: "rollout waits"},
			want:     want{"True:Healthy", "True:Waiting", "False:Healthy"},
		},
		{
			name:   "new and not healthy yet",
			status: redisfailoverv1.RedisFailoverStatus{State: redisfailoverv1.NotHealthyState, Message: "no redis pod running"},
			want:   want{"False:Initializing", "True:Initializing", "False:Initializing"},
		},
		{
			name:     "ready before, not healthy now",
			observed: redisfailoverv1.RedisFailoverStatus{State: redisfailoverv1.HealthyState, Conditions: readyConditions},
			status:   redisfailoverv1.RedisFailoverStatus{State: redisfailoverv1.NotHealthyState, Message: "failover failed"},
			want:     want{"False:NotHealthy", "True:Healing", "True:NotHealthy"},
			events:   []string{"Warning NotHealthy failover failed"},
		},
		{
			name:     "status from an operator without conditions",
			observed: redisfailoverv1.RedisFailoverStatus{State: redisfailoverv1.NotHealthyState},
			status:   redisfailoverv1.RedisFailoverStatus{State: redisfailoverv1.NotHealthyState, Message: "redis quorum not running"},
			want:     want{"False:NotHealthy", "True:Healing", "True:NotHealthy"},
			events:   []string{"Warning NotHealthy redis quorum not running"},
		},
		{
			name:     "invalid spec keeps Degraded",
			observed: redisfailoverv1.RedisFailoverStatus{State: redisfailoverv1.HealthyState, Conditions: readyConditions},
			status:   redisfailoverv1.RedisFailoverStatus{State: redisfailoverv1.NotHealthyState, Message: "bad spec"},
			invalid:  true,
			want:     want{"False:InvalidSpec", "False:InvalidSpec", "False:Healthy"},
			events:   []string{"Warning InvalidSpec bad spec"},
		},
		{
			name: "end of a pause",
			observed: redisfailoverv1.RedisFailoverStatus{State: redisfailoverv1.HealthyState, Conditions: append(append([]metav1.Condition{}, readyConditions...),
				condition(redisfailoverv1.ConditionReconciliationPaused, true, redisfailoverv1.ReasonSkipReconcile))},
			status: redisfailoverv1.RedisFailoverStatus{State: redisfailoverv1.HealthyState},
			want:   want{"True:Healthy", "False:ReconcileComplete", "False:Healthy"},
			events: []string{"Normal ReconciliationResumed the " + skipReconcileAnnotation + " annotation is gone, so the reconcile continues"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := record.NewFakeRecorder(10)
			h := &RedisFailoverHandler{events: recorder}
			rf := &redisfailoverv1.RedisFailover{ObjectMeta: metav1.ObjectMeta{Generation: 2}, Status: tt.status}

			setConditions(rf, tt.observed, tt.invalid)
			h.recordConditionEvents(rf, tt.observed.Conditions)

			got := func(conditionType string) string {
				c := meta.FindStatusCondition(rf.Status.Conditions, conditionType)
				if c == nil {
					return ""
				}
				return string(c.Status) + ":" + c.Reason
			}
			assert.Equal(t, tt.want, want{got(redisfailoverv1.ConditionReady), got(redisfailoverv1.ConditionProgressing), got(redisfailoverv1.ConditionDegraded)})
			assert.Nil(t, meta.FindStatusCondition(rf.Status.Conditions, redisfailoverv1.ConditionReconciliationPaused))
			assert.Equal(t, int64(2), rf.Status.ObservedGeneration)
			assert.Equal(t, int64(2), meta.FindStatusCondition(rf.Status.Conditions, redisfailoverv1.ConditionReady).ObservedGeneration)
			close(recorder.Events)
			var events []string
			for e := range recorder.Events {
				events = append(events, e)
			}
			assert.Equal(t, tt.events, events)
		})
	}
}

// A condition whose status stays keeps its lastTransitionTime, so the
// status of a steady RedisFailover does not change at each reconcile.
func TestSetConditionsKeepsTransitionTime(t *testing.T) {
	observed := redisfailoverv1.RedisFailoverStatus{State: redisfailoverv1.HealthyState, ObservedGeneration: 1, Conditions: readyConditions}
	rf := &redisfailoverv1.RedisFailover{ObjectMeta: metav1.ObjectMeta{Generation: 1}, Status: redisfailoverv1.RedisFailoverStatus{State: redisfailoverv1.HealthyState}}

	setConditions(rf, observed, false)

	assert.True(t, statusEqual(rf.Status, observed))
}

// The pause writes the status and records an Event once, not at each
// reconcile while the annotation stays.
func TestReportPaused(t *testing.T) {
	mk := &mK8SService.Services{}
	recorder := record.NewFakeRecorder(10)
	h := NewRedisFailoverHandler(Config{}, &mRFService.RedisFailoverClient{}, &mRFService.RedisFailoverCheck{}, &mRFService.RedisFailoverHeal{}, mk, &mMetrics.Recorder{}, log.Dummy)
	h.events = recorder
	rf := &redisfailoverv1.RedisFailover{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "testns", Generation: 3, Annotations: map[string]string{skipReconcileAnnotation: "true"}},
		Status:     redisfailoverv1.RedisFailoverStatus{State: redisfailoverv1.HealthyState, ObservedGeneration: 2, Conditions: readyConditions},
	}
	mk.On("UpdateRedisFailoverStatus", mock.Anything, "testns", rf, mock.Anything).Once().Return()

	h.reportPaused(context.Background(), rf)
	h.reportPaused(context.Background(), rf)

	mk.AssertExpectations(t)
	require.Len(t, recorder.Events, 1)
	assert.Contains(t, <-recorder.Events, "Normal ReconciliationPaused")
	assert.True(t, meta.IsStatusConditionTrue(rf.Status.Conditions, redisfailoverv1.ConditionReconciliationPaused))
	// The spec of generation 3 is not reconciled, so tools still see an old status.
	assert.Equal(t, int64(2), rf.Status.ObservedGeneration)
}
