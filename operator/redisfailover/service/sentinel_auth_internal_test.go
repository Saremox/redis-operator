package service

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	rediscli "github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	redisfailoverv1 "github.com/saremox/redis-operator/api/redisfailover/v1"
)

func generateRFWithSentinelAuth() *redisfailoverv1.RedisFailover {
	rf := generateRFWithOwner()
	rf.Spec.Sentinel.Auth.SecretPath = "sentinel-auth"
	rf.Spec.Sentinel.Exporter.Enabled = true
	return rf
}

func containerEnv(c corev1.Container, name string) *corev1.EnvVar {
	for i := range c.Env {
		if c.Env[i].Name == name {
			return &c.Env[i]
		}
	}
	return nil
}

func TestSentinelAuthPodTemplates(t *testing.T) {
	tests := []struct {
		name string
		rf   *redisfailoverv1.RedisFailover
		auth bool
	}{
		{name: "without sentinel.auth", rf: generateRFWithOwner()},
		{name: "with sentinel.auth", rf: generateRFWithSentinelAuth(), auth: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rf := tt.rf
			rf.Spec.Sentinel.Enabled = new(true)
			rf.Spec.Sentinel.Exporter.Enabled = true
			spec := generateSentinelDeployment(rf, nil, nil).Spec.Template.Spec
			copyC, sentinel, exporter := spec.InitContainers[0], spec.Containers[0], spec.Containers[1]
			redisSpec := generateRedisStatefulSet(rf, nil, nil, "").Spec.Template.Spec
			shutdown := generateRedisShutdownConfigMap(rf, nil, nil).Data["shutdown.sh"]

			if !tt.auth {
				assert.Equal(t, "cp", copyC.Command[0])
				assert.Empty(t, copyC.Env)
				assert.Nil(t, containerEnv(sentinel, "REDISCLI_AUTH"))
				assert.Nil(t, containerEnv(exporter, "REDIS_PASSWORD"))
				assert.NotContains(t, shutdown, "sentinel_cli")
				for _, v := range redisSpec.Volumes {
					assert.NotEqual(t, sentinelAuthVolumeName, v.Name)
				}
				return
			}
			want := &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "sentinel-auth"}, Key: "password"}
			assert.Equal(t, []string{"sh", "-c"}, copyC.Command[:2])
			assert.Equal(t, want, containerEnv(copyC, "SENTINEL_PASSWORD").ValueFrom.SecretKeyRef)
			assert.Equal(t, want, containerEnv(sentinel, "REDISCLI_AUTH").ValueFrom.SecretKeyRef)
			assert.Equal(t, want, containerEnv(exporter, "REDIS_PASSWORD").ValueFrom.SecretKeyRef)
			assert.Contains(t, redisSpec.Volumes, redisSentinelAuthVolume(rf))
			assert.Contains(t, redisSpec.Containers[0].VolumeMounts, redisSentinelAuthVolumeMount())
			assert.Equal(t, 3, strings.Count(shutdown, "$(sentinel_cli "))
			assert.NotContains(t, shutdown, "$($t redis-cli -h")
		})
	}
}

// The user can still set REDISCLI_AUTH of the Sentinel container and
// REDIS_PASSWORD of the exporter, for example from another key.
func TestSentinelAuthKeepsUserEnv(t *testing.T) {
	rf := generateRFWithSentinelAuth()
	rf.Spec.Sentinel.Env = []corev1.EnvVar{{Name: "REDISCLI_AUTH", Value: "mine"}}
	rf.Spec.Sentinel.Exporter.Env = []corev1.EnvVar{{Name: "REDIS_PASSWORD", Value: "mine"}}
	spec := generateSentinelDeployment(rf, nil, nil).Spec.Template.Spec
	for _, c := range spec.Containers[:2] {
		var values []string
		for _, e := range c.Env {
			if e.Name == "REDISCLI_AUTH" || e.Name == "REDIS_PASSWORD" {
				values = append(values, e.Value)
			}
		}
		assert.Equal(t, []string{"mine"}, values, c.Name)
	}
}

func TestSetSentinelAuthChecksum(t *testing.T) {
	plain := corev1.PodTemplateSpec{}
	setSentinelAuthChecksum(generateRFWithOwner(), &plain, "s3cret")
	assert.Empty(t, plain.Annotations)

	rf := generateRFWithSentinelAuth()
	a, b := corev1.PodTemplateSpec{}, corev1.PodTemplateSpec{}
	setSentinelAuthChecksum(rf, &a, "s3cret")
	setSentinelAuthChecksum(rf, &b, "changed")
	assert.NotEmpty(t, a.Annotations[sentinelAuthSecretChecksumAnnotation])
	assert.NotEqual(t, a.Annotations[sentinelAuthSecretChecksumAnnotation], b.Annotations[sentinelAuthSecretChecksumAnnotation])
	assert.NotContains(t, a.Annotations[sentinelAuthSecretChecksumAnnotation], "s3cret")
}

// TestSentinelConfigCopyScript runs the script of the init container and
// starts a Sentinel with its sentinel.conf. The Sentinel must then take the
// password from the Secret, also with quotes, backslashes and spaces.
func TestSentinelConfigCopyScript(t *testing.T) {
	if _, err := exec.LookPath("redis-server"); err != nil {
		t.Skip("redis-server not found on PATH")
	}
	for _, password := range []string{"s3cret", `a "quoted" pass\word with spaces $HOME`} {
		src, dst := t.TempDir(), t.TempDir()
		port := freeTCPPort(t)
		conf := "port " + strconv.Itoa(port) + "\nbind 127.0.0.1\ndir " + dst + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(src, sentinelConfigFileName), []byte(conf), 0o600))

		c := generateSentinelConfigCopyContainer(generateRFWithSentinelAuth())
		script := strings.NewReplacer("/redis-writable/", dst+"/", "/redis/", src+"/").Replace(c.Command[2])
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = append(os.Environ(), "SENTINEL_PASSWORD="+password)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))

		sentinel := exec.Command("redis-server", filepath.Join(dst, sentinelConfigFileName), "--sentinel", "--daemonize", "no", "--logfile", filepath.Join(dst, "log.txt"))
		require.NoError(t, sentinel.Start())
		t.Cleanup(func() { _ = sentinel.Process.Kill(); _ = sentinel.Wait() })

		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		withPass := rediscli.NewClient(&rediscli.Options{Addr: addr, Password: password})
		noPass := rediscli.NewClient(&rediscli.Options{Addr: addr})
		t.Cleanup(func() { _ = withPass.Close(); _ = noPass.Close() })
		require.Eventually(t, func() bool { return withPass.Ping(context.Background()).Err() == nil }, 5*time.Second, 25*time.Millisecond, password)
		assert.ErrorContains(t, noPass.Ping(context.Background()).Err(), "NOAUTH")
	}
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}
