package gloas

import (
	"testing"

	"github.com/attestantio/go-eth2-client/spec/deneb"
	"github.com/attestantio/go-eth2-client/spec/electra"
	eth2gloas "github.com/attestantio/go-eth2-client/spec/gloas"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/stretchr/testify/require"

	specgloas "github.com/ssvlabs/ssv-spec/types/gloas"
)

// The node's wrapper is byte-identical on the wire to ssv-spec's GloasProposalData, in both directions,
// with the same root — the cluster decides on it, so every implementation must decode the same bytes.
func TestGloasProposalDataMatchesSpecWire(t *testing.T) {
	node := &GloasProposalData{Block: TestingBeaconBlock(8), PayloadRoot: phase0.Root{0x50, 0x51, 0x52}}
	nodeBytes, err := node.Encode()
	require.NoError(t, err)

	spec := &specgloas.GloasProposalData{}
	require.NoError(t, spec.UnmarshalSSZ(nodeBytes))
	require.Equal(t, node.PayloadRoot, spec.PayloadRoot)
	require.Equal(t, node.Block.Slot, spec.Block.Slot)
	specBytes, err := spec.MarshalSSZ()
	require.NoError(t, err)
	require.Equal(t, nodeBytes, specBytes)

	nodeRoot, err := node.HashTreeRoot()
	require.NoError(t, err)
	specRoot, err := spec.HashTreeRoot()
	require.NoError(t, err)
	require.Equal(t, specRoot, nodeRoot)

	decoded, err := DecodeGloasProposalData(specBytes)
	require.NoError(t, err)
	require.Equal(t, node.PayloadRoot, decoded.PayloadRoot)
	require.True(t, decoded.SelfBuild())
}

func TestDecodeGloasProposalDataRejectsGarbage(t *testing.T) {
	_, err := DecodeGloasProposalData([]byte("garbage"))
	require.Error(t, err)
}

// ValidateListLimits holds the block body's lists, the parent's execution requests and the bid's blob
// commitments to their Gloas limits. ssv-spec's value-check vectors pin each limit.
func TestGloasProposalDataValidateListLimits(t *testing.T) {
	require.NoError(t, (&GloasProposalData{Block: TestingBeaconBlock(8)}).ValidateListLimits())

	exits := TestingBeaconBlock(8)
	exits.Body.VoluntaryExits = make([]*phase0.SignedVoluntaryExit, specgloas.MaxVoluntaryExits+1)
	require.ErrorContains(t, (&GloasProposalData{Block: exits}).ValidateListLimits(), "17 voluntary exits")

	withdrawals := TestingBeaconBlock(8)
	withdrawals.Body.ParentExecutionRequests.Withdrawals = make([]*electra.WithdrawalRequest, specgloas.MaxWithdrawalRequestsPerPayload+1)
	require.ErrorContains(t, (&GloasProposalData{Block: withdrawals}).ValidateListLimits(), "17 withdrawal requests")

	commitments := TestingBeaconBlock(8)
	commitments.Body.SignedExecutionPayloadBid.Message.BlobKZGCommitments = make([]deneb.KZGCommitment, specgloas.MaxBlobCommitmentsPerBlock+1)
	require.ErrorContains(t, (&GloasProposalData{Block: commitments}).ValidateListLimits(), "4097 blob KZG commitments")

	require.Error(t, (&GloasProposalData{Block: &BeaconBlock{}}).ValidateListLimits())
}

// ValidateListLimits holds each attestation of an attester slashing to the Gloas limit on attesting indices. The
// pinned ssv-spec has no vector for it, so this pins the limit, on both sides, for either attestation.
func TestGloasProposalDataValidateListLimitsAttestingIndices(t *testing.T) {
	const limit = 131072 // MAX_VALIDATORS_PER_COMMITTEE * MAX_COMMITTEES_PER_SLOT
	withSlashing := func(slashing *eth2gloas.AttesterSlashing) *GloasProposalData {
		block := TestingBeaconBlock(8)
		block.Body.AttesterSlashings = []*eth2gloas.AttesterSlashing{slashing}
		return &GloasProposalData{Block: block}
	}
	attestation := func(attestingIndices int) *eth2gloas.IndexedAttestation {
		return &eth2gloas.IndexedAttestation{AttestingIndices: make([]uint64, attestingIndices)}
	}

	atLimit := &eth2gloas.AttesterSlashing{Attestation1: attestation(limit), Attestation2: attestation(limit)}
	require.NoError(t, withSlashing(atLimit).ValidateListLimits())

	firstOver := &eth2gloas.AttesterSlashing{Attestation1: attestation(limit + 1), Attestation2: attestation(0)}
	require.ErrorContains(t, withSlashing(firstOver).ValidateListLimits(), "131073 attesting indices")

	secondOver := &eth2gloas.AttesterSlashing{Attestation1: attestation(0), Attestation2: attestation(limit + 1)}
	require.ErrorContains(t, withSlashing(secondOver).ValidateListLimits(), "131073 attesting indices")

	// A nil slashing or attestation has no indices.
	require.NoError(t, withSlashing(nil).ValidateListLimits())
	require.NoError(t, withSlashing(&eth2gloas.AttesterSlashing{}).ValidateListLimits())
}

func TestGloasProposalDataSelfBuild(t *testing.T) {
	require.True(t, (&GloasProposalData{Block: TestingBeaconBlock(8)}).SelfBuild())
	external := TestingBeaconBlock(8)
	external.Body.SignedExecutionPayloadBid.Message.BuilderIndex = 3
	require.False(t, (&GloasProposalData{Block: external}).SelfBuild())
}

// The envelope derived from the decided value alone is exactly the blinded form of the builder operator's
// full envelope — same fields, same root — so the threshold signature over the derived root is valid for
// the reveal (SIP #94 §6).
func TestDeriveBlindedEnvelopeMatchesBuiltEnvelope(t *testing.T) {
	block := TestingBeaconBlock(8)
	blockRoot, err := block.HashTreeRoot()
	require.NoError(t, err)
	full := &ExecutionPayloadEnvelope{
		Payload:               sampleExecutionPayload(),
		ExecutionRequests:     &ExecutionRequests{}, // the requests the block's bid commits to
		BuilderIndex:          BuilderIndexSelfBuild,
		BeaconBlockRoot:       blockRoot,
		ParentBeaconBlockRoot: block.ParentRoot,
	}
	payloadRoot, err := full.Payload.HashTreeRoot()
	require.NoError(t, err)

	derived, err := (&GloasProposalData{Block: block, PayloadRoot: payloadRoot}).DeriveBlindedEnvelope()
	require.NoError(t, err)
	blinded, err := Blinded(full)
	require.NoError(t, err)
	require.Equal(t, blinded, derived)

	derivedRoot, err := derived.HashTreeRoot()
	require.NoError(t, err)
	fullRoot, err := full.HashTreeRoot()
	require.NoError(t, err)
	require.Equal(t, fullRoot, derivedRoot)
}
