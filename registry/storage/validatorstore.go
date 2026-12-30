package storage

import (
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/attestantio/go-eth2-client/spec/bellatrix"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/ethereum/go-ethereum/common"

	spectypes "github.com/ssvlabs/ssv-spec/types"

	"github.com/ssvlabs/ssv/network/commons"
	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/protocol/v2/types"
)

//go:generate go tool -modfile=../../tool.mod mockgen -package=mocks -destination=./mocks/validatorstore.go -source=./validatorstore.go

type BaseValidatorStore interface {
	Validator(pubKey []byte) (*types.SSVShare, bool)
	ValidatorIndex(pubKey spectypes.ValidatorPK) (phase0.ValidatorIndex, bool)
	ValidatorPubkey(index phase0.ValidatorIndex) (spectypes.ValidatorPK, bool)
	ValidatorByIndex(index phase0.ValidatorIndex) (*types.SSVShare, bool)
	Validators() []*types.SSVShare
	ParticipatingValidators(epoch phase0.Epoch) []*types.SSVShare
	OperatorValidators(id spectypes.OperatorID) []*types.SSVShare

	Committee(id spectypes.CommitteeID) (*Committee, bool)
	Committees() []*Committee
	ParticipatingCommittees(epoch phase0.Epoch) []*Committee
	OperatorCommittees(id spectypes.OperatorID) []*Committee

	GetFeeRecipient(validatorPK spectypes.ValidatorPK) (bellatrix.ExecutionAddress, error)
}

type ValidatorStore interface {
	BaseValidatorStore

	WithOperatorID(operatorID func() spectypes.OperatorID) SelfValidatorStore
}

type SelfValidatorStore interface {
	BaseValidatorStore

	SelfValidators() []*types.SSVShare
	SelfParticipatingValidators(phase0.Epoch) []*types.SSVShare

	SelfCommittees() []*Committee
	SelfParticipatingCommittees(phase0.Epoch) []*Committee
}

type Committee struct {
	ID        spectypes.CommitteeID
	Operators []spectypes.OperatorID
	Shares    []*types.SSVShare

	// Indices holds one entry per share in Shares, positionally aligned with it — not one
	// entry per *known* validator index. buildCommittee appends share.ValidatorIndex
	// unconditionally, so a share added by a contract event contributes a literal 0 until
	// beacon metadata sync populates its real index. Consumers must not assume every entry
	// is a live index, and must not filter the zeros out: the cardinality is relied upon by
	// the committee duty limit (min(slotsPerEpoch, 2*len)) and by the len()==0 check in
	// message validation, both of which would tighten against legitimate traffic if it shrank.
	Indices []phase0.ValidatorIndex

	// booleCommitteeSubnet is a cached value for committee subnet (post-Boole-fork) so we don't recompute it every time.
	booleCommitteeSubnet atomic.Pointer[uint64]
	// alanCommitteeSubnet is a cached value for committee subnet (Alan fork) so we don't recompute it every time.
	alanCommitteeSubnet atomic.Pointer[uint64]
}

// BooleCommitteeSubnet safely retrieves or computes the committee subnet for the Boole fork.
// Note: for a committee with no Operators this returns the UnknownSubnetId sentinel,
// whereas AlanCommitteeSubnet derives from ID and always returns a real subnet.
func (c *Committee) BooleCommitteeSubnet() uint64 {
	if ptr := c.booleCommitteeSubnet.Load(); ptr != nil {
		return *ptr
	}

	subnet := commons.BooleCommitteeSubnet(c.Operators)
	c.booleCommitteeSubnet.Store(&subnet)
	return subnet
}

// AlanCommitteeSubnet safely retrieves or computes the committee subnet for the Alan fork.
func (c *Committee) AlanCommitteeSubnet() uint64 {
	if ptr := c.alanCommitteeSubnet.Load(); ptr != nil {
		return *ptr
	}

	subnet := commons.AlanCommitteeSubnet(c.ID)
	c.alanCommitteeSubnet.Store(&subnet)
	return subnet
}

// IsParticipating returns whether any validator in the committee should participate in the given epoch.
func (c *Committee) IsParticipating(beaconCfg *networkconfig.Beacon, epoch phase0.Epoch) bool {
	for _, validator := range c.Shares {
		if validator.IsParticipating(beaconCfg, epoch) {
			return true
		}
	}
	return false
}

type sharesAndCommittees struct {
	shares     []*types.SSVShare
	committees []*Committee
}

