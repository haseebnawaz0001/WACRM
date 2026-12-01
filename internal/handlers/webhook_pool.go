package handlers

import (
	"hash/fnv"
)

// Inbound webhook work used to start one goroutine per message with no limit,
// so a burst (or, before signatures were enforced, a forged flood) could start
// unbounded goroutines and exhaust the database pool (SEC-01).
//
// webhookPool runs that work on a fixed number of workers. Each task carries a
// key, normally "<phone_number_id>|<customer>", and every key always lands on
// the same worker, so events for one conversation run one at a time and in
// the order Meta sent them. Before, two messages from the same customer in
// one delivery could be processed concurrently and in either order.
//
// When a worker's queue is full, submit blocks: the webhook request waits,
// which slows Meta's delivery instead of dropping events or growing memory.
const (
	webhookWorkers   = 16
	webhookQueueSize = 512
)

type webhookPool struct {
	queues []chan func()
}

func newWebhookPool(workers, queueSize int) *webhookPool {
	p := &webhookPool{queues: make([]chan func(), workers)}
	for i := range p.queues {
		q := make(chan func(), queueSize)
		p.queues[i] = q
		go func() {
			for task := range q {
				task()
			}
		}()
	}
	return p
}

func (p *webhookPool) submit(key string, task func()) {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	p.queues[h.Sum32()%uint32(len(p.queues))] <- task
}

// runWebhookTask queues fn on the webhook pool under key. Tasks are counted in
// a.wg so graceful shutdown waits for queued webhook work, and a panic in one
// task is logged without killing its worker.
func (a *App) runWebhookTask(key string, fn func()) {
	a.webhookPoolOnce.Do(func() {
		a.webhookPool = newWebhookPool(webhookWorkers, webhookQueueSize)
	})
	a.wg.Add(1)
	a.webhookPool.submit(key, func() {
		defer a.wg.Done()
		defer func() {
			if r := recover(); r != nil {
				a.Log.Error("Panic recovered in webhook task", "panic", r, "key", key)
			}
		}()
		fn()
	})
}
