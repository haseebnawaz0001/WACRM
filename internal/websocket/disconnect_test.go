package websocket_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/websocket"
	"github.com/stretchr/testify/assert"
)

// Follow-up to SEC-04/SEC-08: a deactivated or removed user's open socket
// stops receiving. DisconnectUser closes it; the client must sign in again.
func TestHub_DisconnectUser_StopsDelivery(t *testing.T) {
	hub := newTestHub(t)
	orgID := uuid.New()
	gone := uuid.New()
	stays := uuid.New()

	goneClient := newTestClient(hub, gone, orgID)
	staysClient := newTestClient(hub, stays, orgID)
	hub.Register(goneClient)
	hub.Register(staysClient)
	waitForClientCount(t, hub, 2)

	assert.Equal(t, 1, hub.DisconnectUser(nil, gone))
	waitForClientCount(t, hub, 1)

	hub.BroadcastToOrg(orgID, websocket.WSMessage{Type: websocket.TypeNewMessage, Payload: map[string]any{"x": 1}})
	waitForMessage(t, staysClient)

	// The disconnected client's channel is closed: nothing more arrives.
	select {
	case data, ok := <-websocket.ClientSendChan(goneClient):
		assert.False(t, ok, "got %s after disconnect", data)
	case <-time.After(time.Second):
		t.Fatal("the disconnected client's channel was not closed")
	}
}

// SEC-28: a broadcast naming a contact reaches only its audience.
func TestHub_ContactBroadcastsRespectTheAudience(t *testing.T) {
	hub := newTestHub(t)
	orgID := uuid.New()
	allowed, denied, contactID := uuid.New(), uuid.New(), uuid.New()
	hub.SetAudience(func(_, c uuid.UUID, candidates []uuid.UUID) []uuid.UUID {
		if c != contactID {
			return nil
		}
		return []uuid.UUID{allowed}
	})

	a := newTestClient(hub, allowed, orgID)
	d := newTestClient(hub, denied, orgID)
	hub.Register(a)
	hub.Register(d)
	waitForClientCount(t, hub, 2)

	hub.BroadcastToOrg(orgID, websocket.WSMessage{Type: "reaction_update",
		Payload: map[string]any{"contact_id": contactID.String()}})
	waitForMessage(t, a)
	select {
	case data := <-websocket.ClientSendChan(d):
		t.Fatalf("denied user got %s", data)
	case <-time.After(200 * time.Millisecond):
	}
}
