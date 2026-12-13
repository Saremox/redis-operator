package k8s

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/record"

	redisfailoverv1 "github.com/saremox/redis-operator/api/redisfailover/v1"
)

// NewEventRecorder returns a recorder of Kubernetes Events. It lives as long
// as the operator process. The broadcaster sends the Events in the background and
// merges repeated Events, so a heal step that repeats does not flood the
// API server.
func NewEventRecorder(kubecli kubernetes.Interface, component string) (record.EventRecorder, error) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("add the client-go types to the event scheme: %w", err)
	}
	if err := redisfailoverv1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("add the RedisFailover type to the event scheme: %w", err)
	}
	broadcaster := record.NewBroadcaster()
	broadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: kubecli.CoreV1().Events("")})
	return broadcaster.NewRecorder(scheme, corev1.EventSource{Component: component}), nil
}
