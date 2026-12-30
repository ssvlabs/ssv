package types

import (
	"crypto/sha256"
	"encoding/binary"
	"slices"
	"sync/atomic"
	"time"

	eth2apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	spectypes "github.com/ssvlabs/ssv-spec/types"

	"github.com/ssvlabs/ssv/network/commons"
	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/protocol/v2/blockchain/beacon"
)

const (
	MaxPossibleShareSize = 1326
	MaxAllowedShareSize  = MaxPossibleShareSize * 8 // Leaving some room for protocol updates and calculation mistakes.
)

// SSVShare is a spectypes.Share with extra data that fully describes SSV validator share.
//
// Never change a stored share, because others may be reading it. The storage's methods store a changed copy instead.
//
// WARNING: Do NOT use FeeRecipientAddress from spectypes.Share - it's deprecated.
// Fee recipients are stored separately because SSVShare is accessed concurrently by multiple
// goroutines (network handlers, duty runners, API handlers, etc). Updating FeeRecipientAddress
// here would cause torn reads - corrupted addresses when one goroutine reads while another writes.
//
// Always use ValidatorStore.GetFeeRecipient() which provides proper synchronization.
type SSVShare struct {
	spectypes.Share

	// Status is validator (this share belongs to) state.
	Status eth2apiv1.ValidatorState
	// ActivationEpoch is validator (this share belongs to) epoch it activates at.
	ActivationEpoch phase0.Epoch
	// ExitEpoch is the epoch at which the validator (that this share belongs to) exited.
	ExitEpoch phase0.Epoch
	// OwnerAddress is validator (this share belongs to) owner address.
	OwnerAddress common.Address
	// Liquidated is validator (this share belongs to) liquidation status (true or false).
	Liquidated bool

	// BeaconMetadataLastUpdated is used to keep track of share last update time. Note, we don't
	// store this field in DB - it just serves as a helper-indicator for when we might want
	// to update SSVShare metadata we fetch from Beacon node so it doesn't get super stale.
	// The storage changes this field of a stored share in place, while holding its lock. So only read it in a
	// callback of Range or List.
	BeaconMetadataLastUpdated time.Time

	// committeeID is a cached value for committee ID so we don't recompute it every time.
	committeeID atomic.Pointer[spectypes.CommitteeID]
	// booleCommitteeSubnet is a cached value for committee subnet (post-Boole-fork) so we don't recompute it every time.
	booleCommitteeSubnet atomic.Pointer[uint64]
	// alanCommitteeSubnet is a cached value for committee subnet (Alan fork) so we don't recompute it every time.
	alanCommitteeSubnet atomic.Pointer[uint64]

	// minParticipationEpoch is the first epoch in which the validator can attest and aggregate, set when a
	// registration or reactivation bumps its slashing protection.
	//
	// It isn't stored, so a restart resets it to zero. Slashing protection then still refuses the validator, and
	// the committee runner leaves it out.
	minParticipationEpoch phase0.Epoch
}

// BelongsToOperator checks whether the share belongs to operator.
func (s *SSVShare) BelongsToOperator(operatorID spectypes.OperatorID) bool {
	if operatorID == 0 {
		return false
	}

	return slices.ContainsFunc(s.Committee, func(shareMember *spectypes.ShareMember) bool {
		return shareMember.Signer == operatorID
	})
}

// Copy returns a copy of the share, which can be changed while others read the original. Both have the same slices,
// so the contents of those must not be changed.
func (s *SSVShare) Copy() *SSVShare {
	c := &SSVShare{
		Share:                     s.Share,
		Status:                    s.Status,
		ActivationEpoch:           s.ActivationEpoch,
		ExitEpoch:                 s.ExitEpoch,
		OwnerAddress:              s.OwnerAddress,
		Liquidated:                s.Liquidated,
		BeaconMetadataLastUpdated: s.BeaconMetadataLastUpdated,
	}
	c.committeeID.Store(s.committeeID.Load())
	c.booleCommitteeSubnet.Store(s.booleCommitteeSubnet.Load())
	c.alanCommitteeSubnet.Store(s.alanCommitteeSubnet.Load())
	c.SetMinParticipationEpoch(s.MinParticipationEpoch())
	return c
}

