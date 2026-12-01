package queue_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/shridarpatil/whatomate/internal/queue"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testGroup returns a group consumer on a stream of its own, with timings
// short enough to watch a reclaim happen inside a test.
func testGroup(t *testing.T, client *redis.Client, name string) *queue.GroupConsumer {
	t.Helper()
	stream := "test:group:" + uuid.NewString()
	t.Cleanup(func() { client.Del(context.Background(), stream) })

	g := &queue.GroupConsumer{
		Client:       client,
		Stream:       stream,
		Group:        "test-group",
		Name:         name,
		Log:          testutil.NopLogger(),
		Block:        50 * time.Millisecond,
		MinIdle:      100 * time.Millisecond,
		ReclaimEvery: 150 * time.Millisecond,
	}
	require.NoError(t, g.EnsureGroup(context.Background()))
	return g
}

func groupPending(t *testing.T, g *queue.GroupConsumer) int64 {
	t.Helper()
	res, err := g.Client.XPending(context.Background(), g.Stream, g.Group).Result()
	require.NoError(t, err)
	return res.Count
}

// A message a running consumer failed to ack used to sit in the pending list
// until a worker restarted. It is now retried by the running consumer.
func TestGroupConsumer_RetriesFailedEntryWithoutRestart(t *testing.T) {
	client := skipIfNoRedis(t)
	g := testGroup(t, client, "worker-a")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	require.NoError(t, client.XAdd(ctx, &redis.XAddArgs{
		Stream: g.Stream, Values: map[string]any{"n": "1"},
	}).Err())

	var calls atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = g.Run(ctx, func(context.Context, redis.XMessage) error {
			if calls.Add(1) == 1 {
				return errors.New("transient failure")
			}
			return nil
		})
	}()

	testutil.AssertEventually(t, func() bool { return calls.Load() >= 2 }, 4*time.Second,
		"the failed entry is retried by the running consumer")
	testutil.AssertEventually(t, func() bool { return groupPending(t, g) == 0 }, 2*time.Second,
		"the retried entry is acknowledged")
	cancel()
	<-done
}

// A consumer that died holding an entry: another live consumer takes it over
// once it has been idle, without either of them restarting.
func TestGroupConsumer_ReclaimsEntryFromDeadConsumer(t *testing.T) {
	client := skipIfNoRedis(t)
	g := testGroup(t, client, "worker-live")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	require.NoError(t, client.XAdd(ctx, &redis.XAddArgs{
		Stream: g.Stream, Values: map[string]any{"n": "1"},
	}).Err())

	// "worker-dead" reads the entry and never acks it.
	_, err := client.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group: g.Group, Consumer: "worker-dead", Streams: []string{g.Stream, ">"}, Count: 1,
	}).Result()
	require.NoError(t, err)
	require.Equal(t, int64(1), groupPending(t, g))

	var calls atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = g.Run(ctx, func(context.Context, redis.XMessage) error {
			calls.Add(1)
			return nil
		})
	}()

	testutil.AssertEventually(t, func() bool { return calls.Load() == 1 }, 4*time.Second,
		"the live consumer reclaims the dead consumer's entry")
	testutil.AssertEventually(t, func() bool { return groupPending(t, g) == 0 }, 2*time.Second,
		"the reclaimed entry is acknowledged")
	cancel()
	<-done
	assert.Equal(t, int32(1), calls.Load(), "an acknowledged entry is not handled again")
}

// An entry that never succeeds is given up on after MaxDeliveries instead of
// being retried for ever.
func TestGroupConsumer_GivesUpAfterMaxDeliveries(t *testing.T) {
	client := skipIfNoRedis(t)
	g := testGroup(t, client, "worker-a")
	g.MaxDeliveries = 3
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	require.NoError(t, client.XAdd(ctx, &redis.XAddArgs{
		Stream: g.Stream, Values: map[string]any{"n": "1"},
	}).Err())

	var calls atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = g.Run(ctx, func(context.Context, redis.XMessage) error {
			calls.Add(1)
			return errors.New("always fails")
		})
	}()

	testutil.AssertEventually(t, func() bool { return calls.Load() >= 3 }, 4*time.Second,
		"the failing entry is delivered MaxDeliveries times")
	testutil.AssertEventually(t, func() bool { return groupPending(t, g) == 0 }, 2*time.Second,
		"a poisoned entry is acknowledged after MaxDeliveries")
	// Long enough for another reclaim pass, which must find nothing.
	time.Sleep(400 * time.Millisecond)
	cancel()
	<-done
	assert.Equal(t, int32(3), calls.Load())
}
