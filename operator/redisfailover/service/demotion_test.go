package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	redisfailoverv1 "github.com/saremox/redis-operator/api/redisfailover/v1"
	redisfailoverfake "github.com/saremox/redis-operator/client/k8s/clientset/versioned/fake"
	"github.com/saremox/redis-operator/log"
	"github.com/saremox/redis-operator/metrics"
	mK8SService "github.com/saremox/redis-operator/mocks/service/k8s"
	mRedisService "github.com/saremox/redis-operator/mocks/service/redis"
	rfservice "github.com/saremox/redis-operator/operator/redisfailover/service"
	"github.com/saremox/redis-operator/service/k8s"
)

// k8sOver gives the disconnector the real Kubernetes service on a fake client.
func k8sOver(kubeClient kubernetes.Interface) k8s.Services {
	return k8s.New(kubeClient, redisfailoverfake.NewSimpleClientset(), log.Dummy, metrics.Dummy)
}

var (
	masterRoleLabel = map[string]string{"redisfailovers-role": "master"}
	slaveRoleLabel  = map[string]string{"redisfailovers-role": "slave"}
)

func podWithRole(name, ip string, labels map[string]string) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Status:     corev1.PodStatus{PodIP: ip, Phase: corev1.PodRunning},
	}
}

type fakeDisconnector struct {
	calls *[]string
}

func (f fakeDisconnector) DisconnectDemoted(_ *redisfailoverv1.RedisFailover, pod corev1.Pod, _, _ string) {
	*f.calls = append(*f.calls, "disconnect "+pod.Name)
}

func TestCheckAllSlavesFromMasterDemotedMasterLabel(t *testing.T) {
	tests := []struct {
		name            string
		oldLabels       map[string]string
		noDisconnector  bool
		expectRelabel   bool
		expectedActions []string
	}{
		{
			name:            "master label replaced: clients disconnected after relabel",
			oldLabels:       masterRoleLabel,
			expectRelabel:   true,
			expectedActions: []string{"relabel", "disconnect old-master"},
		},
		{
			name:            "master label replaced without a disconnector: label only",
			oldLabels:       masterRoleLabel,
			noDisconnector:  true,
			expectRelabel:   true,
			expectedActions: []string{"relabel"},
		},
		{
			name:            "unlabelled pod gets its first label: nothing to disconnect",
			oldLabels:       nil,
			expectRelabel:   true,
			expectedActions: []string{"relabel"},
		},
		{
			name:      "already labelled slave: untouched",
			oldLabels: slaveRoleLabel,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rf := generateRF()
			pods := &corev1.PodList{Items: []corev1.Pod{
				podWithRole("new-master", "0.0.0.0", masterRoleLabel),
				podWithRole("old-master", "1.1.1.1", test.oldLabels),
			}}

			var actions []string
			ms := &mK8SService.Services{}
			ms.On("GetStatefulSetPods", namespace, rfservice.GetRedisName(rf)).Once().Return(pods, nil)
			if test.expectRelabel {
				ms.On("UpdatePodLabels", namespace, "old-master", slaveRoleLabel).Once().Return(nil).
					Run(func(mock.Arguments) { actions = append(actions, "relabel") })
			}
			mr := &mRedisService.Client{}
			mr.On("GetSlaveOf", "0.0.0.0", "0", "").Once().Return("", nil)
			mr.On("GetSlaveOf", "1.1.1.1", "0", "").Once().Return("0.0.0.0", nil)

			var opts []rfservice.Option
			if !test.noDisconnector {
				opts = append(opts, rfservice.WithClientDisconnector(fakeDisconnector{calls: &actions}))
			}
			checker := rfservice.NewRedisFailoverChecker(ms, mr, log.DummyLogger{}, metrics.Dummy, opts...)
			err := checker.CheckAllSlavesFromMaster("0.0.0.0", rf)

			require.NoError(t, err)
			ms.AssertExpectations(t)
			mr.AssertExpectations(t)
			assert.Equal(t, test.expectedActions, actions)
		})
	}
}

// A pod still behind the master Service would get its clients straight back.
func TestCheckAllSlavesFromMasterRelabelFailureSkipsDisconnect(t *testing.T) {
	assert := assert.New(t)
	rf := generateRF()
	pods := &corev1.PodList{Items: []corev1.Pod{
		podWithRole("old-master", "1.1.1.1", masterRoleLabel),
	}}

	ms := &mK8SService.Services{}
	ms.On("GetStatefulSetPods", namespace, rfservice.GetRedisName(rf)).Once().Return(pods, nil)
	ms.On("UpdatePodLabels", namespace, "old-master", slaveRoleLabel).Once().Return(errors.New("conflict"))
	var disconnects []string

	checker := rfservice.NewRedisFailoverChecker(ms, &mRedisService.Client{}, log.DummyLogger{}, metrics.Dummy,
		rfservice.WithClientDisconnector(fakeDisconnector{calls: &disconnects}))
	err := checker.CheckAllSlavesFromMaster("0.0.0.0", rf)

	require.Error(t, err)
	assert.Empty(disconnects)
}

