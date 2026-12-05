package v1

// Condition types of status.conditions. The reasons are stable, so that
// alerts and scripts can match them.
const (
	// ConditionReady is True when the master and its replicas are healthy.
	ConditionReady = "Ready"
	// ConditionProgressing is True while the operator creates, heals or
	// waits on a step, for example a pod rollout.
	ConditionProgressing = "Progressing"
	// ConditionDegraded is True when a RedisFailover that was ready before
	// fails a check. The master can still serve clients.
	ConditionDegraded = "Degraded"
	// ConditionReconciliationPaused is True while the skip-reconcile
	// annotation stops the reconcile. The other conditions then keep the
	// values of the last reconcile.
	ConditionReconciliationPaused = "ReconciliationPaused"
)

// Reasons of the conditions.
const (
	ReasonHealthy           = "Healthy"
	ReasonNotHealthy        = "NotHealthy"
	ReasonInitializing      = "Initializing"
	ReasonInvalidSpec       = "InvalidSpec"
	ReasonHealing           = "Healing"
	ReasonWaiting           = "Waiting"
	ReasonReconcileComplete = "ReconcileComplete"
	ReasonSkipReconcile     = "SkipReconcileAnnotation"
)
