package validation

import (
	"testing"

	bitfield "github.com/OffchainLabs/go-bitfield"
	"github.com/attestantio/go-eth2-client/spec/altair"
	"github.com/attestantio/go-eth2-client/spec/capella"
	"github.com/attestantio/go-eth2-client/spec/deneb"
	"github.com/attestantio/go-eth2-client/spec/electra"
	eth2gloas "github.com/attestantio/go-eth2-client/spec/gloas"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	specgloas "github.com/ssvlabs/ssv-spec/types/gloas"
	"github.com/ssvlabs/ssv-spec/types/spectest/tests/maxmsgsize"
	"github.com/stretchr/testify/require"

	"github.com/ssvlabs/ssv/networkconfig"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

// TestSizeCapsCoverSpecWorstCase guards against our hand-computed size caps
// drifting below the pinned ssv-spec's worst-case message sizes. If this
// fails after a spec bump, re-derive the corresponding const.go values.
func TestSizeCapsCoverSpecWorstCase(t *testing.T) {
	// The partial-signature cap is compared against the spec's full-SSVMessage-envelope
	// constant, which is over-conservative: the cap applies to SSVMessage.Data, the inner
	// encoding.
	require.GreaterOrEqual(t, maxEncodedPartialSignatureSize, maxmsgsize.MaxSizeSSVMessageFromPartialSignatureMessages)
	require.GreaterOrEqual(t, maxEncodedConsensusMsgSize, maxmsgsize.MaxSizeSSVMessageFromQBFTMessage)
	require.GreaterOrEqual(t, MaxEncodedMsgSize, maxmsgsize.MaxSizeSignedSSVMessageFromQBFTWith2Justification)
}

// TestConsensusValueSizes pins const.go's consensus-value sizes by building each role's largest value at a Gloas
// slot, and decodes the capped roles' values as their value checks do. If this fails after a spec or go-eth2-client
// bump, re-derive the corresponding const.go values.
func TestConsensusValueSizes(t *testing.T) {
	t.Run("ssv-spec sizes", func(t *testing.T) {
		require.Equal(t, maxmsgsize.MaxSizeFullConsensusData, maxFullDataSize)
		require.Equal(t, maxmsgsize.MaxSizeFullConsensusData-maxmsgsize.MaxSizeDataSSZ, proposerConsensusDataOverhead)
		require.Equal(t, maxmsgsize.MaxSizeAggregatedAttestation, maxAggregatedAttestationSize)
		require.Equal(t, maxmsgsize.MaxSizeBeaconVote, gloasCommitteeValueSize)
	})

	t.Run("committee", func(t *testing.T) {
		encoded, err := (&gloas.GloasBeaconVote{Source: &phase0.Checkpoint{}, Target: &phase0.Checkpoint{}}).Encode()
		require.NoError(t, err)
		require.Len(t, encoded, gloasCommitteeValueSize)
	})

	t.Run("proposer", func(t *testing.T) {
		proposal := func(depositRequests int) []byte {
			p := largestGloasProposal(depositRequests)
			require.NoError(t, p.ValidateListLimits())
			encoded, err := p.Encode()
			require.NoError(t, err)
			return encoded
		}
		require.Len(t, proposal(0), maxGloasProposalDataSizeWithoutDepositRequests)
		require.Len(t, proposal(1), maxGloasProposalDataSizeWithoutDepositRequests+gloasDepositRequestSize)

		// The deposit requests the cap leaves room for: the ~30,900 const.go cites. One more puts the value past
		// the cap.
		const room = (maxGloasProposerValueSize - proposerConsensusDataOverhead - maxGloasProposalDataSizeWithoutDepositRequests) / gloasDepositRequestSize
		require.Equal(t, 30907, room)
		require.LessOrEqual(t, len(largestProposerConsensusData(t, spectypes.BNRoleProposer, proposal(room))), maxGloasProposerValueSize)
		require.Greater(t, proposerConsensusDataOverhead+len(proposal(room+1)), maxGloasProposerValueSize)
	})

	t.Run("aggregator committee", func(t *testing.T) {
		// FullData's cap is the value's bound: its own ssz-max is above it.
		require.Greater(t, maxmsgsize.MaxSizeAggregatorCommitteeConsensusData, maxGloasAggregatorCommitteeValueSize)
	})

	t.Run("legacy aggregator", func(t *testing.T) {
		// An aggregate at ssv-spec's bound: its aggregation bits take all but the attestation's 236 fixed bytes.
		aggregate := largestGloasAggregate()
		aggregate.AggregationBits = bitfield.NewBitlist(8*(maxAggregatedAttestationSize-236) - 1)
		encodedAggregate, err := aggregate.MarshalSSZ()
		require.NoError(t, err)
		require.Len(t, encodedAggregate, maxAggregatedAttestationSize)

		aggregateAndProof, err := (&eth2gloas.AggregateAndProof{Aggregate: aggregate}).MarshalSSZ()
		require.NoError(t, err)
		value := largestProposerConsensusData(t, spectypes.BNRoleAggregator, aggregateAndProof)
		require.Len(t, value, maxGloasAggregatorValueSize)

		cd := &spectypes.ProposerConsensusData{}
		require.NoError(t, cd.Decode(value))
		_, _, err = ssvtypes.GetAggregateAndProof(cd)
		require.NoError(t, err)
	})

	t.Run("legacy sync committee contribution", func(t *testing.T) {
		contributions := func(n int) *spectypes.Contributions {
			c := spectypes.Contributions(filled(n, func() *spectypes.Contribution {
				return &spectypes.Contribution{Contribution: altair.SyncCommitteeContribution{AggregationBits: bitfield.NewBitvector128()}}
			}))
			return &c
		}
		dataSSZ, err := contributions(13).MarshalSSZ()
		require.NoError(t, err)
		value := largestProposerConsensusData(t, spectypes.BNRoleSyncCommitteeContribution, dataSSZ)
		require.Len(t, value, maxSyncCommitteeContributionValueSize)

		cd := &spectypes.ProposerConsensusData{}
		require.NoError(t, cd.Decode(value))
		_, err = ssvtypes.GetSyncCommitteeContributions(cd)
		require.NoError(t, err)

		// 13 is the most the type holds.
		_, err = contributions(14).MarshalSSZ()
		require.Error(t, err)
	})
}

// maxBeaconChainAttesters is the most validators an attestation covers on the beacon chain, and the most indices
// Gloas accepts in an indexed attestation (is_valid_indexed_attestation): MAX_VALIDATORS_PER_COMMITTEE *
// MAX_COMMITTEES_PER_SLOT.
const maxBeaconChainAttesters = 2048 * 64

// filled returns n values, each made by newValue.
func filled[T any](n int, newValue func() T) []T {
	values := make([]T, n)
	for i := range values {
		values[i] = newValue()
	}
	return values
}

func emptyAttestationData() *phase0.AttestationData {
	return &phase0.AttestationData{Source: &phase0.Checkpoint{}, Target: &phase0.Checkpoint{}}
}

// largestGloasAggregate is the largest aggregate the beacon chain produces: an aggregation bit for each validator
// of each committee of a slot.
func largestGloasAggregate() *eth2gloas.Attestation {
	return &eth2gloas.Attestation{
		AggregationBits: bitfield.NewBitlist(maxBeaconChainAttesters),
		Data:            emptyAttestationData(),
		CommitteeBits:   bitfield.NewBitvector64(),
	}
}

// largestGloasProposal is the largest Gloas proposal the beacon chain produces with the given number of deposit
// requests in the parent payload: each of the block's lists at its limit, each attestation the largest aggregate,
// and the attester slashing's attestations at the most indices Gloas accepts.
func largestGloasProposal(depositRequests int) *gloas.GloasProposalData {
	header := func() *phase0.SignedBeaconBlockHeader {
		return &phase0.SignedBeaconBlockHeader{Message: &phase0.BeaconBlockHeader{}}
	}
	indexedAttestation := func() *eth2gloas.IndexedAttestation {
		return &eth2gloas.IndexedAttestation{AttestingIndices: make([]uint64, maxBeaconChainAttesters), Data: emptyAttestationData()}
	}
	body := &eth2gloas.BeaconBlockBody{
		ETH1Data: &phase0.ETH1Data{BlockHash: make([]byte, 32)},
		ProposerSlashings: filled(specgloas.MaxProposerSlashings, func() *phase0.ProposerSlashing {
			return &phase0.ProposerSlashing{SignedHeader1: header(), SignedHeader2: header()}
		}),
		AttesterSlashings: filled(specgloas.MaxAttesterSlashings, func() *eth2gloas.AttesterSlashing {
			return &eth2gloas.AttesterSlashing{Attestation1: indexedAttestation(), Attestation2: indexedAttestation()}
		}),
		Attestations: filled(specgloas.MaxAttestations, largestGloasAggregate),
		VoluntaryExits: filled(specgloas.MaxVoluntaryExits, func() *phase0.SignedVoluntaryExit {
			return &phase0.SignedVoluntaryExit{Message: &phase0.VoluntaryExit{}}
		}),
		SyncAggregate: &altair.SyncAggregate{SyncCommitteeBits: bitfield.NewBitvector512()},
		BLSToExecutionChanges: filled(specgloas.MaxBLSToExecutionChanges, func() *capella.SignedBLSToExecutionChange {
			return &capella.SignedBLSToExecutionChange{Message: &capella.BLSToExecutionChange{}}
		}),
		SignedExecutionPayloadBid: &eth2gloas.SignedExecutionPayloadBid{Message: &eth2gloas.ExecutionPayloadBid{
			BlobKZGCommitments: make([]deneb.KZGCommitment, specgloas.MaxBlobCommitmentsPerBlock),
		}},
		PayloadAttestations: filled(specgloas.MaxPayloadAttestations, func() *eth2gloas.PayloadAttestation {
			return &eth2gloas.PayloadAttestation{AggregationBits: bitfield.NewBitvector512(), Data: &eth2gloas.PayloadAttestationData{}}
		}),
		ParentExecutionRequests: &eth2gloas.ExecutionRequests{
			Deposits: filled(depositRequests, func() *electra.DepositRequest {
				return &electra.DepositRequest{WithdrawalCredentials: make([]byte, 32)}
			}),
			Withdrawals: filled(specgloas.MaxWithdrawalRequestsPerPayload, func() *electra.WithdrawalRequest {
				return &electra.WithdrawalRequest{}
			}),
			Consolidations: filled(specgloas.MaxConsolidationRequestsPerPayload, func() *electra.ConsolidationRequest {
				return &electra.ConsolidationRequest{}
			}),
			BuilderDeposits: filled(specgloas.MaxBuilderDepositRequestsPerPayload, func() *eth2gloas.BuilderDepositRequest {
				return &eth2gloas.BuilderDepositRequest{WithdrawalCredentials: make([]byte, 32)}
			}),
			BuilderExits: filled(specgloas.MaxBuilderExitRequestsPerPayload, func() *eth2gloas.BuilderExitRequest {
				return &eth2gloas.BuilderExitRequest{}
			}),
		},
	}
	return &gloas.GloasProposalData{Block: &gloas.BeaconBlock{Body: body}}
}

// largestProposerConsensusData encodes a Gloas ProposerConsensusData of the given duty role around dataSSZ, with
// its duty at the largest (13 sync committee indices).
func largestProposerConsensusData(t *testing.T, role spectypes.BeaconRole, dataSSZ []byte) []byte {
	cd := &spectypes.ProposerConsensusData{
		Duty:    spectypes.ValidatorDuty{Type: role, ValidatorSyncCommitteeIndices: make([]uint64, 13)},
		Version: networkconfig.DataVersionGloas,
		DataSSZ: dataSSZ,
	}
	encoded, err := cd.Encode()
	require.NoError(t, err)
	return encoded
}
