package calling

import (
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/config"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zerodha/logf"
)

func lifecycleManager() *Manager {
	return &Manager{
		sessions: make(map[string]*CallSession),
		log:      logf.New(logf.Opts{}),
		config:   &config.CallingConfig{MaxCallDuration: 3600},
	}
}

func registerTestSession(m *Manager, id string) *CallSession {
	s := &CallSession{
		ID:             id,
		OrganizationID: uuid.New(),
		Status:         models.CallStatusAnswered,
		DTMFBuffer:     make(chan byte, 32),
		BridgeStarted:  make(chan struct{}),
		StartedAt:      time.Now(),
	}
	m.mu.Lock()
	m.sessions[id] = s
	m.mu.Unlock()
	return s
}

// A DTMF packet processed after (or while) the call hangs up used to send on
// the closed DTMFBuffer and panic the process (COR-14).
func TestSendDTMFDigit_AfterCleanupDoesNotPanic(t *testing.T) {
	m := lifecycleManager()
	s := registerTestSession(m, "call-dtmf")

	m.cleanupSession(s.ID)

	assert.NotPanics(t, func() {
		for i := 0; i < 100; i++ {
			sendDTMFDigit(s, '1', m.log)
		}
	})
}

func TestSendDTMFDigit_ConcurrentWithCleanup(t *testing.T) {
	for i := 0; i < 50; i++ {
		m := lifecycleManager()
		s := registerTestSession(m, "call-race")

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				sendDTMFDigit(s, '5', m.log)
			}
		}()
		go func() {
			defer wg.Done()
			m.cleanupSession(s.ID)
		}()
		wg.Wait()
	}
}

// IVR readers used to rely on the buffer being closed to notice the hangup;
// they now return as soon as the session's done channel closes.
func TestWaitForDTMF_ReturnsWhenSessionEnds(t *testing.T) {
	m := lifecycleManager()
	s := registerTestSession(m, "call-wait")

	result := make(chan bool, 1)
	go func() {
		_, ok := m.waitForDTMF(s, time.Minute, 1)
		result <- ok
	}()

	time.Sleep(20 * time.Millisecond)
	m.cleanupSession(s.ID)

	select {
	case ok := <-result:
		assert.False(t, ok)
	case <-time.After(2 * time.Second):
		t.Fatal("waitForDTMF did not return after cleanup")
	}
}

func TestCleanupSession_IsIdempotent(t *testing.T) {
	m := lifecycleManager()
	s := registerTestSession(m, "call-twice")

	assert.NotPanics(t, func() {
		m.cleanupSession(s.ID)
		m.cleanupSession(s.ID)
	})
	assert.True(t, s.isClosed())
	select {
	case <-s.Done():
	default:
		t.Fatal("done channel not closed")
	}
	require.Nil(t, m.GetSession(s.ID))
}