// Replicas that merely get SLAVEOF re-issued keep their (read) clients.
func TestSetMasterOnAllDisconnectsOnlyTheDemotedMaster(t *testing.T) {
	assert := assert.New(t)
	rf := generateRF()
	pods := &corev1.PodList{Items: []corev1.Pod{
		podWithRole("new-master", "0.0.0.0", masterRoleLabel),
		podWithRole("old-master", "1.1.1.1", masterRoleLabel),
		podWithRole("replica", "2.2.2.2", slaveRoleLabel),
	}}

	ms := &mK8SService.Services{}
	ms.On("GetStatefulSetPods", namespace, rfservice.GetRedisName(rf)).Once().Return(pods, nil)
	ms.On("UpdatePodLabels", namespace, "old-master", slaveRoleLabel).Once().Return(nil)
	mr := &mRedisService.Client{}
	mr.On("IsMaster", "0.0.0.0", "0", "").Return(true, nil)
	mr.On("MakeSlaveOfWithPort", "1.1.1.1", "0", "0.0.0.0", "0", "").Once().Return(nil)
	mr.On("IsMaster", "2.2.2.2", "0", "").Once().Return(false, nil)
	mr.On("MakeSlaveOfWithPort", "2.2.2.2", "0", "0.0.0.0", "0", "").Once().Return(nil)
	var disconnects []string

	healer := rfservice.NewRedisFailoverHealer(ms, mr, log.DummyLogger{},
		rfservice.WithClientDisconnector(fakeDisconnector{calls: &disconnects}))
	err := healer.SetMasterOnAll("0.0.0.0", rf)

	require.NoError(t, err)
	ms.AssertExpectations(t)
	mr.AssertExpectations(t)
	assert.Equal([]string{"disconnect old-master"}, disconnects)
}

// An old master that comes back after a failover usually has the slave label
// already. It answers as a master, so its clients must reconnect too.
func TestSetMasterOnAllDisconnectsAMasterWithoutTheMasterLabel(t *testing.T) {
	tests := []struct {
		name            string
		labels          map[string]string
		isMaster        bool
		isMasterErr     error
		noDisconnector  bool
		relabelErr      error
		skipReplicaOf   bool
		expectedActions []string
	}{
		{
			name:            "a pod labelled slave answers as master",
			labels:          slaveRoleLabel,
			isMaster:        true,
			expectedActions: []string{"disconnect old-master"},
		},
		{
			name:            "an unlabelled pod answers as master",
			isMaster:        true,
			expectedActions: []string{"disconnect old-master", "relabel"},
		},
		{
			name:            "a failed relabel does not keep the clients",
			isMaster:        true,
			relabelErr:      errors.New("conflict"),
			expectedActions: []string{"disconnect old-master", "relabel"},
		},
		{
			name:   "a replica keeps its clients",
			labels: slaveRoleLabel,
		},
		{
			name:          "a pod that does not answer is skipped",
			labels:        slaveRoleLabel,
			isMasterErr:   errors.New("i/o timeout"),
			skipReplicaOf: true,
		},
		{
			name:        "a pod that answers with an error keeps its clients",
			labels:      slaveRoleLabel,
			isMasterErr: errors.New("NOAUTH Authentication required"),
		},
		{
			name:           "without a disconnector the pod is not checked",
			labels:         slaveRoleLabel,
			noDisconnector: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rf := generateRF()
			pods := &corev1.PodList{Items: []corev1.Pod{
				podWithRole("new-master", "0.0.0.0", masterRoleLabel),
				podWithRole("old-master", "1.1.1.1", test.labels),
			}}

			var actions []string
			ms := &mK8SService.Services{}
			ms.On("GetStatefulSetPods", namespace, rfservice.GetRedisName(rf)).Once().Return(pods, nil)
			if test.labels == nil {
				ms.On("UpdatePodLabels", namespace, "old-master", slaveRoleLabel).Once().Return(test.relabelErr).
					Run(func(mock.Arguments) { actions = append(actions, "relabel") })
			}
			mr := &mRedisService.Client{}
			mr.On("IsMaster", "0.0.0.0", "0", "").Return(true, nil)
			if !test.noDisconnector {
				mr.On("IsMaster", "1.1.1.1", "0", "").Once().Return(test.isMaster, test.isMasterErr)
			}
			if !test.skipReplicaOf {
				mr.On("MakeSlaveOfWithPort", "1.1.1.1", "0", "0.0.0.0", "0", "").Once().Return(nil)
			}

			var opts []rfservice.Option
			if !test.noDisconnector {
				opts = append(opts, rfservice.WithClientDisconnector(fakeDisconnector{calls: &actions}))
			}
			healer := rfservice.NewRedisFailoverHealer(ms, mr, log.DummyLogger{}, opts...)
			err := healer.SetMasterOnAll("0.0.0.0", rf)

			require.ErrorIs(t, err, test.relabelErr)
			ms.AssertExpectations(t)
			mr.AssertExpectations(t)
			assert.Equal(t, test.expectedActions, actions)
		})
	}
}

