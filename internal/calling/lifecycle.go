package calling

import (
	"time"

	"github.com/google/uuid"
	"github.com/pion/webrtc/v4"
	"github.com/shridarpatil/whatomate/internal/models"
	"gorm.io/gorm"
)

// Session lifetime limits (COR-15).
//
// A session is normally torn down by the "ended" webhook or by a peer
// connection reporting Failed. When the webhook is lost and the connection
// never fails, nothing would ever release the session, its peer connections
// and its goroutines. Two backstops close that gap: a per-session timer at
// MaxCallDuration, and a periodic sweep that ends sessions whose caller-side
// connection has received no RTP for mediaIdleTimeout.
const (
	mediaIdleTimeout   = 2 * time.Minute
	mediaSweepInterval = 30 * time.Second
)

// trackSession arms the max-duration timer for a newly registered session and
// makes sure the idle-media sweep is running.
func (m *Manager) trackSession(session *CallSession) {
	maxDur := time.Duration(m.config.MaxCallDuration) * time.Second
	if maxDur <= 0 {
		maxDur = time.Hour
	}

	session.mu.Lock()
	if !session.closed {
		if session.maxDurationTimer != nil {
			session.maxDurationTimer.Stop()
		}
		callID := session.ID
		session.maxDurationTimer = time.AfterFunc(maxDur, func() {
			m.endSessionByLimit(callID, "max_call_duration")
		})
		if session.lastMediaAt.IsZero() {
			session.lastMediaAt = time.Now()
		}
	}
	session.mu.Unlock()

	m.sweepOnce.Do(func() { go m.runMediaSweep() })
}

// runMediaSweep periodically ends sessions with no inbound media. It runs for
// the life of the process, like the manager itself.
func (m *Manager) runMediaSweep() {
	ticker := time.NewTicker(mediaSweepInterval)
	defer ticker.Stop()
	for now := range ticker.C {
		m.sweepIdleSessions(now)
	}
}

// sweepIdleSessions ends every session whose caller-side connection has not
// received a packet for mediaIdleTimeout.
func (m *Manager) sweepIdleSessions(now time.Time) {
	m.mu.RLock()
	snapshot := make([]*CallSession, 0, len(m.sessions))
	for _, s := range m.sessions {
		snapshot = append(snapshot, s)
	}
	m.mu.RUnlock()

	for _, s := range snapshot {
		packets := m.inboundPackets(s)

		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			continue
		}
		if s.lastMediaAt.IsZero() {
			s.lastMediaAt = s.StartedAt
			if s.lastMediaAt.IsZero() {
				s.lastMediaAt = now
			}
		}
		if packets > s.lastPacketCount {
			s.lastPacketCount = packets
			s.lastMediaAt = now
		}
		idle := now.Sub(s.lastMediaAt)
		callID := s.ID
		s.mu.Unlock()

		if idle >= mediaIdleTimeout {
			m.log.Warn("Ending call with no media activity",
				"call_id", callID, "idle", idle.String())
			go m.endSessionByLimit(callID, "media_idle")
		}
	}
}

// inboundPackets totals the RTP packets received on the session's
// caller-side connection: the WhatsApp leg for outgoing calls, the caller's
// connection for incoming ones.
func (m *Manager) inboundPackets(s *CallSession) uint64 {
	if m.packetCounter != nil {
		return m.packetCounter(s)
	}

	s.mu.Lock()
	pc := s.PeerConnection
	if s.Direction == models.CallDirectionOutgoing {
		pc = s.WAPeerConn
	}
	s.mu.Unlock()
	if pc == nil {
		return 0
	}

	var total uint64
	for _, st := range pc.GetStats() {
		if in, ok := st.(webrtc.InboundRTPStreamStats); ok {
			total += uint64(in.PacketsReceived)
		}
	}
	return total
}

// endSessionByLimit tears a session down because a lifetime limit was hit:
// it closes the call log, ends a live transfer, tells WhatsApp to hang up and
// releases every resource. Every step tolerates the session already being
// gone, so it is safe to race with the normal hangup path.
func (m *Manager) endSessionByLimit(callID, reason string) {
	session := m.GetSession(callID)
	if session == nil {
		return
	}

	session.mu.Lock()
	if session.closed {
		session.mu.Unlock()
		return
	}
	callLogID := session.CallLogID
	transferID := session.TransferID
	transferStatus := session.TransferStatus
	session.mu.Unlock()

	m.log.Warn("Ending call session at lifetime limit", "call_id", callID, "reason", reason)

	if m.db != nil && callLogID != uuid.Nil {
		now := time.Now()
		// Close the log only if the normal path has not: a call that was
		// answered is completed, one that never was is missed.
		m.db.Model(&models.CallLog{}).
			Where("id = ? AND ended_at IS NULL", callLogID).
			Updates(map[string]any{
				"status": gorm.Expr("CASE WHEN answered_at IS NULL THEN ? ELSE ? END",
					models.CallStatusMissed, models.CallStatusCompleted),
				"ended_at":        now,
				"disconnected_by": models.DisconnectedBySystem,
			})
	}

	if transferID != uuid.Nil && transferStatus == models.CallTransferStatusConnected {
		m.EndTransfer(transferID)
	}

	if m.db != nil && m.whatsapp != nil {
		m.terminateCallBySession(session)
	}

	m.forceCleanupSession(callID)
}
