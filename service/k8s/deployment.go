package k8s

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"

	redisfailoverv1 "github.com/saremox/redis-operator/api/redisfailover/v1"
	"github.com/saremox/redis-operator/log"
	"github.com/saremox/redis-operator/metrics"
	"github.com/saremox/redis-operator/operator/redisfailover/util"
)

// Deployment the Deployment service that knows how to interact with k8s to manage them.
type Deployment interface {
	GetDeployment(namespace, name string) (*appsv1.Deployment, error)
	GetDeploymentPods(namespace, name string) (*corev1.PodList, error)
	GetSentinelPods(namespace, name string) (*corev1.PodList, error)
	CreateOrUpdateDeployment(namespace string, deployment *appsv1.Deployment) error
	DeleteDeployment(namespace string, name string) error
}

// DeploymentService is the deployment service implementation using API calls to kubernetes.
type DeploymentService struct {
	kubeClient kubernetes.Interface
	kindClient[*appsv1.Deployment]
}

func NewDeploymentService(kubeClient kubernetes.Interface, logger log.Logger, metricsRecorder metrics.Recorder) *DeploymentService {
	foreground := metav1.DeletePropagationForeground
	return &DeploymentService{
		kubeClient: kubeClient,
		kindClient: kindClient[*appsv1.Deployment]{
			kind: "Deployment", noun: "deployment", field: "deployment",
			deleteOpts: metav1.DeleteOptions{PropagationPolicy: &foreground},
			api: func(namespace string) namespacedAPI[*appsv1.Deployment] {
				return kubeClient.AppsV1().Deployments(namespace)
			},
			upToDate: deploymentUpToDate,
			// The API server increments the generation also when the annotations
			// change. An update without the stored annotations removes
			// deployment.kubernetes.io/revision, and a further generation restarts
			// the wait of the master replacement for the Sentinel rollout.
			keep: func(stored, desired *appsv1.Deployment) {
				if len(stored.Annotations) != 0 {
					desired.Annotations = util.MergeAnnotations(stored.Annotations, desired.Annotations)
				}
			},
			logger:  logger.With("service", "k8s.deployment"),
			metrics: metricsRecorder,
		},
	}
}

func (d *DeploymentService) GetDeployment(namespace, name string) (*appsv1.Deployment, error) {
	return d.get(namespace, name)
}

// GetDeploymentPods will retrieve the pods managed by a given deployment.
// Other pods can carry the selector labels, so a pod needs the ReplicaSet of
// the deployment as controller. The operator cannot read ReplicaSets, so the
// check compares the name of the ReplicaSet (<name>-<pod-template-hash>) and
// not its UID.
func (d *DeploymentService) GetDeploymentPods(namespace, name string) (*corev1.PodList, error) {
	deployment, err := d.kubeClient.AppsV1().Deployments(namespace).Get(context.TODO(), name, metav1.GetOptions{})
	recordMetrics(namespace, "Deployment", name, "GET", err, d.metrics)
	if err != nil {
		return nil, fmt.Errorf("get deployment %s/%s: %w", namespace, name, err)
	}
	selector := labels.Set(deployment.Spec.Selector.MatchLabels).String()
	pods, err := d.kubeClient.CoreV1().Pods(namespace).List(context.TODO(), metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, fmt.Errorf("list the pods of deployment %s/%s: %w", namespace, name, err)
	}
	owned := pods.Items[:0]
	for _, pod := range pods.Items {
		if ownedByDeployment(&pod, deployment) {
			owned = append(owned, pod)
		}
	}
	pods.Items = owned
	// The sentinel pods are the only Deployment pods that the operator lists.
	setPodIPs(metrics.KIND_SENTINEL, pods.Items, d.metrics)
	return pods, nil
}

// CreateOrUpdateDeployment creates the Deployment, or updates the stored
// Deployment when it is not up to date.
func (d *DeploymentService) CreateOrUpdateDeployment(namespace string, deployment *appsv1.Deployment) error {
	return d.createOrUpdate(namespace, deployment)
}

// DeleteDeployment deletes the Deployment and waits for its pods in the
// foreground.
func (d *DeploymentService) DeleteDeployment(namespace, name string) error {
	return d.delete(namespace, name)
}