// Bootstrap mode re-issues SLAVEOF on every reconcile. Only the first one,
// which removes the master label, disconnects the clients.
func TestSetExternalMasterOnAllDisconnectsOnce(t *testing.T) {
	rf := generateRF()
	pods := &corev1.PodList{Items: []corev1.Pod{
		podWithRole("pod-0", "0.0.0.0", masterRoleLabel),
		podWithRole("pod-1", "1.1.1.1", slaveRoleLabel),
	}}

	ms := &mK8SService.Services{}
	ms.On("GetStatefulSetPods", namespace, rfservice.GetRedisName(rf)).Return(pods, nil)
	ms.On("UpdatePodLabels", namespace, "pod-0", slaveRoleLabel).Once().Return(nil).
		Run(func(mock.Arguments) { pods.Items[0].Labels = slaveRoleLabel })
	mr := &mRedisService.Client{}
	mr.On("MakeSlaveOfWithPort", mock.Anything, "0", "5.5.5.5", "6379", "").Return(nil)
	var disconnects []string

	healer := rfservice.NewRedisFailoverHealer(ms, mr, log.DummyLogger{},
		rfservice.WithClientDisconnector(fakeDisconnector{calls: &disconnects}))
	for range 3 {
		require.NoError(t, healer.SetExternalMasterOnAll("5.5.5.5", "6379", rf))
	}

	mr.AssertNumberOfCalls(t, "MakeSlaveOfWithPort", 6)
	assert.Equal(t, []string{"disconnect pod-0"}, disconnects)
	ms.AssertExpectations(t)
}

func masterEndpointSlice(rf *redisfailoverv1.RedisFailover, ips ...string) *discoveryv1.EndpointSlice {
	return endpointSlice(rfservice.GetRedisMasterName(rf), ips...)
}

func endpointSlice(service string, ips ...string) *discoveryv1.EndpointSlice {
	slice := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{
		Name:      service + "-abcde",
		Namespace: namespace,
		Labels:    map[string]string{discoveryv1.LabelServiceName: service},
	}}
	for _, ip := range ips {
		slice.Endpoints = append(slice.Endpoints, discoveryv1.Endpoint{Addresses: []string{ip}})
	}
	return slice
}

func disconnectClientsMock(err error) (*mRedisService.Client, chan time.Time) {
	called := make(chan time.Time, 1)
	mr := &mRedisService.Client{}
	mr.On("DisconnectClients", "1.1.1.1", "0", "").Once().Return(err).
		Run(func(mock.Arguments) { called <- time.Now() })
	return mr, called
}

func TestClientDisconnectorWaitsForPodToLeaveMasterService(t *testing.T) {
	rf := generateRF()
	kubeClient := fake.NewClientset(
		masterEndpointSlice(rf, "0.0.0.0", "1.1.1.1"),
		endpointSlice("unrelated", "1.1.1.1"),
	)
	mr, called := disconnectClientsMock(nil)
	disconnector := rfservice.NewClientDisconnector(k8sOver(kubeClient), mr, log.DummyLogger{}, time.Minute, 0)

	demoted := podWithRole("old-master", "1.1.1.1", slaveRoleLabel)
	disconnector.DisconnectDemoted(rf, demoted, "0", "")
	disconnector.DisconnectDemoted(rf, demoted, "0", "")

	select {
	case <-called:
		t.Fatal("clients disconnected while the pod was still behind the master Service")
	case <-time.After(time.Second):
	}

	_, err := kubeClient.DiscoveryV1().EndpointSlices(namespace).
		Update(context.Background(), masterEndpointSlice(rf, "0.0.0.0"), metav1.UpdateOptions{})
	require.NoError(t, err)

	select {
	case <-called:
	case <-time.After(5 * time.Second):
		t.Fatal("clients not disconnected after the pod left the master Service")
	}
	time.Sleep(500 * time.Millisecond)
	mr.AssertNumberOfCalls(t, "DisconnectClients", 1)
}

