package redisfailover

import (
	"cmp"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	redisfailoverv1 "github.com/saremox/redis-operator/api/redisfailover/v1"
)

// Reasons of the Events of the heal steps.
const (
	eventMasterElected     = "MasterElected"
	eventFailover          = "Failover"
	eventFailoverFailed    = "FailoverFailed"
	eventMasterHandover    = "MasterHandover"
	eventRolloutPodDeleted = "RolloutPodDeleted"
	eventSentinelReset     = "SentinelReset"
	eventPasswordApplied   = "PasswordApplied"
)

// setConditions derives the conditions from State and Message. The checks
// set only these two fields, so one place keeps the conditions consistent.
// observed gives the conditions before the reconcile, which keep their
// lastTransitionTime while their status stays. invalid tells that the spec
// failed validation, so the operator did not check the cluster.
func setConditions(rf *redisfailoverv1.RedisFailover, observed redisfailoverv1.RedisFailoverStatus, invalid bool) {
	conditions := slices.Clone(observed.Conditions)
	set := func(conditionType string, status bool, reason, message string) {
		c := metav1.Condition{
			Type:               conditionType,
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            message,
			ObservedGeneration: rf.Generation,
		}
		if status {
			c.Status = metav1.ConditionTrue
		}
		meta.SetStatusCondition(&conditions, c)
	}
	message := rf.Status.Message
	switch {
	case invalid:
		// The operator did not look at the cluster, so Degraded keeps its value.
		set(redisfailoverv1.ConditionReady, false, redisfailoverv1.ReasonInvalidSpec, message)
		set(redisfailoverv1.ConditionProgressing, false, redisfailoverv1.ReasonInvalidSpec, message)
	case rf.Status.State == redisfailoverv1.HealthyState:
		set(redisfailoverv1.ConditionReady, true, redisfailoverv1.ReasonHealthy, message)
		if message != "" {
			// A Healthy state with a message is a wait or a hold of the
			// operator, for example in a pod rollout.
			set(redisfailoverv1.ConditionProgressing, true, redisfailoverv1.ReasonWaiting, message)
		} else {
			set(redisfailoverv1.ConditionProgressing, false, redisfailoverv1.ReasonReconcileComplete, "")
		}
		set(redisfailoverv1.ConditionDegraded, false, redisfailoverv1.ReasonHealthy, "")
	case initializing(observed):
		set(redisfailoverv1.ConditionReady, false, redisfailoverv1.ReasonInitializing, message)
		set(redisfailoverv1.ConditionProgressing, true, redisfailoverv1.ReasonInitializing, message)
		set(redisfailoverv1.ConditionDegraded, false, redisfailoverv1.ReasonInitializing, "")
	default:
		set(redisfailoverv1.ConditionReady, false, redisfailoverv1.ReasonNotHealthy, message)
		set(redisfailoverv1.ConditionProgressing, true, redisfailoverv1.ReasonHealing, message)
		set(redisfailoverv1.ConditionDegraded, true, redisfailoverv1.ReasonNotHealthy, message)
	}
	// A reconcile runs only without the skip-reconcile annotation.
	meta.RemoveStatusCondition(&conditions, redisfailoverv1.ConditionReconciliationPaused)
	rf.Status.Conditions = conditions
	rf.Status.ObservedGeneration = rf.Generation
}

// initializing reports whether the RedisFailover was never ready. A status
// without conditions but with a state comes from an operator version before
// the conditions, so that RedisFailover is not new.
func initializing(observed redisfailoverv1.RedisFailoverStatus) bool {
	ready := meta.FindStatusCondition(observed.Conditions, redisfailoverv1.ConditionReady)
	if ready == nil {
		return observed.State == ""
	}
	return ready.Reason == redisfailoverv1.ReasonInitializing
}

// statusEqual compares two statuses. Conditions is a slice, so == does not
// compile, and the API server returns times in seconds only.
func statusEqual(a, b redisfailoverv1.RedisFailoverStatus) bool {
	return equality.Semantic.DeepEqual(a, b)
}

// recordConditionEvents records an Event for the end of a pause and for each
// change of the Ready reason,
// and not for each reconcile, so a long outage gives one Event. The first
// reconcile of a new RedisFailover gives no Event for Initializing.
func (r *RedisFailoverHandler) recordConditionEvents(rf *redisfailoverv1.RedisFailover, before []metav1.Condition) {
	if meta.IsStatusConditionTrue(before, redisfailoverv1.ConditionReconciliationPaused) && meta.FindStatusCondition(rf.Status.Conditions, redisfailoverv1.ConditionReconciliationPaused) == nil {
		r.event(rf, corev1.EventTypeNormal, "ReconciliationResumed", "the "+skipReconcileAnnotation+" annotation is gone, so the reconcile continues")
	}
	old := meta.FindStatusCondition(before, redisfailoverv1.ConditionReady)
	current := meta.FindStatusCondition(rf.Status.Conditions, redisfailoverv1.ConditionReady)
	if current == nil || (old != nil && old.Reason == current.Reason) {
		return
	}
	switch current.Reason {
	case redisfailoverv1.ReasonInitializing:
		return
	case redisfailoverv1.ReasonHealthy:
		r.event(rf, corev1.EventTypeNormal, current.Reason, "The master and its replicas are healthy")
	default:
		r.event(rf, corev1.EventTypeWarning, current.Reason, cmp.Or(current.Message, current.Reason))
	}
}

// event records an Event on rf. The handler of a unit test can have no
// recorder.
func (r *RedisFailoverHandler) event(rf *redisfailoverv1.RedisFailover, eventType, reason, message string) {
	if r.events != nil {
		r.events.Event(rf, eventType, reason, message)
	}
}
