package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	redisfailoverv1 "github.com/saremox/redis-operator/api/redisfailover/v1"
	"github.com/saremox/redis-operator/log"
	"github.com/saremox/redis-operator/metrics"
	mK8SService "github.com/saremox/redis-operator/mocks/service/k8s"
)

func TestSentinelReplicas(t *testing.T) {
	tests := []struct {
		name             string
		want             int32
		current          int32
		old              *int32
		settled          bool
		wantOld, wantNew int32
	}{
		{name: "no old workload", want: 3, wantOld: 0, wantNew: 3},
		{name: "a move starts when the Sentinels are settled", want: 3, old: ptr.To[int32](3), current: 0, settled: true, wantOld: 2, wantNew: 1},
		{name: "no move while the Sentinels are not settled", want: 3, old: ptr.To[int32](2), current: 1, wantOld: 2, wantNew: 1},
		{name: "the last move", want: 3, old: ptr.To[int32](1), current: 2, settled: true, wantOld: 0, wantNew: 3},
		{name: "the old workload is empty", want: 3, old: ptr.To[int32](0), settled: true, wantOld: 0, wantNew: 3},
		{name: "fewer replicas than the old workload has", want: 2, old: ptr.To[int32](3), wantOld: 2, wantNew: 0},
		{name: "an old workload that comes back does not shrink the new one", want: 3, old: ptr.To[int32](3), current: 3, wantOld: 0, wantNew: 3},
		{name: "more replicas than the old workload has", want: 5, old: ptr.To[int32](3), settled: true, wantOld: 2, wantNew: 3},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			old, n := sentinelReplicas(test.want, test.old, test.current, test.settled)
			assert.Equal(t, test.wantOld, old)
			assert.Equal(t, test.wantNew, n)
			assert.Equal(t, test.want, old+n, "the number of Sentinels must stay at replicas")
		})
	}
}

func readyPod(name string) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
}

func TestSentinelsSettled(t *testing.T) {
	deployment := func(spec, ready int32) *appsv1.Deployment {
		return &appsv1.Deployment{
			Spec:   appsv1.DeploymentSpec{Replicas: &spec},
			Status: appsv1.DeploymentStatus{Replicas: ready, ReadyReplicas: ready},
		}
	}
	statefulSet := func(spec, ready int32) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			Spec:   appsv1.StatefulSetSpec{Replicas: &spec},
			Status: appsv1.StatefulSetStatus{Replicas: ready, ReadyReplicas: ready},
		}
	}
	notReady := readyPod("rfs-test-1")
	notReady.Status.Conditions[0].Status = corev1.ConditionFalse
	terminating := readyPod("rfs-test-1")
	terminating.DeletionTimestamp = &metav1.Time{}
	three := []corev1.Pod{readyPod("a"), readyPod("rfs-test-0"), readyPod("rfs-test-1")}

	tests := []struct {
		name string
		w    sentinelWorkloads
		pods []corev1.Pod
		want bool
	}{
		{name: "all ready", w: sentinelWorkloads{deployment(2, 2), statefulSet(1, 1)}, pods: three, want: true},
		{name: "a pod is not ready", w: sentinelWorkloads{deployment(2, 2), statefulSet(1, 1)}, pods: []corev1.Pod{three[0], three[1], notReady}},
		{name: "a pod is terminating", w: sentinelWorkloads{deployment(2, 2), statefulSet(1, 1)}, pods: []corev1.Pod{three[0], three[1], terminating}},
		{name: "a pod is missing", w: sentinelWorkloads{deployment(2, 2), statefulSet(1, 1)}, pods: three[:2]},
		{name: "the Deployment status is behind", w: sentinelWorkloads{deployment(2, 3), statefulSet(1, 1)}, pods: three},
		{name: "the StatefulSet status is behind", w: sentinelWorkloads{deployment(2, 2), statefulSet(1, 0)}, pods: three},
		{name: "a generation is not observed", w: sentinelWorkloads{func() *appsv1.Deployment { d := deployment(2, 2); d.Generation = 2; return d }(), statefulSet(1, 1)}, pods: three},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, sentinelsSettled(test.w, test.pods, 3))
		})
	}
}