type validatorStore struct {
	operatorID          func() spectypes.OperatorID
	shares              func() []*types.SSVShare
	byPubKey            func([]byte) (*types.SSVShare, bool)
	feeRecipientByOwner func(common.Address) (bellatrix.ExecutionAddress, error)
	byValidatorIndex    map[phase0.ValidatorIndex]*types.SSVShare
	byCommitteeID       map[spectypes.CommitteeID]*Committee
	byOperatorID        map[spectypes.OperatorID]*sharesAndCommittees

	// pubkeyToIndex is a permanent (no deletion) mapping of validator pubkey -> index
	pubkeyToIndex map[spectypes.ValidatorPK]phase0.ValidatorIndex

	// indexToPubkey is a (no deletion) mapping of validator index -> pubkey
	indexToPubkey map[phase0.ValidatorIndex]spectypes.ValidatorPK

	beaconCfg *networkconfig.Beacon

	mu sync.RWMutex
}

func newValidatorStore(
	shares func() []*types.SSVShare,
	shareByPubKey func([]byte) (*types.SSVShare, bool),
	feeRecipientByOwner func(owner common.Address) (bellatrix.ExecutionAddress, error),
	pubkeyToIndex map[spectypes.ValidatorPK]phase0.ValidatorIndex,
	beaconCfg *networkconfig.Beacon,
) *validatorStore {
	// Build an index -> pubkey mapping by inverting the provided mapping.
	indexToPubkey := make(map[phase0.ValidatorIndex]spectypes.ValidatorPK, len(pubkeyToIndex))
	for pk, idx := range pubkeyToIndex {
		indexToPubkey[idx] = pk
	}

	return &validatorStore{
		shares:              shares,
		byPubKey:            shareByPubKey,
		pubkeyToIndex:       pubkeyToIndex,
		indexToPubkey:       indexToPubkey,
		feeRecipientByOwner: feeRecipientByOwner,
		byValidatorIndex:    make(map[phase0.ValidatorIndex]*types.SSVShare),
		byCommitteeID:       make(map[spectypes.CommitteeID]*Committee),
		byOperatorID:        make(map[spectypes.OperatorID]*sharesAndCommittees),
		beaconCfg:           beaconCfg,
	}
}

func (c *validatorStore) Validator(pubKey []byte) (*types.SSVShare, bool) {
	return c.byPubKey(pubKey)
}

func (c *validatorStore) ValidatorIndex(pubkey spectypes.ValidatorPK) (phase0.ValidatorIndex, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	index, found := c.pubkeyToIndex[pubkey]
	if !found {
		return 0, false
	}

	return index, true
}

func (c *validatorStore) ValidatorPubkey(index phase0.ValidatorIndex) (spectypes.ValidatorPK, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	pk, found := c.indexToPubkey[index]
	if !found {
		return spectypes.ValidatorPK{}, false
	}
	return pk, true
}

func (c *validatorStore) ValidatorByIndex(index phase0.ValidatorIndex) (*types.SSVShare, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	share := c.byValidatorIndex[index]
	if share == nil {
		return nil, false
	}

	return share, true
}

func (c *validatorStore) Validators() []*types.SSVShare {
	return c.shares()
}

func (c *validatorStore) ParticipatingValidators(epoch phase0.Epoch) []*types.SSVShare {
	var validators []*types.SSVShare
	for _, share := range c.shares() {
		if share.IsParticipating(c.beaconCfg, epoch) {
			validators = append(validators, share)
		}
	}
	return validators
}

func (c *validatorStore) OperatorValidators(id spectypes.OperatorID) []*types.SSVShare {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if data, ok := c.byOperatorID[id]; ok {
		return slices.Clone(data.shares) // updates and removals change data.shares in place
	}
	return nil
}

func (c *validatorStore) Committee(id spectypes.CommitteeID) (*Committee, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	committee := c.byCommitteeID[id]
	if committee == nil {
		return nil, false
	}

	return committee, true
}

func (c *validatorStore) Committees() []*Committee {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return slices.Collect(maps.Values(c.byCommitteeID))
}

func (c *validatorStore) ParticipatingCommittees(epoch phase0.Epoch) []*Committee {
	c.mu.RLock()
	defer c.mu.RUnlock()

	var committees []*Committee
	for _, committee := range c.byCommitteeID {
		if committee.IsParticipating(c.beaconCfg, epoch) {
			committees = append(committees, committee)
		}
	}
	return committees
}

