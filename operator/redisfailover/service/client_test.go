package service_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/saremox/redis-operator/log"
	"github.com/saremox/redis-operator/metrics"
	mMetrics "github.com/saremox/redis-operator/mocks/metrics"
	mK8SService "github.com/saremox/redis-operator/mocks/service/k8s"
	rfservice "github.com/saremox/redis-operator/operator/redisfailover/service"
)

// ---------------------------------------------------------------------------
// EnsureSentinelWorkload / auto-provisioned ServiceAccount
//
// PR #43 originally built the ServiceAccount object in generateSentinelDeployment
// but never persisted it against the k8s API -- the Sentinel Deployment would
// reference a ServiceAccount name that was never actually created. These tests
// pin the fixed behavior: EnsureSentinelWorkload must create the ServiceAccount
// itself before/alongside the Deployment when the user has not set one, and must
// never touch it when the user already provided their own.
// ---------------------------------------------------------------------------

func TestEnsureSentinelWorkloadCreatesServiceAccountWhenUnset(t *testing.T) {
	assert := assert.New(t)
	rf := generateRF()
	rf.Spec.Sentinel.ServiceAccountName = ""

	ownerRefs := []metav1.OwnerReference{{Name: "owner"}}
	labels := map[string]string{"some": "label"}

	var gotSA *corev1.ServiceAccount
	var gotDeployment *appsv1.Deployment

	ms := &mK8SService.Services{}
	ms.On("CreateOrUpdatePodDisruptionBudget", namespace, mock.Anything).Once().Return(nil)
	ms.On("CreateOrUpdateServiceAccount", namespace, mock.Anything).Once().Run(func(args mock.Arguments) {
		gotSA = args.Get(1).(*corev1.ServiceAccount)
	}).Return(nil)
	noSentinelWorkloads(ms)
	ms.On("CreateOrUpdateDeployment", namespace, mock.Anything).Once().Run(func(args mock.Arguments) {
		gotDeployment = args.Get(1).(*appsv1.Deployment)
	}).Return(nil)

	client := rfservice.NewRedisFailoverKubeClient(ms, log.Dummy, metrics.Dummy)
	err := client.EnsureSentinelWorkload(rf, labels, ownerRefs)

	require.NoError(t, err)
	ms.AssertExpectations(t)

	if assert.NotNil(gotSA) {
		expectedName := rfservice.GetSentinelServiceAccountName(rf)
		assert.Equal(expectedName, gotSA.Name)
		assert.Equal(namespace, gotSA.Namespace)
		assert.Equal(ownerRefs, gotSA.OwnerReferences)

		if assert.NotNil(gotDeployment) {
			assert.Equal(expectedName, gotDeployment.Spec.Template.Spec.ServiceAccountName,
				"the Deployment must reference the exact ServiceAccount that was actually created")
		}
	}
}

func TestEnsureSentinelWorkloadDoesNotTouchExistingServiceAccount(t *testing.T) {
	assert := assert.New(t)
	rf := generateRF()
	rf.Spec.Sentinel.ServiceAccountName = "user-provided-sa"

	var gotDeployment *appsv1.Deployment

	ms := &mK8SService.Services{}
	ms.On("CreateOrUpdatePodDisruptionBudget", namespace, mock.Anything).Once().Return(nil)
	noSentinelWorkloads(ms)
	ms.On("CreateOrUpdateDeployment", namespace, mock.Anything).Once().Run(func(args mock.Arguments) {
		gotDeployment = args.Get(1).(*appsv1.Deployment)
	}).Return(nil)
	// Only the ServiceAccount that the operator created earlier is looked up for a delete.
	autoName := rfservice.GetSentinelServiceAccountName(rf)
	ms.On("GetServiceAccount", namespace, autoName).Once().Return(nil, apierrors.NewNotFound(corev1.Resource("serviceaccounts"), autoName))

	client := rfservice.NewRedisFailoverKubeClient(ms, log.Dummy, metrics.Dummy)
	err := client.EnsureSentinelWorkload(rf, nil, []metav1.OwnerReference{})

	require.NoError(t, err)
	ms.AssertExpectations(t)
	ms.AssertNotCalled(t, "CreateOrUpdateServiceAccount", mock.Anything, mock.Anything)
	ms.AssertNotCalled(t, "GetServiceAccount", namespace, "user-provided-sa")

	if assert.NotNil(gotDeployment) {
		assert.Equal("user-provided-sa", gotDeployment.Spec.Template.Spec.ServiceAccountName)
	}
}

