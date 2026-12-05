package redis

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	rediscli "github.com/go-redis/redis/v8"
)

// switchMasterChannel is the Sentinel event that each Sentinel publishes when
// it changes the address of its master.
const switchMasterChannel = "+switch-master"

// switchMasterIdle is the time without a message after which the watch sends
// a PING. A lost Sentinel pod does not close the TCP connection, so only a
// PING without an answer shows that the connection is dead.
var switchMasterIdle = 30 * time.Second

// WatchSwitchMaster subscribes to +switch-master on the Sentinel at addr. It
// calls onSubscribed when the subscription is active and onSwitch for each
// event. It returns when ctx is done or when the connection fails. It does not
// reconnect, because the caller must know that it can have lost events.
func WatchSwitchMaster(ctx context.Context, addr string, onSubscribed, onSwitch func()) error {
	options := redisOptions(addr, "")
	rClient := rediscli.NewClient(options)
	defer closeClient(rClient)
	pubsub := rClient.Subscribe(ctx, switchMasterChannel)
	// go-redis v8 does not end a blocked read when ctx is done.
	stop := context.AfterFunc(ctx, func() { _ = pubsub.Close() })
	defer stop()
	defer func() { _ = pubsub.Close() }()

	if _, err := pubsub.ReceiveTimeout(ctx, options.ReadTimeout); err != nil {
		return watchError(ctx, fmt.Errorf("SUBSCRIBE %s: %w", switchMasterChannel, err))
	}
	onSubscribed()

	pingSent := false
	for {
		msg, err := pubsub.ReceiveTimeout(ctx, switchMasterIdle)
		var netErr net.Error
		switch {
		case err == nil:
		case errors.As(err, &netErr) && netErr.Timeout() && !pingSent:
			if err := pubsub.Ping(ctx); err != nil {
				return watchError(ctx, fmt.Errorf("PING: %w", err))
			}
			pingSent = true
			continue
		default:
			return watchError(ctx, fmt.Errorf("receive %s: %w", switchMasterChannel, err))
		}
		pingSent = false
		if m, ok := msg.(*rediscli.Message); ok && m.Channel == switchMasterChannel {
			onSwitch()
		}
	}
}

// watchError hides the error of the closed connection when ctx ends the watch.
func watchError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	return err
}