func TestClientDisconnectorWaitsForGraceAfterRemoval(t *testing.T) {
	rf := generateRF()
	kubeClient := fake.NewClientset(masterEndpointSlice(rf, "0.0.0.0"))
	mr, called := disconnectClientsMock(nil)
	grace := 500 * time.Millisecond
	disconnector := rfservice.NewClientDisconnector(k8sOver(kubeClient), mr, log.DummyLogger{}, time.Minute, grace)

	start := time.Now()
	disconnector.DisconnectDemoted(rf, podWithRole("old-master", "1.1.1.1", slaveRoleLabel), "0", "")

	select {
	case at := <-called:
		assert.GreaterOrEqual(t, at.Sub(start), grace)
	case <-time.After(5 * time.Second):
		t.Fatal("clients not disconnected")
	}
}

func TestClientDisconnectorFallsBackToDisconnecting(t *testing.T) {
	tests := []struct {
		name    string
		timeout time.Duration
		setup   func(*fake.Clientset)
	}{
		{
			name:    "pod never leaves the master Service",
			timeout: 500 * time.Millisecond,
		},
		{
			name:    "EndpointSlices can't be listed",
			timeout: time.Minute,
			setup: func(c *fake.Clientset) {
				c.PrependReactor("list", "endpointslices", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("forbidden")
				})
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rf := generateRF()
			kubeClient := fake.NewClientset(masterEndpointSlice(rf, "1.1.1.1"))
			if test.setup != nil {
				test.setup(kubeClient)
			}
			mr, called := disconnectClientsMock(errors.New("NOPERM"))
			disconnector := rfservice.NewClientDisconnector(k8sOver(kubeClient), mr, log.DummyLogger{}, test.timeout, 0)

			disconnector.DisconnectDemoted(rf, podWithRole("old-master", "1.1.1.1", slaveRoleLabel), "0", "")

			select {
			case <-called:
			case <-time.After(5 * time.Second):
				t.Fatal("clients not disconnected")
			}
		})
	}
}

func TestClientDisconnectorRunsAgainAfterAFailureWhenDemotedAgain(t *testing.T) {
	rf := generateRF()
	kubeClient := fake.NewClientset(masterEndpointSlice(rf, "1.1.1.1"))
	called := make(chan struct{}, 2)
	mr := &mRedisService.Client{}
	mr.On("DisconnectClients", "1.1.1.1", "0", "").Once().Return(errors.New("i/o timeout")).
		Run(func(mock.Arguments) { called <- struct{}{} })
	mr.On("DisconnectClients", "1.1.1.1", "0", "").Once().Return(nil).
		Run(func(mock.Arguments) { called <- struct{}{} })
	disconnector := rfservice.NewClientDisconnector(k8sOver(kubeClient), mr, log.DummyLogger{}, time.Minute, 0)

	demoted := podWithRole("old-master", "1.1.1.1", slaveRoleLabel)
	disconnector.DisconnectDemoted(rf, demoted, "0", "")
	// The first run still waits for the endpoint, so this call only asks for
	// one more run.
	disconnector.DisconnectDemoted(rf, demoted, "0", "")
	_, err := kubeClient.DiscoveryV1().EndpointSlices(namespace).
		Update(context.Background(), masterEndpointSlice(rf), metav1.UpdateOptions{})
	require.NoError(t, err)

	for i := range 2 {
		select {
		case <-called:
		case <-time.After(5 * time.Second):
			t.Fatalf("disconnect %d did not run", i+1)
		}
	}
	time.Sleep(200 * time.Millisecond)
	mr.AssertNumberOfCalls(t, "DisconnectClients", 2)
}

func TestClientDisconnectorSurvivesAPanicOfTheRedisClient(t *testing.T) {
	rf := generateRF()
	kubeClient := fake.NewClientset(masterEndpointSlice(rf))
	called := make(chan struct{}, 2)
	mr := &mRedisService.Client{}
	mr.On("DisconnectClients", "1.1.1.1", "0", "").Once().
		Run(func(mock.Arguments) {
			called <- struct{}{}
			panic("makeslice: len out of range")
		}).Return(nil)
	mr.On("DisconnectClients", "1.1.1.1", "0", "").Once().Return(nil).
		Run(func(mock.Arguments) { called <- struct{}{} })
	disconnector := rfservice.NewClientDisconnector(k8sOver(kubeClient), mr, log.DummyLogger{}, time.Minute, 0)

	demoted := podWithRole("old-master", "1.1.1.1", slaveRoleLabel)
	disconnector.DisconnectDemoted(rf, demoted, "0", "")
	select {
	case <-called:
	case <-time.After(5 * time.Second):
		t.Fatal("the first disconnect did not run")
	}
	time.Sleep(200 * time.Millisecond)

	// The panic must not leave the pod marked as busy.
	disconnector.DisconnectDemoted(rf, demoted, "0", "")
	select {
	case <-called:
	case <-time.After(5 * time.Second):
		t.Fatal("the disconnect after the panic did not run")
	}
}