func TestEnsureSentinelWorkloadPropagatesServiceAccountCreationError(t *testing.T) {
	rf := generateRF()
	rf.Spec.Sentinel.ServiceAccountName = ""

	ms := &mK8SService.Services{}
	ms.On("CreateOrUpdatePodDisruptionBudget", namespace, mock.Anything).Once().Return(nil)
	ms.On("CreateOrUpdateServiceAccount", namespace, mock.Anything).Once().Return(errors.New("service account creation failed"))

	client := rfservice.NewRedisFailoverKubeClient(ms, log.Dummy, metrics.Dummy)
	err := client.EnsureSentinelWorkload(rf, nil, []metav1.OwnerReference{})

	require.Error(t, err)
	// The Deployment must never be written once provisioning its own
	// ServiceAccount failed -- it would otherwise reference a ServiceAccount
	// that does not exist.
	ms.AssertNotCalled(t, "CreateOrUpdateDeployment", mock.Anything, mock.Anything)
}

// ---------------------------------------------------------------------------
// GetSentinelServiceAccountName naming convention
//
// PR #43 named the auto-provisioned ServiceAccount directly after the
// RedisFailover CR (rf.Name), which both collides with the CR's own name and
// does not match how every sibling resource is namespaced via a Get*Name
// helper built on generateName(typeName, rf.Name). This pins the fixed
// convention.
// ---------------------------------------------------------------------------

func TestGetSentinelServiceAccountNameFollowsNamingConvention(t *testing.T) {
	assert := assert.New(t)
	rf := generateRF()

	got := rfservice.GetSentinelServiceAccountName(rf)

	assert.Equal("rfs-sa-test", got)
	assert.NotEqual(rf.Name, got, "must not collide with the RedisFailover CR's own name")
	assert.NotEqual(rfservice.GetSentinelName(rf), got, "must not collide with the Sentinel Deployment/Service/ConfigMap name")
}

// ensure_resource_total is a counter. A failed ensure must count only as
// FAIL, or a success-rate alert never fires.
func TestEnsureRecordsOneStatusPerOperation(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		expStatus string
	}{
		{name: "a successful ensure is recorded as SUCCESS", expStatus: metrics.SUCCESS},
		{name: "a failed ensure is recorded as FAIL", err: errors.New("boom"), expStatus: metrics.FAIL},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			rf := generateRF()

			ms := &mK8SService.Services{}
			ms.On("CreateOrUpdateService", namespace, mock.Anything).Once().Return(test.err)
			mrec := &mMetrics.Recorder{}
			mrec.On("RecordEnsureOperation", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)

			client := rfservice.NewRedisFailoverKubeClient(ms, log.Dummy, mrec)
			err := client.EnsureRedisMasterService(rf, nil, nil)

			assert.Equal(test.err, err)
			mrec.AssertCalled(t, "RecordEnsureOperation", namespace, "rfrm-"+name, "Service", name, test.expStatus)
			mrec.AssertNumberOfCalls(t, "RecordEnsureOperation", 1)
		})
	}
}

// noSentinelWorkloads makes ms answer that no Sentinel Deployment or
// StatefulSet exists yet.
func noSentinelWorkloads(ms *mK8SService.Services) {
	ms.On("GetDeployment", mock.Anything, mock.Anything).Maybe().Return(nil, apierrors.NewNotFound(appsv1.Resource("deployments"), "rfs"))
	ms.On("GetStatefulSet", mock.Anything, mock.Anything).Maybe().Return(nil, apierrors.NewNotFound(appsv1.Resource("statefulsets"), "rfs"))
}

// noSentinelStatefulSet makes ms answer that no Sentinel StatefulSet and no
// headless Sentinel Service exist.
func noSentinelStatefulSet(ms *mK8SService.Services) {
	rf := generateRF()
	ms.On("GetStatefulSet", mock.Anything, rfservice.GetSentinelName(rf)).Maybe().Return(nil, apierrors.NewNotFound(appsv1.Resource("statefulsets"), "rfs"))
	ms.On("GetService", mock.Anything, rfservice.GetSentinelHeadlessName(rf)).Maybe().Return(nil, apierrors.NewNotFound(corev1.Resource("services"), "rfs-h"))
}