// TestEnsureSentinelWorkloadMovesOneSentinel checks the writes of one
// reconcile for each state of a change of sentinel.workload.
func TestEnsureSentinelWorkloadMovesOneSentinel(t *testing.T) {
	notFound := func(resource string) error {
		return apierrors.NewNotFound(appsv1.Resource(resource), "rfs-test")
	}
	tests := []struct {
		name        string
		workload    redisfailoverv1.SentinelWorkload
		deployment  *int32 // replicas of a stored Deployment
		statefulSet *int32 // replicas of a stored StatefulSet
		settled     bool
		// redisTerminates is true while a Redis pod terminates.
		redisTerminates bool
		// ownerless stores a Deployment without a controller.
		ownerless bool
		// wantDeployment and wantStatefulSet are the written replicas. -1
		// means no write, -2 means a delete.
		wantDeployment, wantStatefulSet int32
	}{
		{name: "a new StatefulSet", workload: redisfailoverv1.SentinelWorkloadStatefulSet, wantDeployment: -1, wantStatefulSet: 3},
		{name: "a new Deployment", wantDeployment: 3, wantStatefulSet: -1},
		{name: "the first move", workload: redisfailoverv1.SentinelWorkloadStatefulSet, deployment: ptr.To[int32](3), settled: true, wantDeployment: 2, wantStatefulSet: 1},
		{name: "no move while a Redis pod terminates", workload: redisfailoverv1.SentinelWorkloadStatefulSet, deployment: ptr.To[int32](3), settled: true, redisTerminates: true, wantDeployment: 3, wantStatefulSet: 0},
		{name: "an ownerless Deployment moves too", workload: redisfailoverv1.SentinelWorkloadStatefulSet, deployment: ptr.To[int32](3), settled: true, ownerless: true, wantDeployment: 2, wantStatefulSet: 1},
		{name: "no move before the Sentinels settle", workload: redisfailoverv1.SentinelWorkloadStatefulSet, deployment: ptr.To[int32](2), statefulSet: ptr.To[int32](1), wantDeployment: 2, wantStatefulSet: 1},
		{name: "the next move", workload: redisfailoverv1.SentinelWorkloadStatefulSet, deployment: ptr.To[int32](2), statefulSet: ptr.To[int32](1), settled: true, wantDeployment: 1, wantStatefulSet: 2},
		{name: "the empty Deployment goes", workload: redisfailoverv1.SentinelWorkloadStatefulSet, deployment: ptr.To[int32](0), statefulSet: ptr.To[int32](3), settled: true, wantDeployment: -2, wantStatefulSet: 3},
		{name: "a move back to a Deployment", deployment: ptr.To[int32](1), statefulSet: ptr.To[int32](2), settled: true, wantDeployment: 2, wantStatefulSet: 1},
		{name: "the empty StatefulSet goes", deployment: ptr.To[int32](3), statefulSet: ptr.To[int32](0), settled: true, wantDeployment: 3, wantStatefulSet: -2},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rf := generateRFWithOwner()
			rf.Spec.Sentinel.Workload = test.workload
			owners := []metav1.OwnerReference{*metav1.NewControllerRef(rf, redisfailoverv1.VersionKind(redisfailoverv1.RFKind))}
			meta := metav1.ObjectMeta{Name: GetSentinelName(rf), Namespace: rf.Namespace, OwnerReferences: owners}

			// The stored workloads run an old image. Only the new workload
			// gets the image of the spec.
			stored := corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Image: "stored"}}}}
			ms := &mK8SService.Services{}
			var pods []corev1.Pod
			if test.deployment != nil {
				n := *test.deployment
				dMeta := meta
				if test.ownerless {
					dMeta.OwnerReferences = nil
				}
				ms.On("GetDeployment", rf.Namespace, meta.Name).Return(&appsv1.Deployment{ObjectMeta: dMeta, Spec: appsv1.DeploymentSpec{Replicas: &n, Template: stored}, Status: appsv1.DeploymentStatus{Replicas: n, ReadyReplicas: n}}, nil)
				for range n {
					pods = append(pods, readyPod("d"))
				}
			} else {
				ms.On("GetDeployment", rf.Namespace, meta.Name).Return(nil, notFound("deployments"))
			}
			if test.statefulSet != nil {
				n := *test.statefulSet
				ms.On("GetStatefulSet", rf.Namespace, meta.Name).Return(&appsv1.StatefulSet{ObjectMeta: meta, Spec: appsv1.StatefulSetSpec{Replicas: &n, Template: stored}, Status: appsv1.StatefulSetStatus{Replicas: n, ReadyReplicas: n}}, nil)
				for range n {
					pods = append(pods, readyPod("s"))
				}
			} else {
				ms.On("GetStatefulSet", rf.Namespace, meta.Name).Return(nil, notFound("statefulsets"))
			}
			if !test.settled && len(pods) > 0 {
				pods[0].Status.Conditions[0].Status = corev1.ConditionFalse
			}
			redisPod := corev1.Pod{}
			if test.redisTerminates {
				redisPod.DeletionTimestamp = &metav1.Time{}
			}
			ms.On("GetStatefulSetPods", rf.Namespace, GetRedisName(rf)).Maybe().Return(&corev1.PodList{Items: []corev1.Pod{redisPod}}, nil)
			ms.On("GetSentinelPods", rf.Namespace, meta.Name).Maybe().Return(&corev1.PodList{Items: pods}, nil)
			ms.On("CreateOrUpdateService", rf.Namespace, mock.Anything).Maybe().Return(nil)
			ms.On("GetService", rf.Namespace, GetSentinelHeadlessName(rf)).Maybe().Return(&corev1.Service{ObjectMeta: metav1.ObjectMeta{OwnerReferences: owners}}, nil)

			var gotDeployment, gotStatefulSet int32 = -1, -1
			var deploymentImage, statefulSetImage string
			ms.On("CreateOrUpdateDeployment", rf.Namespace, mock.Anything).Maybe().Run(func(args mock.Arguments) {
				d := args.Get(1).(*appsv1.Deployment)
				gotDeployment = *d.Spec.Replicas
				deploymentImage = d.Spec.Template.Spec.Containers[0].Image
				assert.Equal(t, owners, d.OwnerReferences)
			}).Return(nil)
			ms.On("CreateOrUpdateStatefulSet", rf.Namespace, mock.Anything).Maybe().Run(func(args mock.Arguments) {
				s := args.Get(1).(*appsv1.StatefulSet)
				gotStatefulSet = *s.Spec.Replicas
				statefulSetImage = s.Spec.Template.Spec.Containers[0].Image
				assert.Equal(t, owners, s.OwnerReferences)
			}).Return(nil)
			ms.On("DeleteDeployment", rf.Namespace, meta.Name).Maybe().Run(func(mock.Arguments) { gotDeployment = -2 }).Return(nil)
			ms.On("DeleteStatefulSet", rf.Namespace, meta.Name).Maybe().Run(func(mock.Arguments) { gotStatefulSet = -2 }).Return(nil)
			ms.On("DeleteService", rf.Namespace, GetSentinelHeadlessName(rf)).Maybe().Return(nil)

			client := NewRedisFailoverKubeClient(ms, log.Dummy, metrics.Dummy)
			require.NoError(t, client.ensureSentinelWorkload(rf, nil, owners))

			assert.Equal(t, test.wantDeployment, gotDeployment, "Deployment")
			assert.Equal(t, test.wantStatefulSet, gotStatefulSet, "StatefulSet")
			oldImage, newImage := deploymentImage, statefulSetImage
			if !rf.SentinelStatefulSet() {
				oldImage, newImage = newImage, oldImage
			}
			if oldImage != "" {
				assert.Equal(t, "stored", oldImage, "the old workload keeps its template")
			}
			assert.Equal(t, rf.Spec.Sentinel.Image, newImage, "the new workload gets the template of the spec")
			if test.wantStatefulSet == -2 {
				ms.AssertCalled(t, "DeleteService", rf.Namespace, GetSentinelHeadlessName(rf))
			}
		})
	}
}

