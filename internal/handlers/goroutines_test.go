package handlers_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/shridarpatil/whatomate/internal/handlers"
	"github.com/shridarpatil/whatomate/test/testutil"
)

// clearWebhookCache clears the webhook cache for a specific organization.
// This ensures test isolation when using shared Redis.
func clearWebhookCache(t *testing.T, redisClient *redis.Client, orgID uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	cacheKey := fmt.Sprintf("webhooks:%s", orgID.String())
	redisClient.Del(ctx, cacheKey)
}

func TestApp_WaitForBackgroundTasks(t *testing.T) {
	t.Parallel()

	t.Run("returns immediately when no background tasks", func(t *testing.T) {
		t.Parallel()

		app := &handlers.App{
			Log: testutil.NopLogger(),
		}

		done := make(chan struct{})
		go func() {
			app.WaitForBackgroundTasks()
			close(done)
		}()

		select {
		case <-done:
			// Expected - should return immediately when no background tasks
		case <-time.After(time.Second):
			t.Fatal("WaitForBackgroundTasks should return immediately when no tasks are running")
		}
	})
}