// BeaconMetadata creates and returns a new ValidatorMetadata instance from SSVShare.
func (s *SSVShare) BeaconMetadata() *beacon.ValidatorMetadata {
	return &beacon.ValidatorMetadata{
		Status:          s.Status,
		Index:           s.ValidatorIndex,
		ActivationEpoch: s.ActivationEpoch,
		ExitEpoch:       s.ExitEpoch,
	}
}

// SetBeaconMetadata updates the share's metadata fields and sets the update timestamp.
func (s *SSVShare) SetBeaconMetadata(metadata *beacon.ValidatorMetadata) {
	if metadata == nil {
		return
	}

	s.ValidatorIndex = metadata.Index
	s.Status = metadata.Status
	s.ActivationEpoch = metadata.ActivationEpoch
	s.ExitEpoch = metadata.ExitEpoch
	s.BeaconMetadataLastUpdated = time.Now()
}

// HasBeaconMetadata checks whether SSVShare has been enriched with respective Beacon metadata.
func (s *SSVShare) HasBeaconMetadata() bool {
	return s != nil && s.Status != eth2apiv1.ValidatorStateUnknown
}

// Pending returns true if the validator is pending
func (s *SSVShare) Pending() bool {
	return s.Status.IsPending()
}

// Activated returns true if the validator is not unknown. It might be pending activation or active
func (s *SSVShare) Activated() bool {
	return s.Status.HasActivated() || s.Status.IsActive() || s.Status.IsAttesting()
}

// IsActive returns true if the validator is currently active. Cant be other state
func (s *SSVShare) IsActive() bool {
	return s.Status == eth2apiv1.ValidatorStateActiveOngoing
}

// Exited returns true if the validator is exited
func (s *SSVShare) Exited() bool {
	return s.Status.IsExited() || s.Status.HasExited()
}

// Slashed returns true if the validator is exiting or exited due to slashing
func (s *SSVShare) Slashed() bool {
	return s.Status == eth2apiv1.ValidatorStateExitedSlashed || s.Status == eth2apiv1.ValidatorStateActiveSlashed
}

// IsParticipating returns true if the validator can participate in *any* SSV duty at the given epoch.
// Note: the validator may be eligible only for sync committee, but not to attest and propose. See IsAttesting.
// Requirements: not liquidated and attesting or exited in the current or previous sync committee period.
func (s *SSVShare) IsParticipating(beaconCfg *networkconfig.Beacon, epoch phase0.Epoch) bool {
	return s.isSyncCommitteeEligible(beaconCfg, epoch)
}

// IsAttesting returns true if the validator can participate in *all* SSV duties at the given epoch.
// Requirements: not liquidated and attesting.
func (s *SSVShare) IsAttesting(epoch phase0.Epoch) bool {
	if s.Liquidated || !s.HasBeaconMetadata() {
		return false
	}
	if s.Status.IsAttesting() {
		return true
	}

	return s.Status == eth2apiv1.ValidatorStatePendingQueued && s.ActivationEpoch <= epoch
}

func (s *SSVShare) isSyncCommitteeEligible(beaconCfg *networkconfig.Beacon, epoch phase0.Epoch) bool {
	if s.Liquidated {
		return false
	}
	if s.IsAttesting(epoch) {
		return true
	}

	if s.Status.IsExited() || s.Status == eth2apiv1.ValidatorStateWithdrawalPossible || s.Status == eth2apiv1.ValidatorStateActiveSlashed {
		// if validator exited within Current Period OR Current Period - 1, then it is eligible
		// because Sync committees are assigned EPOCHS_PER_SYNC_COMMITTEE_PERIOD in advance
		if epoch >= s.ExitEpoch && beaconCfg.EstimatedSyncCommitteePeriodAtEpoch(epoch)-beaconCfg.EstimatedSyncCommitteePeriodAtEpoch(s.ExitEpoch) <= 1 {
			return true
		}
	}

	return false
}

func (s *SSVShare) SetMinParticipationEpoch(epoch phase0.Epoch) {
	s.minParticipationEpoch = epoch
}

