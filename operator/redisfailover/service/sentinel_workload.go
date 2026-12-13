package service

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	redisfailoverv1 "github.com/saremox/redis-operator/api/redisfailover/v1"
	"github.com/saremox/redis-operator/operator/redisfailover/util"
	"github.com/saremox/redis-operator/service/k8s"
)

// GetSentinelHeadlessName returns the name of the headless Service of the
// Sentinel StatefulSet. The Service rfs-<NAME> has a cluster IP, which cannot
// change, so the StatefulSet needs a second Service for the pod DNS names.
func GetSentinelHeadlessName(rf *redisfailoverv1.RedisFailover) string {
	return generateName(sentinelHeadlessName, rf.Name)
}

// generateSentinelStatefulSet returns the Sentinel StatefulSet with replicas
// pods and the pod template of the Sentinel Deployment.
func generateSentinelStatefulSet(rf *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference, replicas int32) *appsv1.StatefulSet {
	d := generateSentinelDeployment(rf, labels, ownerRefs)
	return &appsv1.StatefulSet{
		ObjectMeta: d.ObjectMeta,
		Spec: appsv1.StatefulSetSpec{
			ServiceName: GetSentinelHeadlessName(rf),
			Replicas:    &replicas,
			Selector:    d.Spec.Selector,
			Template:    d.Spec.Template,
			// A Sentinel is ready only after the operator configures it. With
			// OrderedReady, the second pod waits for that, so the pods start
			// together.
			PodManagementPolicy: appsv1.ParallelPodManagement,
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
				Type: appsv1.RollingUpdateStatefulSetStrategyType,
			},
		},
	}
}

// generateSentinelHeadlessService returns the Service that gives each pod of
// the Sentinel StatefulSet a DNS name. It publishes the pods that are not
// ready, because a Sentinel is not ready until the operator configures it.
func generateSentinelHeadlessService(rf *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) *corev1.Service {
	selectorLabels := generateSelectorLabels(sentinelRoleName, rf.Name)
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:            GetSentinelHeadlessName(rf),
			Namespace:       rf.Namespace,
			Labels:          util.MergeLabels(labels, selectorLabels),
			OwnerReferences: ownerRefs,
		},
		Spec: corev1.ServiceSpec{
			Type:                     corev1.ServiceTypeClusterIP,
			ClusterIP:                corev1.ClusterIPNone,
			PublishNotReadyAddresses: true,
			Selector:                 selectorLabels,
			Ports: []corev1.ServicePort{{
				Name:       "sentinel",
				Port:       26379,
				TargetPort: intstr.FromInt32(26379),
				Protocol:   corev1.ProtocolTCP,
			}},
		},
	}
}

// sentinelWorkloads holds the Sentinel Deployment and StatefulSet of this
// RedisFailover. A workload that does not exist, or that another owner
// controls, is nil. A workload without a controller counts, because
// CreateOrUpdate takes it over as for the other objects.
type sentinelWorkloads struct {
	deployment  *appsv1.Deployment
	statefulSet *appsv1.StatefulSet
}

func (r *RedisFailoverKubeClient) getSentinelWorkloads(rf *redisfailoverv1.RedisFailover) (sentinelWorkloads, error) {
	var w sentinelWorkloads
	name := GetSentinelName(rf)
	d, err := r.K8SService.GetDeployment(rf.Namespace, name)
	switch {
	case err == nil && notControlledByOther(d, rf):
		w.deployment = d
	case err != nil && !apierrors.IsNotFound(err):
		return w, err
	}
	s, err := r.K8SService.GetStatefulSet(rf.Namespace, name)
	switch {
	case err == nil && notControlledByOther(s, rf):
		w.statefulSet = s
	case err != nil && !apierrors.IsNotFound(err):
		return w, err
	}
	return w, nil
}

func notControlledByOther(obj metav1.Object, rf *redisfailoverv1.RedisFailover) bool {
	c := metav1.GetControllerOf(obj)
	return c == nil || c.UID == rf.UID
}

// sentinelReplicas returns the replicas of the old workload, the one that
// sentinel.workload does not name, and of the new workload. A change of
// sentinel.workload moves one Sentinel for each call, and only when settled
// is true. The sum stays at sentinel.replicas, so the quorum does not change.
// A move of all Sentinels at one time leaves no Sentinel that can fail over
// until the operator configures the new ones. The new workload never shrinks,
// because its Sentinels are the configured ones when an old workload comes
// back, for example from a restore.
func sentinelReplicas(want int32, old *int32, current int32, settled bool) (oldReplicas, newReplicas int32) {
	if old == nil {
		return 0, want
	}
	oldReplicas = min(*old, want)
	if settled && oldReplicas > 0 {
		oldReplicas--
	}
	newReplicas = max(want-oldReplicas, min(current, want))
	return want - newReplicas, newReplicas
}

