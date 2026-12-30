package duties

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/networkconfig"
)

func TestBaseHandlerCanParticipate(t *testing.T) {
	handler := &baseHandler{logger: zap.NewNop(), netCfg: networkconfig.TestNetwork}
	firstSlot := handler.netCfg.FirstSlotAtEpoch(10)

	share := activeShare(1)
	require.True(t, handler.canParticipate(share, firstSlot-1), "no delay")

	share.SetMinParticipationEpoch(10)
	require.False(t, handler.canParticipate(share, firstSlot-1), "last slot of the delay")
	require.True(t, handler.canParticipate(share, firstSlot), "first slot after the delay")
}
