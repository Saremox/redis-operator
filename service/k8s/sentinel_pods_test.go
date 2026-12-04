package k8s_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	kubeerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubernetes "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"

	"github.com/saremox/redis-operator/log"
	"github.com/saremox/redis-operator/metrics"
	"github.com/saremox/redis-operator/service/k8s"
)

// TestGetSentinelPods checks that a change of sentinel.workload lists the
// Sentinels of both workloads, and no pod of another owner.
func TestGetSentinelPods(t *testing.T) {
	const testns = "testns"
	selector := map[string]string{"app": "sentinel"}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "rfs-rf", Namespace: testns},
		Spec:       appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: selector}},
	}
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "rfs-rf", Namespace: testns, UID: "sts-uid"},
		Spec:       appsv1.StatefulSetSpec{Selector: &metav1.LabelSelector{MatchLabels: selector}},
	}
	other := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "rfs-rf", Namespace: testns, UID: "other-uid"}}
	// A Deployment of another controller with the same name is not a
	// Sentinel workload.
	foreign := deployment.DeepCopy()
	foreign.OwnerReferences = []metav1.OwnerReference{{Kind: "Application", Name: "app", UID: "app-uid", Controller: ptr.To(true)}}
	deploymentPod := replicaSetPod("rfs-rf-abc-1", testns, "abc", "rfs-rf-abc", selector)
	stsPod := ownedPod(sts, "rfs-rf-0", selector)
	otherPod := ownedPod(other, "rfs-rf-1", selector)

	tests := []struct {
		name     string
		objects  []runtime.Object
		wantPods []string
	}{
		{name: "only the Deployment", objects: []runtime.Object{deployment, deploymentPod, stsPod}, wantPods: []string{"rfs-rf-abc-1"}},
		{name: "only the StatefulSet", objects: []runtime.Object{sts, deploymentPod, stsPod, otherPod}, wantPods: []string{"rfs-rf-0"}},
		{name: "a foreign Deployment", objects: []runtime.Object{foreign, sts, deploymentPod, stsPod}, wantPods: []string{"rfs-rf-0"}},
		{name: "both workloads", objects: []runtime.Object{deployment, sts, deploymentPod, stsPod, otherPod}, wantPods: []string{"rfs-rf-abc-1", "rfs-rf-0"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mcli := kubernetes.NewClientset(test.objects...)
			pods, err := k8s.NewDeploymentService(mcli, log.Dummy, metrics.Dummy).GetSentinelPods(testns, "rfs-rf")
			require.NoError(t, err)
			var names []string
			for _, p := range pods.Items {
				names = append(names, p.Name)
			}
			assert.ElementsMatch(t, test.wantPods, names)
		})
	}

	t.Run("only a foreign Deployment", func(t *testing.T) {
		mcli := kubernetes.NewClientset(foreign, deploymentPod)
		_, err := k8s.NewDeploymentService(mcli, log.Dummy, metrics.Dummy).GetSentinelPods(testns, "rfs-rf")
		assert.True(t, kubeerrors.IsNotFound(err))
	})

	t.Run("no workload", func(t *testing.T) {
		mcli := kubernetes.NewClientset(deploymentPod)
		_, err := k8s.NewDeploymentService(mcli, log.Dummy, metrics.Dummy).GetSentinelPods(testns, "rfs-rf")
		assert.True(t, kubeerrors.IsNotFound(err))
	})
}

func TestDeleteStatefulSet(t *testing.T) {
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "rfs-rf", Namespace: "testns"}}
	mcli := kubernetes.NewClientset(sts)
	service := k8s.NewStatefulSetService(mcli, log.Dummy, metrics.Dummy)

	require.NoError(t, service.DeleteStatefulSet("testns", "rfs-rf"))
	err := service.DeleteStatefulSet("testns", "rfs-rf")
	assert.True(t, kubeerrors.IsNotFound(err))
	assert.ErrorContains(t, err, "delete statefulset testns/rfs-rf")
}
