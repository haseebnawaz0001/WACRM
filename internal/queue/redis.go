package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/zerodha/logf"
)

const (
	// StreamName is the Redis stream for campaign jobs
	StreamName = "whatomate:campaigns"

	// ConsumerGroup is the consumer group name for workers
	ConsumerGroup = "campaign-workers"

	// BlockTimeout is how long to block waiting for new messages
	BlockTimeout = 5 * time.Second

	// ClaimMinIdleTime is the minimum idle time before claiming a pending
	// message. It must stay well above the time one job can take (the Meta
	// call times out after 30s), or a job still running is handed to a
	// second worker.
	ClaimMinIdleTime = 5 * time.Minute

	// ReclaimInterval is how often a running consumer looks for stale
	// pending messages.
	ReclaimInterval = time.Minute

	// MaxDeliveries stops a job that keeps failing from being retried for
	// ever. It is acknowledged and logged after this many deliveries.
	MaxDeliveries = 10
)

// RedisQueue implements the Queue interface using Redis Streams
type RedisQueue struct {
	client *redis.Client
	log    logf.Logger
}

// NewRedisQueue creates a new Redis queue
func NewRedisQueue(client *redis.Client, log logf.Logger) *RedisQueue {
	return &RedisQueue{
		client: client,
		log:    log,
	}
}

// EnqueueRecipient adds a single recipient job to the queue
func (q *RedisQueue) EnqueueRecipient(ctx context.Context, job *RecipientJob) error {
	if job.EnqueuedAt.IsZero() {
		job.EnqueuedAt = time.Now()
	}

	payload, err := json.Marshal(job)
	if err != nil {
		return fmt.Errorf("failed to marshal recipient job: %w", err)
	}

	_, err = q.client.XAdd(ctx, &redis.XAddArgs{
		Stream: StreamName,
		Values: map[string]any{
			"type":    string(JobTypeRecipient),
			"payload": string(payload),
		},
	}).Result()

	if err != nil {
		return fmt.Errorf("failed to enqueue recipient job: %w", err)
	}

	return nil
}

// EnqueueRecipients adds multiple recipient jobs to the queue using pipeline
func (q *RedisQueue) EnqueueRecipients(ctx context.Context, jobs []*RecipientJob) error {
	if len(jobs) == 0 {
		return nil
	}

	pipe := q.client.Pipeline()
	now := time.Now()

	for _, job := range jobs {
		if job.EnqueuedAt.IsZero() {
			job.EnqueuedAt = now
		}

		payload, err := json.Marshal(job)
		if err != nil {
			return fmt.Errorf("failed to marshal recipient job: %w", err)
		}

		pipe.XAdd(ctx, &redis.XAddArgs{
			Stream: StreamName,
			Values: map[string]any{
				"type":    string(JobTypeRecipient),
				"payload": string(payload),
			},
		})
	}

	_, err := pipe.Exec(ctx)
	if err != nil {
		return fmt.Errorf("failed to enqueue recipient jobs: %w", err)
	}

	q.log.Info("Recipient jobs enqueued", "count", len(jobs), "campaign_id", jobs[0].CampaignID)
	return nil
}

// Close closes the queue connection
func (q *RedisQueue) Close() error {
	return nil // Redis client is managed externally
}

// RedisConsumer implements the Consumer interface using Redis Streams
type RedisConsumer struct {
	log        logf.Logger
	consumerID string
	group      *GroupConsumer
}

// NewRedisConsumer creates a new Redis consumer
func NewRedisConsumer(client *redis.Client, log logf.Logger) (*RedisConsumer, error) {
	// Generate unique consumer ID
	hostname, _ := os.Hostname()
	consumerID := fmt.Sprintf("worker-%s-%d", hostname, os.Getpid())

	group := &GroupConsumer{
		Client:        client,
		Stream:        StreamName,
		Group:         ConsumerGroup,
		Name:          consumerID,
		Log:           log,
		Count:         1,
		Block:         BlockTimeout,
		MinIdle:       ClaimMinIdleTime,
		ReclaimEvery:  ReclaimInterval,
		MaxDeliveries: MaxDeliveries,
	}

	// Create consumer group if it doesn't exist
	if err := group.EnsureGroup(context.Background()); err != nil {
		return nil, fmt.Errorf("failed to create consumer group: %w", err)
	}

	log.Info("Redis consumer initialized", "consumer_id", consumerID)
	return &RedisConsumer{
		log:        log,
		consumerID: consumerID,
		group:      group,
	}, nil
}

// Consume starts consuming jobs from the queue. A job a worker took and never
// acknowledged, because the worker crashed or the handler failed, is reclaimed
// once it has been idle for ClaimMinIdleTime. The check runs every
// ReclaimInterval, not only at startup (review COR-03 item 4, COR-36).
//
// A reclaimed job may already have been sent. The worker's per-recipient claim
// (pending, then sending, then sent or failed) makes running it again safe.
func (c *RedisConsumer) Consume(ctx context.Context, handler JobHandler) error {
	c.log.Info("Starting to consume jobs", "consumer_id", c.consumerID)

	err := c.group.Run(ctx, func(ctx context.Context, msg redis.XMessage) error {
		return c.processMessage(ctx, msg, handler)
	})
	if ctx.Err() != nil {
		c.log.Info("Consumer shutting down")
	}
	return err
}

// processMessage processes a single message from the stream
func (c *RedisConsumer) processMessage(ctx context.Context, msg redis.XMessage, handler JobHandler) error {
	jobType, ok := msg.Values["type"].(string)
	if !ok {
		return fmt.Errorf("invalid message: missing type")
	}

	payload, ok := msg.Values["payload"].(string)
	if !ok {
		return fmt.Errorf("invalid message: missing payload")
	}

	switch JobType(jobType) {
	case JobTypeRecipient:
		var job RecipientJob
		if err := json.Unmarshal([]byte(payload), &job); err != nil {
			return fmt.Errorf("failed to unmarshal recipient job: %w", err)
		}
		c.log.Debug("Processing recipient job", "campaign_id", job.CampaignID, "recipient_id", job.RecipientID, "message_id", msg.ID)
		return handler.HandleRecipientJob(ctx, &job)

	default:
		return fmt.Errorf("unknown job type: %s", jobType)
	}
}

// Close closes the consumer connection
func (c *RedisConsumer) Close() error {
	return nil // Redis client is managed externally
}