func (s *SSVShare) MinParticipationEpoch() phase0.Epoch {
	return s.minParticipationEpoch
}

// CommitteeID safely retrieves or computes the CommitteeID.
func (s *SSVShare) CommitteeID() spectypes.CommitteeID {
	// Load the current value of committeeID atomically.
	if ptr := s.committeeID.Load(); ptr != nil {
		return *ptr
	}

	// Compute the CommitteeID since it's not yet set.
	ids := make([]spectypes.OperatorID, len(s.Committee))
	for i, v := range s.Committee {
		ids[i] = v.Signer
	}
	id := ComputeCommitteeID(ids)

	// Create a new pointer and store it atomically.
	s.committeeID.Store(&id)
	return id
}

func (s *SSVShare) OperatorIDs() []spectypes.OperatorID {
	ids := make([]spectypes.OperatorID, len(s.Committee))
	for i, v := range s.Committee {
		ids[i] = v.Signer
	}
	return ids
}

// BooleCommitteeSubnet safely retrieves or computes the committee subnet for the Boole fork.
func (s *SSVShare) BooleCommitteeSubnet() uint64 {
	if ptr := s.booleCommitteeSubnet.Load(); ptr != nil {
		return *ptr
	}

	subnet := commons.BooleCommitteeSubnet(s.OperatorIDs())
	s.booleCommitteeSubnet.Store(&subnet)
	return subnet
}

// AlanCommitteeSubnet safely retrieves or computes the committee subnet for the Alan fork.
func (s *SSVShare) AlanCommitteeSubnet() uint64 {
	if ptr := s.alanCommitteeSubnet.Load(); ptr != nil {
		return *ptr
	}

	subnet := commons.AlanCommitteeSubnet(s.CommitteeID())
	s.alanCommitteeSubnet.Store(&subnet)
	return subnet
}

func (s *SSVShare) HasQuorum(cnt uint64) bool {
	return cnt >= s.Quorum()
}

func (s *SSVShare) Quorum() uint64 {
	q, _ := ComputeQuorumAndPartialQuorum(uint64(len(s.Committee)))
	return q
}

// ComputeClusterIDHash will compute cluster ID hash with given owner address and operator ids
func ComputeClusterIDHash(address common.Address, operatorIds []uint64) []byte {
	slices.Sort(operatorIds)

	// Encode the address and operator IDs in the same way as Solidity's abi.encodePacked
	data := make([]byte, 0, 20+32*len(operatorIds))
	data = append(data, address.Bytes()...) // Address is 20 bytes
	for _, id := range operatorIds {
		idBytes := make([]byte, 32)                  // Each ID should be 32 bytes
		binary.BigEndian.PutUint64(idBytes[24:], id) // PutUint64 fills the last 8 bytes; rest are 0
		data = append(data, idBytes...)
	}

	// Hash the data using keccak256
	hash := crypto.Keccak256(data)
	return hash
}

func ComputeQuorumAndPartialQuorum(committeeSize uint64) (quorum uint64, partialQuorum uint64) {
	f := ComputeF(committeeSize)
	return f*2 + 1, f + 1
}

func ComputeF(committeeSize uint64) uint64 {
	return (committeeSize - 1) / 3
}

// maxFaultyOperators is the largest f a committee may tolerate.
const maxFaultyOperators = 4

// MaxCommitteeSize is the largest valid committee, hence the most signers a message can carry.
const MaxCommitteeSize = 3*maxFaultyOperators + 1

func ValidCommitteeSize(committeeSize uint64) bool {
	f := ComputeF(committeeSize)
	return (committeeSize-1)%3 == 0 && f >= 1 && f <= maxFaultyOperators
}

// Return a 32 bytes ID for the committee of operators
func ComputeCommitteeID(committee []spectypes.OperatorID) spectypes.CommitteeID {
	// sort
	slices.Sort(committee)
	// Convert to bytes
	bytes := make([]byte, len(committee)*4)
	for i, v := range committee {
		binary.LittleEndian.PutUint32(bytes[i*4:], uint32(v)) // #nosec G115
	}
	// Hash
	return sha256.Sum256(bytes)
}