// sentinelsSettled reports whether each Sentinel workload has the pods of its
// spec and each Sentinel pod is ready. The default readiness probe passes
// only when the Sentinel monitors a master and SENTINEL CKQUORUM succeeds.
// The next Sentinel moves only then, so the operator has configured each new
// Sentinel. The other Sentinels can still count a moved Sentinel. That keeps
// a majority, because each new Sentinel knows only the Sentinels that run.
func sentinelsSettled(w sentinelWorkloads, pods []corev1.Pod, want int32) bool {
	if d := w.deployment; d != nil {
		n := ptr.Deref(d.Spec.Replicas, 1)
		if d.Status.ObservedGeneration < d.Generation || d.Status.Replicas != n || d.Status.ReadyReplicas != n {
			return false
		}
	}
	if s := w.statefulSet; s != nil {
		n := ptr.Deref(s.Spec.Replicas, 1)
		if s.Status.ObservedGeneration < s.Generation || s.Status.Replicas != n || s.Status.ReadyReplicas != n {
			return false
		}
	}
	if len(pods) != int(want) {
		return false
	}
	for i := range pods {
		if pods[i].DeletionTimestamp != nil || !util.PodIsReady(&pods[i]) {
			return false
		}
	}
	return true
}

// ensureSentinelWorkload creates or updates the workload that
// sentinel.workload names. While the other workload has Sentinels, it moves
// them one at a time, and deletes the other workload when it has none.
func (r *RedisFailoverKubeClient) ensureSentinelWorkload(rf *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error {
	w, err := r.getSentinelWorkloads(rf)
	if err != nil {
		return err
	}
	password, err := k8s.GetSentinelPassword(r.K8SService, rf)
	if err != nil {
		return err
	}
	oldReplicas, newReplicas, err := r.sentinelMove(rf, w)
	if err != nil {
		return err
	}

	if rf.SentinelStatefulSet() {
		if err := r.ensureSentinelHeadlessService(rf, labels, ownerRefs); err != nil {
			return err
		}
		if err := r.ensureOldSentinelDeployment(rf, ownerRefs, w.deployment, oldReplicas); err != nil {
			return err
		}
		s := generateSentinelStatefulSet(rf, labels, ownerRefs, newReplicas)
		setSentinelAuthChecksum(rf, &s.Spec.Template, password)
		err := r.K8SService.CreateOrUpdateStatefulSet(rf.Namespace, s)
		r.setEnsureOperationMetrics(s.Namespace, s.Name, "StatefulSet", rf.Name, err)
		return err
	}

	if err := r.ensureOldSentinelStatefulSet(rf, ownerRefs, w.statefulSet, oldReplicas); err != nil {
		return err
	}
	d := generateSentinelDeployment(rf, labels, ownerRefs)
	d.Spec.Replicas = &newReplicas
	setSentinelAuthChecksum(rf, &d.Spec.Template, password)
	err = r.K8SService.CreateOrUpdateDeployment(rf.Namespace, d)
	r.setEnsureOperationMetrics(d.Namespace, d.Name, "Deployment", rf.Name, err)
	return err
}

// noRedisPodTerminates reports whether no Redis pod terminates. The preStop
// hook of the master sends SENTINEL FAILOVER, and the Sentinel that accepts
// it must not stop before the other Sentinels know the new master.
func (r *RedisFailoverKubeClient) noRedisPodTerminates(rf *redisfailoverv1.RedisFailover) (bool, error) {
	pods, err := r.K8SService.GetStatefulSetPods(rf.Namespace, GetRedisName(rf))
	if err != nil {
		return false, err
	}
	for i := range pods.Items {
		if pods.Items[i].DeletionTimestamp != nil {
			return false, nil
		}
	}
	return true, nil
}

// sentinelMove returns the replicas of the old and of the new Sentinel
// workload for this reconcile.
func (r *RedisFailoverKubeClient) sentinelMove(rf *redisfailoverv1.RedisFailover, w sentinelWorkloads) (oldReplicas, newReplicas int32, err error) {
	want := rf.Spec.Sentinel.Replicas
	oldW, newW := w.deploymentReplicas(), w.statefulSetReplicas()
	if !rf.SentinelStatefulSet() {
		oldW, newW = newW, oldW
	}
	settled := false
	if oldW != nil {
		pods, err := r.K8SService.GetSentinelPods(rf.Namespace, GetSentinelName(rf))
		if err != nil {
			return 0, 0, err
		}
		if settled = sentinelsSettled(w, pods.Items, want); settled {
			if settled, err = r.noRedisPodTerminates(rf); err != nil {
				return 0, 0, err
			}
		}
	}
	oldReplicas, newReplicas = sentinelReplicas(want, oldW, ptr.Deref(newW, 0), settled)
	if oldW != nil && oldReplicas < *oldW {
		r.logger.WithField("redisfailover", rf.Name).WithField("namespace", rf.Namespace).
			Infof("Move one Sentinel to the new workload: %d Sentinels stay in the old workload", oldReplicas)
	}
	return oldReplicas, newReplicas, nil
}

// deploymentReplicas returns the spec replicas of the Deployment, or nil
// without a Deployment.
func (w sentinelWorkloads) deploymentReplicas() *int32 {
	if w.deployment == nil {
		return nil
	}
	return ptr.To(ptr.Deref(w.deployment.Spec.Replicas, 1))
}

// statefulSetReplicas returns the spec replicas of the StatefulSet, or nil
// without a StatefulSet.
func (w sentinelWorkloads) statefulSetReplicas() *int32 {
	if w.statefulSet == nil {
		return nil
	}
	return ptr.To(ptr.Deref(w.statefulSet.Spec.Replicas, 1))
}

// ensureOldSentinelDeployment scales the old Sentinel Deployment to replicas,
// or deletes it when it has no pod left. It keeps the stored pod template and
// strategy: a rollout of the old workload during the move could stop more
// Sentinels than the move allows.
func (r *RedisFailoverKubeClient) ensureOldSentinelDeployment(rf *redisfailoverv1.RedisFailover, ownerRefs []metav1.OwnerReference, stored *appsv1.Deployment, replicas int32) error {
	if stored == nil {
		return nil
	}
	if replicas == 0 && stored.Status.Replicas == 0 {
		return r.K8SService.DeleteDeployment(rf.Namespace, stored.Name)
	}
	d := stored.DeepCopy()
	d.OwnerReferences = ownerRefs
	d.Spec.Replicas = &replicas
	err := r.K8SService.CreateOrUpdateDeployment(rf.Namespace, d)
	r.setEnsureOperationMetrics(d.Namespace, d.Name, "Deployment", rf.Name, err)
	return err
}

// ensureOldSentinelStatefulSet scales the old Sentinel StatefulSet to
// replicas, or deletes it and its headless Service when it has no pod left.
// Like ensureOldSentinelDeployment, it keeps the stored pod template.
func (r *RedisFailoverKubeClient) ensureOldSentinelStatefulSet(rf *redisfailoverv1.RedisFailover, ownerRefs []metav1.OwnerReference, stored *appsv1.StatefulSet, replicas int32) error {
	if stored == nil {
		return nil
	}
	if replicas == 0 && stored.Status.Replicas == 0 {
		if err := r.K8SService.DeleteStatefulSet(rf.Namespace, stored.Name); err != nil {
			return err
		}
		return r.deleteSentinelHeadlessService(rf)
	}
	s := stored.DeepCopy()
	s.OwnerReferences = ownerRefs
	s.Spec.Replicas = &replicas
	err := r.K8SService.CreateOrUpdateStatefulSet(rf.Namespace, s)
	r.setEnsureOperationMetrics(s.Namespace, s.Name, "StatefulSet", rf.Name, err)
	return err
}

func (r *RedisFailoverKubeClient) ensureSentinelHeadlessService(rf *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error {
	svc := generateSentinelHeadlessService(rf, labels, ownerRefs)
	err := r.K8SService.CreateOrUpdateService(rf.Namespace, svc)
	r.setEnsureOperationMetrics(svc.Namespace, svc.Name, "Service", rf.Name, err)
	return err
}

// deleteSentinelHeadlessService deletes the headless Service of the Sentinel
// StatefulSet when this RedisFailover controls it.
func (r *RedisFailoverKubeClient) deleteSentinelHeadlessService(rf *redisfailoverv1.RedisFailover) error {
	name := GetSentinelHeadlessName(rf)
	if svc, err := r.K8SService.GetService(rf.Namespace, name); err == nil && metav1.IsControlledBy(svc, rf) {
		return r.K8SService.DeleteService(rf.Namespace, name)
	}
	return nil
}