func (c *validatorStore) OperatorCommittees(id spectypes.OperatorID) []*Committee {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if data, ok := c.byOperatorID[id]; ok {
		return data.committees
	}
	return nil
}

func (c *validatorStore) WithOperatorID(operatorID func() spectypes.OperatorID) SelfValidatorStore {
	c.mu.Lock()
	c.operatorID = operatorID
	c.mu.Unlock()
	return c
}

// operatorIDFunc returns the configured operator-ID accessor under the store lock, so the Self*
// readers can snapshot it without racing a concurrent WithOperatorID. The func is invoked outside
// the lock, since OperatorValidators/OperatorCommittees take the lock themselves.
func (c *validatorStore) operatorIDFunc() func() spectypes.OperatorID {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.operatorID
}

func (c *validatorStore) SelfValidators() []*types.SSVShare {
	operatorID := c.operatorIDFunc()
	if operatorID == nil {
		return nil
	}
	return c.OperatorValidators(operatorID())
}

func (c *validatorStore) SelfParticipatingValidators(epoch phase0.Epoch) []*types.SSVShare {
	operatorID := c.operatorIDFunc()
	if operatorID == nil {
		return nil
	}
	shares := c.OperatorValidators(operatorID())
	var participating []*types.SSVShare
	for _, share := range shares {
		if share.IsParticipating(c.beaconCfg, epoch) {
			participating = append(participating, share)
		}
	}

	return participating
}

func (c *validatorStore) SelfCommittees() []*Committee {
	operatorID := c.operatorIDFunc()
	if operatorID == nil {
		return nil
	}
	return c.OperatorCommittees(operatorID())
}

func (c *validatorStore) SelfParticipatingCommittees(epoch phase0.Epoch) []*Committee {
	operatorID := c.operatorIDFunc()
	if operatorID == nil {
		return nil
	}
	committees := c.OperatorCommittees(operatorID())
	var participating []*Committee
	for _, committee := range committees {
		if committee.IsParticipating(c.beaconCfg, epoch) {
			participating = append(participating, committee)
		}
	}
	return participating
}

// GetFeeRecipient returns the fee recipient for a validator.
// Returns an error if the validator is not found or if no fee recipient is configured.
func (c *validatorStore) GetFeeRecipient(validatorPK spectypes.ValidatorPK) (bellatrix.ExecutionAddress, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	validatorIndex, found := c.pubkeyToIndex[validatorPK]
	if !found {
		return bellatrix.ExecutionAddress{}, fmt.Errorf("validator not found")
	}

	share := c.byValidatorIndex[validatorIndex]
	if share == nil {
		return bellatrix.ExecutionAddress{}, fmt.Errorf("validator share is nil for index %d", validatorIndex)
	}

	recipient, err := c.feeRecipientByOwner(share.OwnerAddress)
	if err != nil {
		return bellatrix.ExecutionAddress{}, fmt.Errorf("no fee recipient for owner %s: %w", share.OwnerAddress.Hex(), err)
	}
	return recipient, nil
}

func (c *validatorStore) handleSharesAdded(shares ...*types.SSVShare) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, share := range shares {
		if share == nil {
			return fmt.Errorf("nil share")
		}

		// Update byValidatorIndex and mapping
		if share.HasBeaconMetadata() {
			c.byValidatorIndex[share.ValidatorIndex] = share
			c.pubkeyToIndex[share.ValidatorPubKey] = share.ValidatorIndex
			c.indexToPubkey[share.ValidatorIndex] = share.ValidatorPubKey
		}

		// Update byCommitteeID
		committeeID := share.CommitteeID()
		committee, exists := c.byCommitteeID[committeeID]
		if exists {
			// Verify share does not already exist in committee.
			if containsShare(committee.Shares, share) {
				// Corrupt state.
				return fmt.Errorf("share already exists in committee. validator_pubkey=%s committee_id=%s",
					hex.EncodeToString(share.ValidatorPubKey[:]), hex.EncodeToString(committeeID[:]))
			}

			// Rebuild committee.
			committee = buildCommittee(append(committee.Shares, share))
		} else {
			// Build new committee.
			committee = buildCommittee([]*types.SSVShare{share})
		}
		c.byCommitteeID[committee.ID] = committee

		// Update byOperatorID
		seenOperators := make(map[spectypes.OperatorID]struct{})
		for _, operator := range share.Committee {
			if _, seen := seenOperators[operator.Signer]; seen {
				// Corrupt state.
				return fmt.Errorf("duplicate operator in share. operator_id=%d", operator.Signer)
			}
			seenOperators[operator.Signer] = struct{}{}

			data, exists := c.byOperatorID[operator.Signer]
			if !exists {
				data = &sharesAndCommittees{
					shares:     []*types.SSVShare{},
					committees: []*Committee{},
				}
			}

			if containsShare(data.shares, share) {
				// Corrupt state.
				return fmt.Errorf("share already exists in operator. validator_pubkey=%s operator_id=%d",
					hex.EncodeToString(share.ValidatorPubKey[:]), operator.Signer)
			}
			data.shares = append(data.shares, share)

			// Copy `committees` to avoid shared state issues.
			updated := false
			newCommittees := make([]*Committee, len(data.committees))
			copy(newCommittees, data.committees)
			for i, c := range newCommittees {
				if c.ID == committee.ID {
					newCommittees[i] = committee
					updated = true
					break
				}
			}

			if !updated {
				newCommittees = append(newCommittees, committee) //nolint: makezero
			}
			data.committees = newCommittees
			c.byOperatorID[operator.Signer] = data
		}
	}

	return nil
}

