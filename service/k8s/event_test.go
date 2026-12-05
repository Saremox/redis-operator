package k8s_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubernetes "k8s.io/client-go/kubernetes/fake"

	redisfailoverv1 "github.com/saremox/redis-operator/api/redisfailover/v1"
	"github.com/saremox/redis-operator/service/k8s"
)

// The informer gives a RedisFailover without kind, so the recorder needs the
// type in its scheme. Without it, the recorder drops each Event.
func TestEventRecorderRecordsOnARedisFailover(t *testing.T) {
	kubecli := kubernetes.NewClientset()
	recorder, err := k8s.NewEventRecorder(kubecli, "redis-operator")
	require.NoError(t, err)
	rf := &redisfailoverv1.RedisFailover{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "testns", UID: "rf-uid"}}

	recorder.Event(rf, corev1.EventTypeWarning, "NotHealthy", "redis quorum not running")

	require.Eventually(t, func() bool {
		events, err := kubecli.CoreV1().Events("testns").List(context.Background(), metav1.ListOptions{})
		if err != nil || len(events.Items) != 1 {
			return false
		}
		e := events.Items[0]
		return e.InvolvedObject.Kind == "RedisFailover" && e.InvolvedObject.Name == "test" && e.Reason == "NotHealthy" && e.Source.Component == "redis-operator"
	}, 5*time.Second, 10*time.Millisecond)
}
