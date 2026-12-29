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
	// qbftMsgFieldsSize is the sum of the field sizes, without SSZ offsets, of a consensus message without its
	// justifications (Round and DataRound each take roundSize). SSZ adds a 4-byte offset for each variable-size field
	// and each variable-size list element, so this size and the three below are smaller than their messages'
	// encodings.
	qbftMsgFieldsSize = qbftMsgTypeSize + heightSize + roundSize + identifierSize + rootSize + roundSize
	// maxNoJustificationSize is the sum of the field sizes, without SSZ offsets, of a signed consensus message with
	// no justifications (a prepare).
	maxNoJustificationSize = maxSignaturesSize + maxOperatorIDSize + msgTypeSize + identifierSize + qbftMsgFieldsSize
	// max1JustificationSize is the sum of the field sizes, without SSZ offsets, of a signed consensus message
	// justified by one such message per signer (a prepared round change).
	max1JustificationSize = maxNoJustificationSize + maxSignatures*maxNoJustificationSize
	// maxConsensusMsgSize is the sum of the field sizes, without SSZ offsets, of the largest consensus message: a
	// proposal justified by a prepared round change and a prepare per signer. maxEncodedConsensusMsgSize's encoding
	// overhead covers the offsets (TestSizeCapsCoverSpecWorstCase).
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

// Consensus values (SignedSSVMessage.FullData). Message validation does not decode them, and from Gloas on decoding
// would not bound a block or an aggregate anyway: their lists and aggregation bits are progressive (EIP-7916,
// EIP-7688). So validation holds each role's FullData to the role's largest value at any fork (maxFullDataSizeFor),
// within FullData's own ssz-max. const_test.go builds the largest values and pins these sizes.
const (
	// maxFullDataSize is SignedSSVMessage.FullData's ssz-max.
	maxFullDataSize = 8388836

	// proposerConsensusDataOverhead is a ProposerConsensusData's encoding besides DataSSZ, at its largest duty
	// (13 sync committee indices).
	proposerConsensusDataOverhead = 228

	// maxCommitteeValueSize is the committee's value: a BeaconVote, 120 bytes from Gloas on and 112 before.
	maxCommitteeValueSize = 120

	// maxProposerValueSize keeps FullData's cap, which ssv-spec sized for a pre-Gloas block and its execution
	// payload. A Gloas block carries a bid instead: the largest Gloas proposal (every list of the block at its limit,
	// every attestation and attester slashing at the beacon chain's largest) encodes in
	// maxGloasProposalDataSizeWithoutDepositRequests bytes, plus gloasDepositRequestSize per deposit request of the
	// parent payload. Gloas sets no limit on those (gas does) and the proposer does not choose them: the cap fits
	// ~30,900 of them, and a tighter one would let anyone who floods a payload with deposits make the next
	// proposer's cluster miss its slot.
	maxProposerValueSize                           = maxFullDataSize
	maxGloasProposalDataSizeWithoutDepositRequests = 2454408
	gloasDepositRequestSize                        = 192

	// maxAggregatorCommitteeValueSize keeps FullData's cap, which is below the value's own ssz-max.
	maxAggregatorCommitteeValueSize = maxFullDataSize

	// maxAggregatedAttestationSize is ssv-spec's bound on an aggregate (AggregatedAttestations' ssz-max): well above
	// the beacon chain's largest (16621 bytes), as a Gloas aggregate's aggregation bits are a progressive bitlist.
	maxAggregatedAttestationSize = 131308

	// maxAggregatorValueSize is the legacy aggregator's value: a ProposerConsensusData holding an AggregateAndProof
	// (aggregator index, aggregate offset and selection proof, then the aggregate). Before Gloas the aggregate's type
	// bounds it far lower; from Gloas on neither its type nor the value check does, so it gets ssv-spec's bound.
	maxAggregatorValueSize = proposerConsensusDataOverhead + validatorIndexSize + 4 + 96 + maxAggregatedAttestationSize

	// maxSyncCommitteeContributions is the most contributions the legacy sync committee contribution's value holds.
	maxSyncCommitteeContributions = 13

	// maxSyncCommitteeContributionValueSize is the legacy sync committee contribution's value: a
	// ProposerConsensusData holding its contributions, each an offset, a selection proof and a
	// SyncCommitteeContribution.
	maxSyncCommitteeContributionValueSize = proposerConsensusDataOverhead + maxSyncCommitteeContributions*(4+96+160)
)

const (
	maxPayloadDataSize = max(maxEncodedConsensusMsgSize, maxEncodedPartialSignatureSize)
	maxSignedMsgSize   = maxSignaturesSize + maxOperatorIDSize + msgTypeSize + identifierSize + maxPayloadDataSize + maxFullDataSize
)

// MaxEncodedMsgSize defines max pubsub message size
const MaxEncodedMsgSize = maxSignedMsgSize + maxSignedMsgSize/encodingOverheadDivisor + 4