func (c *validatorStore) handleShareRemoved(share *types.SSVShare) error {
	if share == nil {
		return fmt.Errorf("nil share")
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// Delete byValidatorIndex
	if share.HasBeaconMetadata() {
		delete(c.byValidatorIndex, share.ValidatorIndex)
	}

	// Update byCommitteeID
	committeeID := share.CommitteeID()
	committee, exists := c.byCommitteeID[committeeID]
	if !exists {
		return fmt.Errorf("committee not found. id=%s", hex.EncodeToString(committeeID[:]))
	}

	newCommittee, err := removeShareFromCommittee(committee, share)
	if err != nil {
		return fmt.Errorf("failed to remove share from committee. %w", err)
	}

	committeeRemoved := len(newCommittee.Shares) == 0
	if committeeRemoved {
		delete(c.byCommitteeID, newCommittee.ID)
	} else {
		c.byCommitteeID[newCommittee.ID] = newCommittee
	}

	// Update byOperatorID
	for _, operator := range share.Committee {
		data, exists := c.byOperatorID[operator.Signer]
		if !exists {
			return fmt.Errorf("operator not found. operator_id=%d", operator.Signer)
		}

		if !removeShareFromOperator(data, share) {
			return fmt.Errorf("share not found in operator. validator_pubkey=%s operator_id=%d",
				hex.EncodeToString(share.ValidatorPubKey[:]), operator.Signer)
		}

		// Copy `committees` to avoid shared state issues.
		newCommittees := make([]*Committee, len(data.committees))
		copy(newCommittees, data.committees)
		for i, c := range newCommittees {
			if c.ID == committeeID {
				if committeeRemoved {
					// Remove the committee if it was completely removed
					newCommittees = append(newCommittees[:i], newCommittees[i+1:]...)
				} else {
					// Replace the committee with the updated one
					newCommittees[i] = newCommittee
				}
				break
			}
		}
		data.committees = newCommittees

		if len(data.shares) == 0 {
			delete(c.byOperatorID, operator.Signer)
		} else {
			c.byOperatorID[operator.Signer] = data
		}
	}

	return nil
}

func (c *validatorStore) handleSharesUpdated(shares ...*types.SSVShare) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, share := range shares {
		if share == nil {
			return fmt.Errorf("nil share")
		}

		// Update byValidatorIndex and mapping
		if share.HasBeaconMetadata() {
			c.byValidatorIndex[share.ValidatorIndex] = share
			c.pubkeyToIndex[share.ValidatorPubKey] = share.ValidatorIndex
			c.indexToPubkey[share.ValidatorIndex] = share.ValidatorPubKey
		}

		// Update byCommitteeID
		committeeID := share.CommitteeID()
		committee, exists := c.byCommitteeID[committeeID]
		if !exists {
			return fmt.Errorf("committee not found. id=%s", hex.EncodeToString(committeeID[:]))
		}

		newCommittee, err := updateCommitteeWithShare(committee, share)
		if err != nil {
			return fmt.Errorf("failed to update share in committee. %w", err)
		}
		c.byCommitteeID[committeeID] = newCommittee

		// Update byOperatorID
		for _, shareMember := range share.Committee {
			data, exists := c.byOperatorID[shareMember.Signer]
			if !exists {
				return fmt.Errorf("operator not found. operator_id=%d", shareMember.Signer)
			}

			updated := false
			for i, s := range data.shares {
				if s.ValidatorPubKey == share.ValidatorPubKey {
					data.shares[i] = share
					updated = true
					break
				}
			}
			if !updated {
				return fmt.Errorf("share not found in operator. validator_pubkey=%s operator_id=%d",
					hex.EncodeToString(share.ValidatorPubKey[:]), shareMember.Signer)
			}

			// Copy `committees` to avoid shared state issues.
			newCommittees := make([]*Committee, len(data.committees))
			copy(newCommittees, data.committees)
			for i, c := range newCommittees {
				if c.ID == committeeID {
					newCommittees[i] = newCommittee
					break
				}
			}
			data.committees = newCommittees
			c.byOperatorID[shareMember.Signer] = data
		}
	}

	return nil
}

