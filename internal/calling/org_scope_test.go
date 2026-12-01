package calling

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SEC-14: the CallManager itself refuses a session from another org, so a
// handler that forgot the DB check still could not reach a foreign call.
func TestCallControls_CheckSessionOrg(t *testing.T) {
	m := lifecycleManager()
	s := registerTestSession(m, "call-org")
	s.CallLogID = uuid.New()
	otherOrg := uuid.New()

	assert.Same(t, s, m.GetSessionByCallLogID(s.OrganizationID, s.CallLogID))
	assert.Nil(t, m.GetSessionByCallLogID(otherOrg, s.CallLogID))

	require.Error(t, m.HoldCall(otherOrg, s.CallLogID))
	require.Error(t, m.ResumeCall(otherOrg, s.CallLogID))
	require.Error(t, m.HangupOutgoingCall(otherOrg, s.CallLogID, uuid.New()))
	require.Error(t, m.InitiateAgentTransfer(otherOrg, s.CallLogID, uuid.New(), nil, nil))

	assert.NotNil(t, m.GetSession(s.ID), "a refused control must leave the call alone")
}
