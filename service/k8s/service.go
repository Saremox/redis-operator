package k8s

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/saremox/redis-operator/log"
	"github.com/saremox/redis-operator/metrics"
	"github.com/saremox/redis-operator/operator/redisfailover/util"
)

// Service the ServiceAccount service that knows how to interact with k8s to manage them
type Service interface {
	GetService(namespace string, name string) (*corev1.Service, error)
	CreateService(namespace string, service *corev1.Service) error
	UpdateService(namespace string, service *corev1.Service) error
	CreateOrUpdateService(namespace string, service *corev1.Service) error
	DeleteService(namespace string, name string) error
	ListServices(namespace string) (*corev1.ServiceList, error)
}

// ServiceService is the service service implementation using API calls to kubernetes.
type ServiceService struct {
	kubeClient      kubernetes.Interface
	logger          log.Logger
	metricsRecorder metrics.Recorder
}

// NewServiceService returns a new Service KubeService.
func NewServiceService(kubeClient kubernetes.Interface, logger log.Logger, metricsRecorder metrics.Recorder) *ServiceService {
	logger = logger.With("service", "k8s.service")
	return &ServiceService{
		kubeClient:      kubeClient,
		logger:          logger,
		metricsRecorder: metricsRecorder,
	}
}

func (s *ServiceService) GetService(namespace string, name string) (*corev1.Service, error) {
	service, err := s.kubeClient.CoreV1().Services(namespace).Get(context.TODO(), name, metav1.GetOptions{})
	recordMetrics(namespace, "Service", name, "GET", err, s.metricsRecorder)
	if err != nil {
		return nil, err
	}
	return service, err
}

func (s *ServiceService) CreateService(namespace string, service *corev1.Service) error {
	_, err := s.kubeClient.CoreV1().Services(namespace).Create(context.TODO(), service, metav1.CreateOptions{})
	recordMetrics(namespace, "Service", service.GetName(), "CREATE", err, s.metricsRecorder)
	if err != nil {
		return err
	}
	s.logger.WithField("namespace", namespace).WithField("serviceName", service.Name).Debugf("service created")
	return nil
}

func (s *ServiceService) UpdateService(namespace string, service *corev1.Service) error {
	_, err := s.kubeClient.CoreV1().Services(namespace).Update(context.TODO(), service, metav1.UpdateOptions{})
	recordMetrics(namespace, "Service", service.GetName(), "UPDATE", err, s.metricsRecorder)
	if err != nil {
		return err
	}
	s.logger.WithField("namespace", namespace).WithField("serviceName", service.Name).Debugf("service updated")
	return nil
}
func (s *ServiceService) CreateOrUpdateService(namespace string, service *corev1.Service) error {
	storedService, err := s.GetService(namespace, service.Name)
	if err != nil {
		// If no resource we need to create.
		if errors.IsNotFound(err) {
			return s.CreateService(namespace, service)
		}
		log.Errorf("Error while updating service %v in %v namespace : %v", service.GetName(), namespace, err)
		return err
	}

	// Already exists, need to Update.
	// Set the correct resource version to ensure we are on the latest version. This way the only valid
	// namespace is our spec(https://github.com/kubernetes/community/blob/master/contributors/devel/api-conventions.md#concurrency-control-and-consistency),
	// we will replace the current namespace state.
	service.ResourceVersion = storedService.ResourceVersion
	mergeImmutableServiceFields(storedService, service)
	// Cloud load balancer controllers, Argo CD, external-dns and admission
	// webhooks add their own labels and annotations. Without the merge, each
	// reconcile removes them and the other tool adds them again. The cost: a
	// key removed from the RedisFailover stays on the Service.
	if len(storedService.Labels) != 0 {
		service.Labels = util.MergeLabels(storedService.Labels, service.Labels)
	}
	if len(storedService.Annotations) != 0 {
		service.Annotations = util.MergeAnnotations(storedService.Annotations, service.Annotations)
	}

	if serviceUpToDate(storedService, service) {
		s.logger.WithField("namespace", namespace).WithField("serviceName", service.Name).Debugf("service already up to date, skipping update")
		return nil
	}

	return s.UpdateService(namespace, service)
}

// mergeImmutableServiceFields copies server-assigned immutable fields from the
// stored Service into the desired Service so that update calls do not drop them.
// The operator still controls selectors and desired ports.
func mergeImmutableServiceFields(stored, desired *corev1.Service) {
	if desired.Spec.ClusterIP == "" {
		desired.Spec.ClusterIP = stored.Spec.ClusterIP
	}
	if len(desired.Spec.ClusterIPs) == 0 {
		desired.Spec.ClusterIPs = stored.Spec.ClusterIPs
	}
	if len(desired.Spec.IPFamilies) == 0 {
		desired.Spec.IPFamilies = stored.Spec.IPFamilies
	}
	if desired.Spec.IPFamilyPolicy == nil {
		desired.Spec.IPFamilyPolicy = stored.Spec.IPFamilyPolicy
	}
	if desired.Spec.HealthCheckNodePort == 0 {
		desired.Spec.HealthCheckNodePort = stored.Spec.HealthCheckNodePort
	}

	// Preserve nodePort for each port that matches by name and protocol.
	storedPorts := make(map[string]int32, len(stored.Spec.Ports))
	for _, p := range stored.Spec.Ports {
		storedPorts[p.Name+"/"+string(p.Protocol)] = p.NodePort
	}
	for i := range desired.Spec.Ports {
		p := &desired.Spec.Ports[i]
		if p.NodePort == 0 {
			p.NodePort = storedPorts[p.Name+"/"+string(p.Protocol)]
		}
	}
}

func (s *ServiceService) DeleteService(namespace string, name string) error {
	propagation := metav1.DeletePropagationForeground
	err := s.kubeClient.CoreV1().Services(namespace).Delete(context.TODO(), name, metav1.DeleteOptions{PropagationPolicy: &propagation})
	recordMetrics(namespace, "Service", name, "DELETE", err, s.metricsRecorder)
	return err
}

func (s *ServiceService) ListServices(namespace string) (*corev1.ServiceList, error) {
	serviceList, err := s.kubeClient.CoreV1().Services(namespace).List(context.TODO(), metav1.ListOptions{})
	recordMetrics(namespace, "Service", metrics.NOT_APPLICABLE, "LIST", err, s.metricsRecorder)
	return serviceList, err
}
