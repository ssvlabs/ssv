package validation

import (
	"time"

	"github.com/ssvlabs/ssv/networkconfig"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

// To add some encoding overhead for ssz, we use (N + N/encodingOverheadDivisor + 4) for a structure with expected size N

const (
	// lateMessageMargin is the duration past a message's TTL in which it is still considered valid.
	lateMessageMargin = time.Second * 3
	// clockErrorTolerance is the maximum amount of clock error we expect to see between nodes.
	clockErrorTolerance     = time.Millisecond * 50
	allowedRoundsInPast     = 2
	allowedRoundsInFuture   = 1
	LateSlotAllowance       = 2
	rsaSignatureSize        = 256
	operatorIDSize          = 8 // uint64
	slotSize                = 8 // uint64
	validatorIndexSize      = 8 // uint64
	identifierSize          = 56
	rootSize                = 32
	maxSignatures           = ssvtypes.MaxCommitteeSize
	encodingOverheadDivisor = 20 // Divisor for message size to get encoding overhead, e.g. 10 for 10%, 20 for 5%. Done this way to keep const int.
)

// earlyMessageMargin is how far before its slot a message may arrive, on top of clockErrorTolerance —
// the early-side counterpart of lateMessageMargin. Accepting early costs nothing: the duty queues hold
// the message until the local duty for that slot starts, and a runner still on the previous slot hands
// it back as retryable. Dropping early is fatal for the duties that open with a single-shot
// pre-consensus round — proposer RANDAO, selection proofs, registration, exit — since a dropped partial
// is never re-sent: a transient clock error just past clockErrorTolerance on the sender's slot tick
// would cost the whole duty, for the proposer the block (issue #3026). For the monotonic-slot roles
// (monotonicSlotRole) the margin has one side effect: a signer's message for slot N+1 accepted this early
// advances its slot, so its remaining slot-N messages are dropped as already advanced
// (ErrSlotAlreadyAdvanced) that much sooner — a straggler behind the signer's own later message, which
// sequential sending rules out barring network reordering.
const earlyMessageMargin = time.Second

// proposerPreferencesEarlyEpochs is the proposer-lookahead span in epochs — the current epoch plus
// MIN_SEED_LOOKAHEAD — that preferences are broadcast across: a preference for a slot in epoch E is
// expected from the start of epoch E-MIN_SEED_LOOKAHEAD on. It bounds how early such a message may arrive
// (messageEarliness), how far ahead any message's slot may be (furthestAcceptableSlot) and how much
// per-signer state the role retains (storedSlotCount, storedEpochCount).
const proposerPreferencesEarlyEpochs = 1 + networkconfig.MinSeedLookahead

// maxProposerPreferencesDistinctRoots bounds the distinct ProposerPreferences signing roots one
// (slot, signer) may contribute (SIP #94 §5): unlike other pre-consensus messages (capped at 1), a
// proposer re-emits under a new root when the slot's dependent_root changes. Derivation at the
// shared constant.
const maxProposerPreferencesDistinctRoots = gloas.MaxProposerPreferencesDistinctRoots

// maxRequestAuthDistinctRoots bounds the distinct BuilderRequestAuth signing roots one (slot, signer)
// may contribute (SIP #94 §7): at most one per configured direct-builder entry. Derivation at the shared
// constant.
const maxRequestAuthDistinctRoots = gloas.MaxRequestAuthDistinctRoots

// maxRequestAuthEntries bounds the entries of one RequestAuthPartialSig packet. Derivation at the shared
// constant.
const maxRequestAuthEntries = gloas.MaxRequestAuthEntries

const (
	msgTypeSize       = 8 // uint64
	maxSignaturesSize = maxSignatures * rsaSignatureSize
	maxOperatorIDSize = maxSignatures * operatorIDSize
)

const (
	qbftMsgTypeSize = 8 // uint64
	heightSize      = 8 // uint64
	roundSize       = 8 // uint64
	// qbftMsgFieldsSize is a consensus message without its justifications (Round and DataRound each take roundSize).
	qbftMsgFieldsSize = qbftMsgTypeSize + heightSize + roundSize + identifierSize + rootSize + roundSize
	// maxNoJustificationSize is a signed consensus message with no justifications (a prepare).
	maxNoJustificationSize = maxSignaturesSize + maxOperatorIDSize + msgTypeSize + identifierSize + qbftMsgFieldsSize
	// max1JustificationSize is a signed consensus message justified by one such message per signer (a prepared
	// round change).
	max1JustificationSize = maxNoJustificationSize + maxSignatures*maxNoJustificationSize
	// maxConsensusMsgSize is the largest consensus message: a proposal justified by a prepared round change and a
	// prepare per signer.
	maxConsensusMsgSize        = qbftMsgFieldsSize + maxSignatures*(maxNoJustificationSize+max1JustificationSize)
	maxEncodedConsensusMsgSize = maxConsensusMsgSize + maxConsensusMsgSize/encodingOverheadDivisor + 4
)

const (
	partialSignatureSize    = 96
	partialSignatureMsgSize = partialSignatureSize + rootSize + operatorIDSize + validatorIndexSize
	// maxPartialSignatureMessages is the post-fork worst case (boole RoleAggregatorCommittee). The
	// count derives from the inner ssv-spec types/spectest/tests/maxmsgsize.MaxSizePartialSignatureMessages;
	// the drift guard in const_test.go checks the full envelope, MaxSizeSSVMessageFromPartialSignatureMessages.
	maxPartialSignatureMessages    = 5048
	partialSigMsgTypeSize          = 8 // uint64
	maxPartialSignatureMsgsSize    = partialSigMsgTypeSize + slotSize + maxPartialSignatureMessages*partialSignatureMsgSize
	maxEncodedPartialSignatureSize = maxPartialSignatureMsgsSize + maxPartialSignatureMsgsSize/encodingOverheadDivisor + 4
)

// Consensus values (SignedSSVMessage.FullData). Before Gloas, FullData's ssz-max is their only bound: message
// validation does not decode them. From Gloas on, a block's lists and an attestation's aggregation bits are
// progressive (EIP-7916, EIP-7688), so decoding would not bound them either, and each role's FullData is held to the
// role's largest value (maxFullDataSizeAt). const_test.go builds each largest value and pins these sizes.
const (
	// maxFullDataSize is SignedSSVMessage.FullData's ssz-max.
	maxFullDataSize = 8388836

	// proposerConsensusDataOverhead is a ProposerConsensusData's encoding besides DataSSZ, at its largest duty
	// (13 sync committee indices).
	proposerConsensusDataOverhead = 228

	// gloasCommitteeValueSize is the committee's Gloas value: a fixed-size BeaconVote.
	gloasCommitteeValueSize = 120

	// maxGloasProposerValueSize keeps FullData's cap. The largest Gloas proposal (every list of the block at its
	// limit, every attestation and attester slashing at the beacon chain's largest) encodes in
	// maxGloasProposalDataSizeWithoutDepositRequests bytes, plus gloasDepositRequestSize per deposit request of the
	// parent payload: Gloas sets no limit on those (gas does), and the proposer does not choose them. The cap fits
	// ~30,900 of them; a tighter one would let anyone who floods a payload with deposits make the next proposer's
	// cluster miss its slot.
	maxGloasProposerValueSize                      = maxFullDataSize
	maxGloasProposalDataSizeWithoutDepositRequests = 2454408
	gloasDepositRequestSize                        = 192

	// maxGloasAggregatorCommitteeValueSize keeps FullData's cap, which is below the value's own ssz-max.
	maxGloasAggregatorCommitteeValueSize = maxFullDataSize

	// maxAggregatedAttestationSize is ssv-spec's bound on an aggregate (AggregatedAttestations' ssz-max): well above
	// the beacon chain's largest (16621 bytes), as a Gloas aggregate's aggregation bits are a progressive bitlist.
	maxAggregatedAttestationSize = 131308

	// maxGloasAggregatorValueSize is the legacy aggregator's Gloas value: a ProposerConsensusData holding a Gloas
	// AggregateAndProof (aggregator index, aggregate offset and selection proof, then the aggregate). Neither the
	// aggregate's type nor the value check bounds the aggregate, so it gets ssv-spec's bound.
	maxGloasAggregatorValueSize = proposerConsensusDataOverhead + 8 + 4 + 96 + maxAggregatedAttestationSize

	// maxSyncCommitteeContributionValueSize is the legacy sync committee contribution's value: a
	// ProposerConsensusData holding up to 13 contributions (offset, selection proof, SyncCommitteeContribution).
	maxSyncCommitteeContributionValueSize = proposerConsensusDataOverhead + 13*(4+96+160)
)

const (
	maxPayloadDataSize = max(maxEncodedConsensusMsgSize, maxEncodedPartialSignatureSize)
	maxSignedMsgSize   = maxSignaturesSize + maxOperatorIDSize + msgTypeSize + identifierSize + maxPayloadDataSize + maxFullDataSize
)

// MaxEncodedMsgSize defines max pubsub message size
const MaxEncodedMsgSize = maxSignedMsgSize + maxSignedMsgSize/encodingOverheadDivisor + 4