func TestGenerateSentinelStatefulSet(t *testing.T) {
	rf := generateRFWithOwner()
	s := generateSentinelStatefulSet(rf, nil, nil, 2)
	d := generateSentinelDeployment(rf, nil, nil)

	assert.Equal(t, GetSentinelName(rf), s.Name)
	assert.Equal(t, GetSentinelHeadlessName(rf), s.Spec.ServiceName)
	assert.Equal(t, int32(2), *s.Spec.Replicas)
	assert.Equal(t, appsv1.ParallelPodManagement, s.Spec.PodManagementPolicy)
	assert.Equal(t, d.Spec.Template, s.Spec.Template, "the pods must not change with the workload")
	assert.Equal(t, d.Spec.Selector, s.Spec.Selector)

	svc := generateSentinelHeadlessService(rf, nil, nil)
	assert.Equal(t, corev1.ClusterIPNone, svc.Spec.ClusterIP)
	assert.True(t, svc.Spec.PublishNotReadyAddresses)
	assert.Equal(t, d.Spec.Selector.MatchLabels, svc.Spec.Selector)
}

// generateRFWithOwner returns a valid RedisFailover with a UID, so that it
// can control the objects of a test.
func generateRFWithOwner() *redisfailoverv1.RedisFailover {
	rf := &redisfailoverv1.RedisFailover{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "testns", UID: "uid-rf"}}
	if err := rf.Validate(); err != nil {
		panic(err)
	}
	return rf
}