// ownedByDeployment reports whether a ReplicaSet of d controls pod. Other pods
// can carry the selector labels, for example the pods of a StatefulSet with
// the same name.
func ownedByDeployment(pod *corev1.Pod, d *appsv1.Deployment) bool {
	hash := pod.Labels[appsv1.DefaultDeploymentUniqueLabelKey]
	controller := metav1.GetControllerOf(pod)
	return hash != "" && controller != nil && controller.APIVersion == appsv1.SchemeGroupVersion.String() && controller.Kind == "ReplicaSet" && controller.Name == d.Name+"-"+hash
}

// GetSentinelPods returns the pods of the Deployment and of the StatefulSet
// with the given name. During a change of sentinel.workload both workloads
// run Sentinels, and each Sentinel counts. It returns a NotFound error only
// when neither workload exists. It ignores a workload that is not a
// RedisFailover's, so that the pods of another controller do not count as
// Sentinels.
func (d *DeploymentService) GetSentinelPods(namespace, name string) (*corev1.PodList, error) {
	// One of the two workloads is absent outside a move, so a NotFound is no
	// failed operation here.
	deployment, err := d.kubeClient.AppsV1().Deployments(namespace).Get(context.TODO(), name, metav1.GetOptions{})
	recordMetrics(namespace, "Deployment", name, "GET", ignoreNotFound(err), d.metrics)
	if deployment, err = existing(deployment, err); err != nil {
		return nil, fmt.Errorf("get deployment %s/%s: %w", namespace, name, err)
	}
	if deployment != nil && !redisFailoverWorkload(deployment) {
		deployment = nil
	}
	statefulSet, err := d.kubeClient.AppsV1().StatefulSets(namespace).Get(context.TODO(), name, metav1.GetOptions{})
	recordMetrics(namespace, "StatefulSet", name, "GET", ignoreNotFound(err), d.metrics)
	if statefulSet, err = existing(statefulSet, err); err != nil {
		return nil, fmt.Errorf("get statefulset %s/%s: %w", namespace, name, err)
	}
	if statefulSet != nil && !redisFailoverWorkload(statefulSet) {
		statefulSet = nil
	}
	var selector *metav1.LabelSelector
	switch {
	case deployment != nil:
		selector = deployment.Spec.Selector
	case statefulSet != nil:
		selector = statefulSet.Spec.Selector
	default:
		return nil, fmt.Errorf("get deployment %s/%s: %w", namespace, name, errors.NewNotFound(appsv1.Resource("deployments"), name))
	}
	pods, err := d.kubeClient.CoreV1().Pods(namespace).List(context.TODO(), metav1.ListOptions{LabelSelector: labels.Set(selector.MatchLabels).String()})
	if err != nil {
		return nil, fmt.Errorf("list the sentinel pods %s/%s: %w", namespace, name, err)
	}
	owned := pods.Items[:0]
	for _, pod := range pods.Items {
		if (deployment != nil && ownedByDeployment(&pod, deployment)) || (statefulSet != nil && ownedByStatefulSet(&pod, statefulSet)) {
			owned = append(owned, pod)
		}
	}
	pods.Items = owned
	setPodIPs(metrics.KIND_SENTINEL, pods.Items, d.metrics)
	return pods, nil
}

// redisFailoverWorkload reports whether a RedisFailover or no controller
// controls obj. Without a controller, the operator adopts the workload.
func redisFailoverWorkload(obj metav1.Object) bool {
	c := metav1.GetControllerOf(obj)
	return c == nil || c.Kind == redisfailoverv1.RFKind
}

// existing returns nil and no error for a NotFound error, so that a missing
// workload is not an error.
func existing[T any](obj *T, err error) (*T, error) {
	if errors.IsNotFound(err) {
		return nil, nil
	}
	return obj, err
}

func ignoreNotFound(err error) error {
	if errors.IsNotFound(err) {
		return nil
	}
	return err
}

func ownedByStatefulSet(pod *corev1.Pod, s *appsv1.StatefulSet) bool {
	return metav1.IsControlledBy(pod, s) && hasOrdinalName(pod.Name, s.Name)
}
