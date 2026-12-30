package runner

import (
	"context"
	"errors"
	"testing"

	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability/log/fields"
	"github.com/ssvlabs/ssv/protocol/v2/types/ssvtestingutils"
	"github.com/ssvlabs/ssv/ssvsigner/ekm"
)

// A validator that slashing protection refuses, such as one registered just before a restart, must cost the
// committee only its own attestation.
func TestCommitteeRunner_LeavesOutAttestersRefusedBySlashingProtection(t *testing.T) {
	t.Run("the rest of the committee duty is signed", func(t *testing.T) {
		env := newCommitteeRunnerEnv(t, []int{1, 2, 3}, &committeeDutyGuardStub{}, &doppelgangerStub{})
		logCore, logs := observer.New(zap.WarnLevel)
		env.logger = zap.New(logCore)
		env.refuseAttestations(1)
		// Slashing protection doesn't cover validator 1's sync committee duty.
		duty := ssvtestingutils.TestingCommitteeDuty([]int{1, 2}, []int{1, 3}, spec.DataVersionElectra)

		_, err := env.startAndDecideCommitteeDuty(t, duty)
		require.NoError(t, err)

		partialSigMsgs := partialSigBroadcasts(env.network.BroadcastedMsgs)
		require.Len(t, partialSigMsgs, 1)
		psig := decodeBroadcastedPartialSig(t, partialSigMsgs[0])
		signedBy := make([]phase0.ValidatorIndex, 0, len(psig.Messages))
		for _, msg := range psig.Messages {
			signedBy = append(signedBy, msg.ValidatorIndex)
		}
		require.ElementsMatch(t, []phase0.ValidatorIndex{2, 1, 3}, signedBy,
			"validator 2's attestation and the sync committee messages of validators 1 and 3")

		refusals := logs.FilterMessage("signing not permitted due to slashing protection").All()
		require.Len(t, refusals, 1)
		require.EqualValues(t, 1, refusals[0].ContextMap()[fields.FieldValidatorIndex])
		require.Equal(t, true, refusals[0].ContextMap()["own_validator"])
		require.Equal(t, errSlashingRefusal.Error(), refusals[0].ContextMap()["error"])
	})

	// The operator signs nothing, but takes part in the consensus and submits what the others sign.
	t.Run("every attester refused", func(t *testing.T) {
		env := newCommitteeRunnerEnv(t, []int{1, 2}, &committeeDutyGuardStub{}, &doppelgangerStub{})
		env.refuseAttestations(1, 2)
		duty := ssvtestingutils.TestingCommitteeDuty([]int{1, 2}, nil, spec.DataVersionElectra)

		_, err := env.startAndDecideCommitteeDuty(t, duty)
		require.NoError(t, err)
		require.NotEmpty(t, env.network.BroadcastedMsgs, "the operator must take part in the consensus")
		require.Empty(t, partialSigBroadcasts(env.network.BroadcastedMsgs))

		for operatorID := spectypes.OperatorID(2); operatorID <= 4; operatorID++ {
			msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, operatorID)
			require.NoError(t, env.runner.ProcessPostConsensus(t.Context(), env.logger, msg))
		}
		require.Len(t, env.beacon.GetBroadcastedRoots(), 2)
		require.True(t, env.runner.State.Succeeded)
	})

	// The vote checkers must accept the vote despite the refused validator, but still check it for the others.
	for _, tc := range []struct {
		name   string
		netCfg *networkconfig.Network
	}{
		{name: "pre-Gloas", netCfg: networkconfig.TestNetwork},
		{name: "Gloas", netCfg: networkconfig.TestNetworkWithGloas(0)},
	} {
		t.Run("only the refused attester is left out of the vote check, "+tc.name, func(t *testing.T) {
			env := newCommitteeRunnerEnv(t, []int{1, 2}, &committeeDutyGuardStub{}, &doppelgangerStub{})
			env.runner.NetworkConfig = tc.netCfg
			env.refuseAttestations(1)
			duty := ssvtestingutils.TestingCommitteeDuty([]int{1, 2}, nil, spec.DataVersionElectra)

			require.NoError(t, env.runner.StartNewDuty(t.Context(), env.logger, duty, env.sampleKey.Threshold))
			vote := env.runner.State.RunningInstance.StartValue
			require.NoError(t, env.runner.ValCheck.CheckValue(vote))

			env.refuseAttestations(2)
			require.ErrorIs(t, env.runner.ValCheck.CheckValue(vote), errSlashingRefusal)
		})
	}
}

// slashingRefusalStub is a signer whose slashing protection refuses to attest with the refused share keys.
type slashingRefusalStub struct {
	ekm.BeaconSigner
	refused map[phase0.BLSPubKey]bool
}

var errSlashingRefusal = errors.New("slashable attestation, not signing")

func (s slashingRefusalStub) IsAttestationSlashable(pubKey phase0.BLSPubKey, attData *phase0.AttestationData) error {
	if s.refused[pubKey] {
		return errSlashingRefusal
	}
	return s.BeaconSigner.IsAttestationSlashable(pubKey, attData)
}

func (s slashingRefusalStub) SignBeaconObject(
	ctx context.Context,
	obj spectypes.HashRoot,
	domain phase0.Domain,
	pubKey phase0.BLSPubKey,
	slot phase0.Slot,
	signatureDomain phase0.DomainType,
) (spectypes.Signature, phase0.Root, error) {
	if signatureDomain == spectypes.DomainAttester && s.refused[pubKey] {
		return nil, phase0.Root{}, errSlashingRefusal
	}
	return s.BeaconSigner.SignBeaconObject(ctx, obj, domain, pubKey, slot, signatureDomain)
}

// refuseAttestations makes slashing protection refuse the attestations of the given validators, also in a duty that has
// already started if it is called again.
func (e *committeeRunnerEnv) refuseAttestations(validatorIndices ...phase0.ValidatorIndex) {
	stub, ok := e.runner.signer.(slashingRefusalStub)
	if !ok {
		stub = slashingRefusalStub{BeaconSigner: e.runner.signer, refused: make(map[phase0.BLSPubKey]bool)}
		e.runner.signer = stub
	}
	for _, index := range validatorIndices {
		stub.refused[phase0.BLSPubKey(e.runner.Share[index].SharePubKey)] = true
	}
}