func (c *validatorStore) handleDrop() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.byValidatorIndex = make(map[phase0.ValidatorIndex]*types.SSVShare)
	c.byCommitteeID = make(map[spectypes.CommitteeID]*Committee)
	c.byOperatorID = make(map[spectypes.OperatorID]*sharesAndCommittees)
}

func containsShare(shares []*types.SSVShare, share *types.SSVShare) bool {
	for _, existing := range shares {
		if existing.ValidatorPubKey == share.ValidatorPubKey {
			return true
		}
	}
	return false
}

func removeShareFromCommittee(committee *Committee, shareToRemove *types.SSVShare) (*Committee, error) {
	shares := make([]*types.SSVShare, 0, len(committee.Shares))
	removed := false

	for i, share := range committee.Shares {
		if share.ValidatorPubKey == shareToRemove.ValidatorPubKey {
			if share.ValidatorIndex != committee.Indices[i] {
				// Corrupt state.
				return nil, fmt.Errorf("share index mismatch. validator_pubkey=%s committee_id=%s validator_index=%d committee_index=%d",
					hex.EncodeToString(share.ValidatorPubKey[:]), hex.EncodeToString(committee.ID[:]), share.ValidatorIndex, committee.Indices[i])
			}
			removed = true
			continue // Skip adding this share
		}

		shares = append(shares, share)
	}

	if !removed {
		// Corrupt state.
		return nil, fmt.Errorf("share not found in committee. validator_pubkey=%s committee_id=%s",
			hex.EncodeToString(shareToRemove.ValidatorPubKey[:]), hex.EncodeToString(committee.ID[:]))
	}

	if len(shares) == 0 {
		return &Committee{
			ID: committee.ID,
		}, nil
	}

	return buildCommittee(shares), nil
}

func updateCommitteeWithShare(committee *Committee, shareToUpdate *types.SSVShare) (*Committee, error) {
	shares := make([]*types.SSVShare, len(committee.Shares))
	copy(shares, committee.Shares)

	updated := false
	for i, share := range shares {
		if share.ValidatorPubKey == shareToUpdate.ValidatorPubKey {
			shares[i] = shareToUpdate
			updated = true
		}
	}

	if !updated {
		return nil, fmt.Errorf("share not found in committee. validator_pubkey=%s committee_id=%s",
			hex.EncodeToString(shareToUpdate.ValidatorPubKey[:]), hex.EncodeToString(committee.ID[:]))
	}

	return buildCommittee(shares), nil
}

func removeShareFromOperator(data *sharesAndCommittees, share *types.SSVShare) (found bool) {
	for i, s := range data.shares {
		if s.ValidatorPubKey == share.ValidatorPubKey {
			data.shares = append(data.shares[:i], data.shares[i+1:]...)
			return true
		}
	}
	return false
}

func buildCommittee(shares []*types.SSVShare) *Committee {
	committee := &Committee{
		ID:        shares[0].CommitteeID(),
		Operators: make([]spectypes.OperatorID, 0, len(shares)),
		Shares:    shares,
		Indices:   make([]phase0.ValidatorIndex, 0, len(shares)),
	}

	// Set operator IDs.
	for _, member := range shares[0].Committee {
		committee.Operators = append(committee.Operators, member.Signer)
	}

	// Set validator indices.
	for _, share := range shares {
		committee.Indices = append(committee.Indices, share.ValidatorIndex)
	}
	slices.Sort(committee.Operators)

	return committee
}
