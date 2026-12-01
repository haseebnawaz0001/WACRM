package calling

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pion/webrtc/v4"
	"github.com/shridarpatil/whatomate/internal/models"
	"github.com/shridarpatil/whatomate/test/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func waitingTransferSession(m *Manager, id string) (*CallSession, uuid.UUID, chan struct{}) {
	s := registerTestSession(m, id)
	transferID := uuid.New()
	accepted := make(chan struct{})
	s.TransferID = transferID
	s.TransferStatus = models.CallTransferStatusWaiting
	s.TransferAccepted = accepted
	return s, transferID, accepted
}

// A failed connect after the claim used to leave the transfer Connected with
// rotation and timeout stopped: the caller sat on hold music forever (COR-13).
func TestConnectAgentToTransfer_FailureRestoresWaiting(t *testing.T) {
	m := lifecycleManager()
	m.config.TransferTimeoutSecs = 60
	s, transferID, oldAccepted := waitingTransferSession(m, "call-rollback")

	_, err := m.ConnectAgentToTransfer(transferID, uuid.New(), "not an sdp offer")
	require.Error(t, err)

	s.mu.Lock()
	status := s.TransferStatus
	newAccepted := s.TransferAccepted
	cancel := s.TransferCancel
	agentPC := s.AgentPC
	s.mu.Unlock()

	assert.Equal(t, models.CallTransferStatusWaiting, status, "claim must be rolled back")
	assert.Nil(t, agentPC, "failed agent PC must not be stored")
	require.NotNil(t, cancel, "a timeout must be re-armed")

	select {
	case <-oldAccepted:
	default:
		t.Fatal("the original rotation signal should have been closed by the claim")
	}
	require.NotNil(t, newAccepted)
	select {
	case <-newAccepted:
		t.Fatal("the re-armed acceptance signal must be open")
	default:
	}

	// A second agent can now claim it.
	_, err = m.ConnectAgentToTransfer(transferID, uuid.New(), "still not an sdp offer")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "not in waiting state")

	cancel()
}

// The re-armed timeout really fires: nobody accepting afterwards ends in
// no_answer rather than an endless hold.
func TestConnectAgentToTransfer_RearmedTimeoutFires(t *testing.T) {
	m := lifecycleManager()
	m.db = testutil.SetupTestDB(t) // no_answer writes the outcome
	m.config.TransferTimeoutSecs = 1
	s, transferID, _ := waitingTransferSession(m, "call-rearm")

	_, err := m.ConnectAgentToTransfer(transferID, uuid.New(), "bad")
	require.Error(t, err)

	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.TransferStatus == models.CallTransferStatusNoAnswer
	}, 3*time.Second, 20*time.Millisecond)
}

// If the caller hung up while the agent was connecting, the agent's PC must
// not be stored on the dead session, where nobody would close it.
func TestAttachAgentPC_RefusesDeadSession(t *testing.T) {
	m := lifecycleManager()
	s, transferID, _ := waitingTransferSession(m, "call-dead")
	s.TransferStatus = models.CallTransferStatusConnected

	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer func() { _ = pc.Close() }()

	m.forceCleanupSession(s.ID)

	assert.False(t, attachAgentPC(s, transferID, pc, nil))
	s.mu.Lock()
	assert.Nil(t, s.AgentPC)
	s.mu.Unlock()

	// And a rollback on a dead session is a no-op.
	m.rollbackTransferClaim(s, transferID, assert.AnError)
	s.mu.Lock()
	assert.Nil(t, s.TransferCancel)
	s.mu.Unlock()
}

func TestAttachAgentPC_RefusesTransferThatMovedOn(t *testing.T) {
	m := lifecycleManager()
	s, transferID, _ := waitingTransferSession(m, "call-moved")
	s.TransferStatus = models.CallTransferStatusCompleted // EndTransfer ran

	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer func() { _ = pc.Close() }()

	assert.False(t, attachAgentPC(s, transferID, pc, nil))

	s.TransferStatus = models.CallTransferStatusConnected
	assert.True(t, attachAgentPC(s, transferID, pc, nil))
}

// An agent who connected but whose microphone never arrived used to end the
// whole transfer, hanging up on the caller. The transfer is offered again
// instead, and the agent's peer connection is closed (batch N, item 8).
func TestCompleteTransferConnection_MissingAgentTrackReoffers(t *testing.T) {
	prev := agentTrackTimeout
	agentTrackTimeout = 50 * time.Millisecond
	defer func() { agentTrackTimeout = prev }()

	m := lifecycleManager()
	m.config.TransferTimeoutSecs = 60
	s, transferID, _ := waitingTransferSession(m, "call-no-mic")
	s.TransferStatus = models.CallTransferStatusConnected // claimed by the agent

	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	require.True(t, attachAgentPC(s, transferID, pc, nil))

	m.completeTransferConnection(s, transferID, uuid.New(), make(chan *webrtc.TrackRemote))

	s.mu.Lock()
	status := s.TransferStatus
	agentPC := s.AgentPC
	cancel := s.TransferCancel
	closed := s.closed
	s.mu.Unlock()

	assert.Equal(t, models.CallTransferStatusWaiting, status, "the transfer is offered again")
	assert.Nil(t, agentPC, "the silent agent's connection is released")
	assert.False(t, closed, "the caller's call is not ended")
	require.NotNil(t, cancel, "a timeout is re-armed")
	assert.Equal(t, webrtc.PeerConnectionStateClosed, pc.ConnectionState())
	cancel()
}
