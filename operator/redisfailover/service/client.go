package service

import (
	"fmt"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	redisfailoverv1 "github.com/saremox/redis-operator/api/redisfailover/v1"
	"github.com/saremox/redis-operator/cmd/instance/acl"
	"github.com/saremox/redis-operator/log"
	"github.com/saremox/redis-operator/metrics"
	"github.com/saremox/redis-operator/operator/redisfailover/util"
	"github.com/saremox/redis-operator/service/k8s"
)

// RedisFailoverClient creates, updates and deletes the Kubernetes resources
// of a RedisFailover.
type RedisFailoverClient interface {
	EnsureSentinelService(rFailover *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error
	EnsureSentinelConfigMap(rFailover *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error
	EnsureSentinelWorkload(rFailover *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error
	EnsureRedisStatefulset(rFailover *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error
	EnsureRedisService(rFailover *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error
	EnsureRedisMasterService(rFailover *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error
	EnsureRedisSlaveService(rFailover *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error
	EnsureRedisShutdownConfigMap(rFailover *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error
	EnsureRedisReadinessConfigMap(rFailover *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error
	EnsureRedisConfigMap(rFailover *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error
	EnsureNotPresentSentinelResources(rFailover *redisfailoverv1.RedisFailover) error
}

// RedisFailoverKubeClient implements the required methods to talk with kubernetes.
type RedisFailoverKubeClient struct {
	K8SService    k8s.Services
	logger        log.Logger
	metricsClient metrics.Recorder
}

func NewRedisFailoverKubeClient(k8sService k8s.Services, logger log.Logger, metricsClient metrics.Recorder) *RedisFailoverKubeClient {
	return &RedisFailoverKubeClient{
		K8SService:    k8sService,
		logger:        logger,
		metricsClient: metricsClient,
	}
}

func generateSelectorLabels(component, name string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":      name,
		"app.kubernetes.io/component": component,
		"app.kubernetes.io/part-of":   appLabel,
	}
}

func generateRedisDefaultRoleLabel() map[string]string {
	return generateRedisSlaveRoleLabel()
}

func generateRedisMasterRoleLabel() map[string]string {
	return map[string]string{
		redisRoleLabelKey: redisRoleLabelMaster,
	}
}

func generateRedisSlaveRoleLabel() map[string]string {
	return map[string]string{
		redisRoleLabelKey: redisRoleLabelSlave,
	}
}

// EnsureSentinelService makes sure the sentinel service exists.
func (r *RedisFailoverKubeClient) EnsureSentinelService(rf *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error {
	svc := generateSentinelService(rf, labels, ownerRefs)
	err := r.K8SService.CreateOrUpdateService(rf.Namespace, svc)
	r.setEnsureOperationMetrics(svc.Namespace, svc.Name, "Service", rf.Name, err)
	return err
}

// EnsureSentinelConfigMap makes sure the sentinel configmap exists.
func (r *RedisFailoverKubeClient) EnsureSentinelConfigMap(rf *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error {
	cm := generateSentinelConfigMap(rf, labels, ownerRefs)
	err := r.K8SService.CreateOrUpdateConfigMap(rf.Namespace, cm)
	r.setEnsureOperationMetrics(cm.Namespace, cm.Name, "ConfigMap", rf.Name, err)
	return err
}

// EnsureSentinelWorkload makes sure the Sentinel Deployment or StatefulSet
// exists in the desired state, with its PodDisruptionBudget and its
// ServiceAccount.
func (r *RedisFailoverKubeClient) EnsureSentinelWorkload(rf *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error {
	if !rf.Spec.Sentinel.DisablePodDisruptionBudget {
		// A drain must leave a quorum of Sentinels, or no failover can start.
		minAvailable := pdbMinAvailable(rf.Spec.Sentinel.PodDisruptionBudgetMinAvailable, rf.Spec.Sentinel.Replicas, getQuorum(rf))
		if err := r.ensurePodDisruptionBudget(rf, sentinelName, sentinelRoleName, minAvailable, labels, ownerRefs); err != nil {
			return err
		}
	} else if err := r.deletePodDisruptionBudget(rf, sentinelName); err != nil {
		return err
	}

	// The operator creates a ServiceAccount only when the user did not set
	// one. The user creates and manages a ServiceAccount that the user sets.
	if rf.Spec.Sentinel.ServiceAccountName == "" {
		if err := r.ensureSentinelServiceAccount(rf, labels, ownerRefs); err != nil {
			return err
		}
	}

	if err := r.ensureSentinelWorkload(rf, labels, ownerRefs); err != nil {
		return err
	}
	return r.deleteUnusedSentinelServiceAccount(rf)
}

// deleteUnusedSentinelServiceAccount removes the ServiceAccount that the operator
// created before the user set sentinel.serviceAccountName. It waits until no
// Sentinel pod uses it, because the old ReplicaSet cannot recreate a pod without it.
func (r *RedisFailoverKubeClient) deleteUnusedSentinelServiceAccount(rf *redisfailoverv1.RedisFailover) error {
	name := GetSentinelServiceAccountName(rf)
	if rf.Spec.Sentinel.ServiceAccountName == "" || rf.Spec.Sentinel.ServiceAccountName == name {
		return nil
	}
	sa, err := r.K8SService.GetServiceAccount(rf.Namespace, name)
	if err != nil || !metav1.IsControlledBy(sa, rf) {
		return r.cleanupError(rf, "ServiceAccount", name, err)
	}
	pods, err := r.K8SService.GetSentinelPods(rf.Namespace, GetSentinelName(rf))
	if err != nil {
		return r.cleanupError(rf, "ServiceAccount", name, err)
	}
	for _, pod := range pods.Items {
		if pod.Spec.ServiceAccountName == name {
			return nil
		}
	}
	return r.cleanupError(rf, "ServiceAccount", name, r.K8SService.DeleteServiceAccount(rf.Namespace, name))
}

// ensureSentinelServiceAccount makes sure the auto-provisioned Sentinel ServiceAccount exists.
func (r *RedisFailoverKubeClient) ensureSentinelServiceAccount(rf *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error {
	sa := generateSentinelServiceAccount(rf, labels, ownerRefs)
	err := r.K8SService.CreateOrUpdateServiceAccount(rf.Namespace, sa)
	r.setEnsureOperationMetrics(sa.Namespace, sa.Name, "ServiceAccount", rf.Name, err)
	return err
}

// EnsureRedisStatefulset makes sure the redis statefulset exists in the desired state.
func (r *RedisFailoverKubeClient) EnsureRedisStatefulset(rf *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error {
	if !rf.Spec.Redis.DisablePodDisruptionBudget {
		minAvailable := pdbMinAvailable(rf.Spec.Redis.PodDisruptionBudgetMinAvailable, rf.Spec.Redis.Replicas, 2)
		if err := r.ensurePodDisruptionBudget(rf, redisName, redisRoleName, minAvailable, labels, ownerRefs); err != nil {
			return err
		}
	} else if err := r.deletePodDisruptionBudget(rf, redisName); err != nil {
		return err
	}

	password, err := k8s.GetRedisPassword(r.K8SService, rf)
	if err != nil {
		return err
	}

	aclUsers, err := k8s.GetRedisACLUsers(r.K8SService, rf)
	if err != nil {
		return err
	}
	// The pods check the users again at start. This check keeps a bad file
	// from a restart of the pods.
	if err := acl.Validate(aclUsers); err != nil {
		return fmt.Errorf("secret %q: %w", rf.Spec.Auth.ACLSecretPath, err)
	}

	ss := generateRedisStatefulSet(rf, labels, ownerRefs, password, aclUsers)
	err = r.K8SService.CreateOrUpdateStatefulSet(rf.Namespace, ss)

	r.setEnsureOperationMetrics(ss.Namespace, ss.Name, "StatefulSet", rf.Name, err)
	return err
}

// EnsureRedisConfigMap makes sure the Redis ConfigMap exists.
func (r *RedisFailoverKubeClient) EnsureRedisConfigMap(rf *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error {
	// The password is not in this ConfigMap. Without a custom redis.command,
	// the instance manager gives it to redis-server.
	cm := generateRedisConfigMap(rf, labels, ownerRefs)
	err := r.K8SService.CreateOrUpdateConfigMap(rf.Namespace, cm)

	r.setEnsureOperationMetrics(cm.Namespace, cm.Name, "ConfigMap", rf.Name, err)
	return err
}

// EnsureRedisShutdownConfigMap makes sure the redis configmap with shutdown script exists.
func (r *RedisFailoverKubeClient) EnsureRedisShutdownConfigMap(rf *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error {
	if rf.Spec.Redis.ShutdownConfigMap != "" {
		if _, err := r.K8SService.GetConfigMap(rf.Namespace, rf.Spec.Redis.ShutdownConfigMap); err != nil {
			return err
		}
	} else {
		cm := generateRedisShutdownConfigMap(rf, labels, ownerRefs)
		err := r.K8SService.CreateOrUpdateConfigMap(rf.Namespace, cm)
		r.setEnsureOperationMetrics(cm.Namespace, cm.Name, "ConfigMap", rf.Name, err)
		return err
	}
	return nil
}

// EnsureRedisReadinessConfigMap makes sure the redis configmap with readiness script exists.
func (r *RedisFailoverKubeClient) EnsureRedisReadinessConfigMap(rf *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error {
	cm := generateRedisReadinessConfigMap(rf, labels, ownerRefs)
	err := r.K8SService.CreateOrUpdateConfigMap(rf.Namespace, cm)
	r.setEnsureOperationMetrics(cm.Namespace, cm.Name, "ConfigMap", rf.Name, err)
	return err
}

// EnsureRedisService makes sure the headless Redis Service exists. It gives
// each Redis pod a DNS name.
func (r *RedisFailoverKubeClient) EnsureRedisService(rf *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error {
	svc := generateRedisService(rf, labels, ownerRefs)
	err := r.K8SService.CreateOrUpdateService(rf.Namespace, svc)

	r.setEnsureOperationMetrics(svc.Namespace, svc.Name, "Service", rf.Name, err)
	return err
}

// EnsureNotPresentSentinelResources deletes the Sentinel resources when
// SentinelsAllowed is false: with sentinel.enabled false, or during a
// bootstrap without bootstrapNode.allowSentinels.
func (r *RedisFailoverKubeClient) EnsureNotPresentSentinelResources(rf *redisfailoverv1.RedisFailover) error {
	name := GetSentinelName(rf)
	namespace := rf.Namespace

	// Each delete requires that this RedisFailover controls the object. The
	// name can also belong to another RedisFailover.
	// Delete Sentinel Deployment
	if d, err := r.K8SService.GetDeployment(namespace, name); err == nil && metav1.IsControlledBy(d, rf) {
		r.logger.WithField("redisfailover", rf.Name).WithField("namespace", namespace).WithField("name", name).Info("Deleting Sentinel Deployment")
		if err := r.K8SService.DeleteDeployment(namespace, name); err != nil {
			return err
		}
	}

	// Delete Sentinel StatefulSet and its headless Service
	if sts, err := r.K8SService.GetStatefulSet(namespace, name); err == nil && metav1.IsControlledBy(sts, rf) {
		r.logger.WithField("redisfailover", rf.Name).WithField("namespace", namespace).WithField("name", name).Info("Deleting Sentinel StatefulSet")
		if err := r.K8SService.DeleteStatefulSet(namespace, name); err != nil {
			return err
		}
	}
	if err := r.deleteSentinelHeadlessService(rf); err != nil {
		return err
	}

	// Delete Sentinel Service
	if svc, err := r.K8SService.GetService(namespace, name); err == nil && metav1.IsControlledBy(svc, rf) {
		r.logger.WithField("redisfailover", rf.Name).WithField("namespace", namespace).WithField("name", name).Info("Deleting Sentinel Service")
		if err := r.K8SService.DeleteService(namespace, name); err != nil {
			return err
		}
	}

	// Delete Sentinel ConfigMap
	if cm, err := r.K8SService.GetConfigMap(namespace, name); err == nil && metav1.IsControlledBy(cm, rf) {
		r.logger.WithField("redisfailover", rf.Name).WithField("namespace", namespace).WithField("name", name).Info("Deleting Sentinel ConfigMap")
		if err := r.K8SService.DeleteConfigMap(namespace, name); err != nil {
			return err
		}
	}

	// Delete Sentinel PodDisruptionBudget
	pdbName := generateName(sentinelName, rf.Name)
	if pdb, err := r.K8SService.GetPodDisruptionBudget(namespace, pdbName); err == nil && metav1.IsControlledBy(pdb, rf) {
		r.logger.WithField("redisfailover", rf.Name).WithField("namespace", namespace).WithField("name", pdbName).Info("Deleting Sentinel PodDisruptionBudget")
		if err := r.K8SService.DeletePodDisruptionBudget(namespace, pdbName); err != nil {
			return err
		}
	}

	// Delete the auto-provisioned Sentinel ServiceAccount, mirroring the same
	// guard EnsureSentinelWorkload uses when creating it: a user-supplied
	// ServiceAccountName is theirs to manage, not ours to delete.
	if rf.Spec.Sentinel.ServiceAccountName == "" {
		saName := GetSentinelServiceAccountName(rf)
		if sa, err := r.K8SService.GetServiceAccount(namespace, saName); err == nil && metav1.IsControlledBy(sa, rf) {
			r.logger.WithField("redisfailover", rf.Name).WithField("namespace", namespace).WithField("name", saName).Info("Deleting Sentinel ServiceAccount")
			if err := r.K8SService.DeleteServiceAccount(namespace, saName); err != nil {
				return err
			}
		}
	}

	return nil
}

// EnsureRedisMasterService makes sure the redis master service exists.
func (r *RedisFailoverKubeClient) EnsureRedisMasterService(rf *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error {
	svc := generateRedisMasterService(rf, labels, ownerRefs)
	err := r.K8SService.CreateOrUpdateService(rf.Namespace, svc)

	r.setEnsureOperationMetrics(svc.Namespace, svc.Name, "Service", rf.Name, err)
	return err
}

// EnsureRedisSlaveService makes sure the redis slave service exists.
func (r *RedisFailoverKubeClient) EnsureRedisSlaveService(rf *redisfailoverv1.RedisFailover, labels map[string]string, ownerRefs []metav1.OwnerReference) error {
	svc := generateRedisSlaveService(rf, labels, ownerRefs)
	err := r.K8SService.CreateOrUpdateService(rf.Namespace, svc)

	r.setEnsureOperationMetrics(svc.Namespace, svc.Name, "Service", rf.Name, err)
	return err
}

// pdbMinAvailable returns the PDB minAvailable of a component: the user's
// override, else 1 for at most 2 replicas, else def. With 2 replicas, a
// minAvailable of 2 would block every node drain.
func pdbMinAvailable(override *intstr.IntOrString, replicas, def int32) intstr.IntOrString {
	if override != nil {
		return *override
	}
	if replicas <= 2 {
		return intstr.FromInt32(1)
	}
	return intstr.FromInt32(def)
}

// ensurePodDisruptionBudget creates or updates a PDB for the given component.
func (r *RedisFailoverKubeClient) ensurePodDisruptionBudget(rf *redisfailoverv1.RedisFailover, name, component string, minAvailable intstr.IntOrString, labels map[string]string, ownerRefs []metav1.OwnerReference) error {
	name = generateName(name, rf.Name)
	namespace := rf.Namespace

	selectorLabels := generateSelectorLabels(component, rf.Name)
	metaLabels := util.MergeLabels(labels, selectorLabels)

	pdb := generatePodDisruptionBudget(name, namespace, metaLabels, ownerRefs, minAvailable, selectorLabels)
	err := r.K8SService.CreateOrUpdatePodDisruptionBudget(namespace, pdb)
	r.setEnsureOperationMetrics(pdb.Namespace, pdb.Name, "PodDisruptionBudget" /* the generated object has no TypeMeta.Kind */, rf.Name, err)
	return err
}

// deletePodDisruptionBudget removes the PDB of a component whose PDB the user disabled.
// A PDB that stays blocks the node drains that the user disabled it for.
func (r *RedisFailoverKubeClient) deletePodDisruptionBudget(rf *redisfailoverv1.RedisFailover, name string) error {
	pdbName := generateName(name, rf.Name)
	pdb, err := r.K8SService.GetPodDisruptionBudget(rf.Namespace, pdbName)
	if err != nil || !metav1.IsControlledBy(pdb, rf) {
		return r.cleanupError(rf, "PodDisruptionBudget", pdbName, err)
	}
	return r.cleanupError(rf, "PodDisruptionBudget", pdbName, r.K8SService.DeletePodDisruptionBudget(rf.Namespace, pdbName))
}

// cleanupError ignores a missing object, and logs a missing RBAC verb. The
// RedisFailover works with an unused object, so the cleanup must not stop the reconcile.
func (r *RedisFailoverKubeClient) cleanupError(rf *redisfailoverv1.RedisFailover, kind, name string, err error) error {
	if errors.IsForbidden(err) {
		r.logger.WithField("namespace", rf.Namespace).WithField("redisfailover", rf.Name).
			Warningf("cannot delete the unused %s %s: %v", kind, name, err)
		return nil
	}
	if errors.IsNotFound(err) {
		return nil
	}
	return err
}

func (r *RedisFailoverKubeClient) setEnsureOperationMetrics(objectNamespace, objectName, objectKind, ownerName string, err error) {
	if nil != err {
		r.metricsClient.RecordEnsureOperation(objectNamespace, objectName, objectKind, ownerName, metrics.FAIL)
		return
	}
	r.metricsClient.RecordEnsureOperation(objectNamespace, objectName, objectKind, ownerName, metrics.SUCCESS)
}
