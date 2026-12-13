package redis

import (
	"context"
	"net"
	"time"

	rediscli "github.com/redis/go-redis/v9"
	redisfailoverv1 "github.com/saremox/redis-operator/api/redisfailover/v1"
	"github.com/saremox/redis-operator/log"
	"github.com/saremox/redis-operator/metrics"
)

// Client sends the commands of the operator to Redis and Sentinel.
type Client interface {
	GetNumberSentinelsInMemory(ip string) (int32, error)
	GetNumberSentinelSlavesInMemory(ip string) (int32, error)
	ResetSentinel(ip string) error
	GetSlaveOf(ip, port, password string) (string, error)
	IsMaster(ip, port, password string) (bool, error)
	MonitorRedisWithPort(ip, monitor, port, quorum, password string) error
	MakeMaster(ip, port, password string) error
	MakeSlaveOfWithPort(ip, port, masterIP, masterPort, password string) error
	DisconnectClients(ip, port, password string) error
	GetSentinelMonitor(ip string) (string, string, error)
	GetSentinelReplicas(ip string) ([]string, error)
	SentinelMasterDown(ip string) (bool, error)
	GetSentinelFailover(ip string) (SentinelFailover, error)
	GetSentinelMasterIP(ip string) (string, error)
	GetSentinelPeers(ip string) (SentinelPeers, error)
	SetCustomSentinelConfig(ip string, configs []string) error
	SetCustomRedisConfig(ip string, port string, configs []string, password string) error
	SlaveIsReady(ip, port, password string) (bool, error)
	SentinelCheckQuorum(ip string) error
	GetReplicationInfo(ip, port, password string) (*ReplicationInfo, error)
	GetMemoryInfo(ip, port, password string) (*MemoryInfo, error)
	SetPassword(ip, port, password, newPassword string) error
	SetSentinelAuthPass(ip, password string) error
	FailoverTo(ip, port, password, targetIP string, timeout time.Duration) error
	FailoverAbort(ip, port, password string) error
	GetRunID(ip, port, password string) (string, error)
	GetFailoverState(ip, port, password string) (string, error)
	GetAutoscalerInfo(ip, port, password string) (*AutoscalerInfo, error)
}

type client struct {
	metricsRecorder metrics.Recorder
}

func New(metricsRecorder metrics.Recorder) Client {
	return &client{
		metricsRecorder: metricsRecorder,
	}
}

const (
	sentinelsNumberREString = "sentinels=([0-9]+)"
	slaveNumberREString     = "slaves=([0-9]+)"
	sentinelStatusREString  = "status=([a-z]+)"
	redisRoleMaster         = "role:master"
	redisSyncing            = "master_sync_in_progress:1"
	redisMasterSillPending  = "master_host:127.0.0.1"
	redisLinkUp             = "master_link_status:up"
	redisPort               = "6379"
	sentinelPort            = "26379"
	masterName              = redisfailoverv1.DefaultSentinelMasterName
)

// Redis answers the operator in milliseconds. The go-redis defaults (3s read
// timeout, 5s dial timeout, 3 retries) let one unreachable pod hold a
// reconcile for 12-20s per call.
//
// The parsers of Sentinel replies read RESP2 arrays. RESP3 gives maps, so the
// client stays on RESP2. CLIENT SETINFO costs a round trip on each of the
// short-lived connections, and Redis before 7.2 rejects it.
func redisOptions(addr, password string) *rediscli.Options {
	return &rediscli.Options{
		Addr:            addr,
		OnConnect:       authOnConnect(password),
		Protocol:        2,
		DisableIdentity: true,
		DialTimeout:     2 * time.Second,
		ReadTimeout:     2 * time.Second,
		WriteTimeout:    2 * time.Second,
		MaxRetries:      1,
	}
}

// authOnConnect sends AUTH instead of the HELLO AUTH that go-redis sends for
// Options.Password. Redis accepts any password in HELLO when it has none, but
// refuses it in AUTH. The password rollout needs that error to find a Redis
// without a password (IsNoPasswordError).
func authOnConnect(password string) func(context.Context, *rediscli.Conn) error {
	if password == "" {
		return nil
	}
	return func(ctx context.Context, cn *rediscli.Conn) error {
		return cn.Auth(ctx, password).Err()
	}
}

func closeClient(rClient *rediscli.Client) {
	if err := rClient.Close(); err != nil {
		log.Error(err.Error())
	}
}

// addrHost returns the host part of addr for a metric label. A split on ":"
// breaks an IPv6 address.
func addrHost(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return host
}

// quickOptions are for a check whose caller treats a slow answer like no
// answer. Each step waits 500ms at most, and the client does not retry.
func quickOptions(addr, password string) *rediscli.Options {
	options := redisOptions(addr, password)
	options.DialTimeout, options.ReadTimeout, options.WriteTimeout = 500*time.Millisecond, 500*time.Millisecond, 500*time.Millisecond
	options.MaxRetries = -1
	return options
}
