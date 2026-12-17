package store

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/RoaringBitmap/roaring/v2/roaring64"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/hashicorp/go-multierror"

	spectypes "github.com/ssvlabs/ssv-spec/types"

	"github.com/ssvlabs/ssv/exporter/rolemask"
	"github.com/ssvlabs/ssv/exporter/traces"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/storage/basedb"
)

var ErrNotFound = errors.New("duty not found")

// FormatVersion identifies the trace store's on-disk format. 1 is the original layout; 2 lets a validator
// duty's Pre and Post exceed 13 entries (traces within 13 still decode under 1).
type FormatVersion uint32

// CurrentFormatVersion is the format this binary writes. Raise it when a stored shape changes in a way older
// binaries can't read, so EnsureFormat fails a downgrade at startup rather than records failing one by one.
const CurrentFormatVersion FormatVersion = 2

// EnsureFormat records CurrentFormatVersion in the store and refuses a store written by a newer binary. A
// store without a recorded version is at version 1, which every binary reads.
func EnsureFormat(db basedb.Database) error {
	obj, found, err := db.Get([]byte(traceFormatKey), nil)
	if err != nil {
		return fmt.Errorf("read trace store format: %w", err)
	}
	stored := FormatVersion(1)
	if found {
		if len(obj.Value) != 4 {
			return fmt.Errorf("trace store format record has %d bytes, want 4", len(obj.Value))
		}
		stored = FormatVersion(binary.LittleEndian.Uint32(obj.Value))
	}
	if stored > CurrentFormatVersion {
		return fmt.Errorf("trace store format %d was written by a newer exporter than this binary's format %d; refusing to read it partially", stored, CurrentFormatVersion)
	}
	if stored == CurrentFormatVersion {
		return nil
	}
	value := make([]byte, 4)
	binary.LittleEndian.PutUint32(value, uint32(CurrentFormatVersion))
	if err := db.Set([]byte(traceFormatKey), nil, value); err != nil {
		return fmt.Errorf("record trace store format: %w", err)
	}
	return nil
}

const (
	traceFormatKey             = "tf"
	validatorDutyTraceKey      = "vd"
	committeeDutyTraceKey      = "cd"
	validatorCommitteeIndexKey = "vc"
	scheduledDutyKey           = "sd"
	// slotKeyLen is the number of bytes used to encode a slot in keys.
	slotKeyLen = 4
	// committeeIDLen is the number of bytes of a committee ID in committee duty keys.
	committeeIDLen = len(spectypes.CommitteeID{})

	// Stable internal bytes used for role-aware committee-duty key prefixes.
	committeeRolePrefixByte           byte = 0x00
	aggregatorCommitteeRolePrefixByte byte = 0x06
)

// CommitteeRunnerRoleToPrefix maps a committee-backed runner role to its stable
// key-prefix byte used in role-aware committee-duty keys.
func CommitteeRunnerRoleToPrefix(role spectypes.RunnerRole) (byte, error) {
	switch role {
	case spectypes.RoleCommittee:
		return committeeRolePrefixByte, nil
	case spectypes.RoleAggregatorCommittee:
		return aggregatorCommitteeRolePrefixByte, nil
	default:
		return 0, fmt.Errorf("unsupported committee runner role: %s", role)
	}
}

type DutyTraceStore struct {
	db basedb.Database
}

func New(db basedb.Database) *DutyTraceStore {
	return &DutyTraceStore{
		db: db,
	}
}

func (s *DutyTraceStore) SaveValidatorDuty(dto *traces.ValidatorDutyTrace) error {
	role, slot, index := dto.Role, dto.Slot, dto.Validator
	prefix := s.makeValidatorPrefix(slot, role, index)

	ctx := fmt.Sprintf("role=%s slot=%d index=%d", ssvtypes.BeaconRoleToString(role), slot, index)
	value, err := dto.MarshalSSZ()
	if err != nil {
		return fmt.Errorf("marshal validator duty (%s): %w", ctx, err)
	}

	if err = s.db.Set(prefix, nil, value); err != nil {
		return fmt.Errorf("save validator duty (%s): %w", ctx, err)
	}

	return nil
}

// SaveValidatorDuties writes the duties in one batch and reports how many it saved: a duty that can't be
// encoded is left out and named in the error; a failed batch write saves none.
func (s *DutyTraceStore) SaveValidatorDuties(duties []*traces.ValidatorDutyTrace) (saved int, err error) {
	objs := make([]basedb.Obj, 0, len(duties))
	var skipped error
	for _, duty := range duties {
		value, err := duty.MarshalSSZ()
		if err != nil {
			skipped = errors.Join(skipped, fmt.Errorf("marshal validator duty (role=%s slot=%d index=%d): %w", ssvtypes.BeaconRoleToString(duty.Role), duty.Slot, duty.Validator, err))
			continue
		}
		objs = append(objs, basedb.Obj{
			Key:   s.makeValidatorPrefix(duty.Slot, duty.Role, duty.Validator),
			Value: value,
		})
	}
	if err := s.db.SetMany(nil, len(objs), func(i int) (basedb.Obj, error) { return objs[i], nil }); err != nil {
		return 0, errors.Join(skipped, fmt.Errorf("save validator duties: %w", err))
	}
	return len(objs), skipped
}

func (s *DutyTraceStore) GetValidatorDuty(slot phase0.Slot, role spectypes.BeaconRole, index phase0.ValidatorIndex) (*traces.ValidatorDutyTrace, error) {
	prefix := s.makeValidatorPrefix(slot, role, index)
	ctx := fmt.Sprintf("role=%s slot=%d index=%d", ssvtypes.BeaconRoleToString(role), slot, index)

	obj, found, err := s.db.Get(prefix, nil)
	if err != nil {
		return nil, fmt.Errorf("get validator duty (%s): %w", ctx, err)
	}
	if !found {
		return nil, fmt.Errorf("get validator duty (%s): %w", ctx, ErrNotFound)
	}

	duty := new(traces.ValidatorDutyTrace)
	if err := duty.UnmarshalSSZ(obj.Value); err != nil {
		return nil, fmt.Errorf("unmarshal validator duty (%s): %w", ctx, err)
	}

	return duty, nil
}

func (s *DutyTraceStore) GetValidatorDuties(role spectypes.BeaconRole, slot phase0.Slot) ([]*traces.ValidatorDutyTrace, error) {
	var duties []*traces.ValidatorDutyTrace
	var errs *multierror.Error

	prefix := s.makeValidatorPrefix(slot, role)
	ctx := fmt.Sprintf("role=%s slot=%d", ssvtypes.BeaconRoleToString(role), slot)

	iterationError := s.db.GetAll(prefix, func(_ int, obj basedb.Obj) error {
		duty := new(traces.ValidatorDutyTrace)
		if err := duty.UnmarshalSSZ(obj.Value); err != nil {
			errs = multierror.Append(errs, fmt.Errorf("unmarshal validator duty (%s): %w", ctx, err))
		} else {
			duties = append(duties, duty)
		}
		return nil
	})
	if iterationError != nil {
		errs = multierror.Append(errs, fmt.Errorf("iterate validator duties (%s): %w", ctx, iterationError))
	}

	return duties, errs.ErrorOrNil()
}

func (s *DutyTraceStore) GetCommitteeDutyLink(slot phase0.Slot, index phase0.ValidatorIndex) (spectypes.CommitteeID, error) {
	prefix := s.makeValidatorCommitteePrefix(slot)
	ctx := fmt.Sprintf("slot=%d index=%d", slot, index)

	key := uInt64ToByteSlice(uint64(index))
	obj, found, err := s.db.Get(prefix, key)
	if err != nil {
		return spectypes.CommitteeID{}, fmt.Errorf("get committee duty link (%s): %w", ctx, err)
	}
	if !found {
		return spectypes.CommitteeID{}, fmt.Errorf("get committee duty link (%s): %w", ctx, ErrNotFound)
	}
	return spectypes.CommitteeID(obj.Value), nil
}

func (s *DutyTraceStore) GetCommitteeDutyLinks(slot phase0.Slot) ([]*traces.CommitteeDutyLink, error) {
	var links []*traces.CommitteeDutyLink
	var errs *multierror.Error

	prefix := s.makeValidatorCommitteePrefix(slot)
	ctx := fmt.Sprintf("slot=%d", slot)

	iterationError := s.db.GetAll(prefix, func(_ int, obj basedb.Obj) error {
		var committeeID spectypes.CommitteeID
		copy(committeeID[:], obj.Value)
		index := binary.LittleEndian.Uint64(obj.Key)
		links = append(links, &traces.CommitteeDutyLink{
			ValidatorIndex: phase0.ValidatorIndex(index),
			CommitteeID:    committeeID,
		})
		return nil
	})
	if iterationError != nil {
		errs = multierror.Append(errs, fmt.Errorf("iterate committee duty links (%s): %w", ctx, iterationError))
	}

	return links, errs.ErrorOrNil()
}

func (s *DutyTraceStore) SaveCommitteeDutyLink(slot phase0.Slot, index phase0.ValidatorIndex, id spectypes.CommitteeID) error {
	ctx := fmt.Sprintf("slot=%d index=%d committeeID=%x", slot, index, id)
	prefix := s.makeValidatorCommitteePrefix(slot)
	key := uInt64ToByteSlice(uint64(index))
	if err := s.db.Set(prefix, key, id[:]); err != nil {
		return fmt.Errorf("save committee duty link (%s): %w", ctx, err)
	}

	return nil
}

type link struct {
	Index phase0.ValidatorIndex
	ID    spectypes.CommitteeID
}

func (s *DutyTraceStore) SaveCommitteeDutyLinks(slot phase0.Slot, linkMap map[phase0.ValidatorIndex]spectypes.CommitteeID) error {
	prefix := s.makeValidatorCommitteePrefix(slot)

	var links = make([]link, 0, len(linkMap))
	for index, id := range linkMap {
		links = append(links, link{
			Index: index,
			ID:    id,
		})
	}

	return s.db.SetMany(prefix, len(links), func(i int) (basedb.Obj, error) {
		return basedb.Obj{
			Key:   uInt64ToByteSlice(uint64(links[i].Index)),
			Value: links[i].ID[:],
		}, nil
	})
}

// SaveCommitteeDuties is SaveValidatorDuties for committee duties keyed under one slot and role; a duty of
// another role is left out too.
func (s *DutyTraceStore) SaveCommitteeDuties(slot phase0.Slot, role spectypes.RunnerRole, duties []*traces.CommitteeDutyTrace) (saved int, err error) {
	prefix, err := s.makeCommitteeSlotRolePrefix(slot, role)
	if err != nil {
		return 0, fmt.Errorf("make committee slot-role prefix (slot=%d role=%d): %w", slot, role, err)
	}

	objs := make([]basedb.Obj, 0, len(duties))
	var skipped error
	for _, duty := range duties {
		ctx := fmt.Sprintf("slot=%d role=%d committeeID=%x", duty.Slot, role, duty.CommitteeID)
		if duty.Role != role {
			skipped = errors.Join(skipped, fmt.Errorf("duty role %d != keyed role %d (%s)", duty.Role, role, ctx))
			continue
		}
		value, err := duty.MarshalSSZ()
		if err != nil {
			skipped = errors.Join(skipped, fmt.Errorf("marshal committee duty (%s): %w", ctx, err))
			continue
		}
		objs = append(objs, basedb.Obj{
			Value: value,
			Key:   duty.CommitteeID[:],
		})
	}
	if err := s.db.SetMany(prefix, len(objs), func(i int) (basedb.Obj, error) { return objs[i], nil }); err != nil {
		return 0, errors.Join(skipped, fmt.Errorf("save committee duties: %w", err))
	}
	return len(objs), skipped
}

func (s *DutyTraceStore) SaveCommitteeDuty(role spectypes.RunnerRole, duty *traces.CommitteeDutyTrace) error {
	prefix, err := s.makeCommitteePrefix(duty.Slot, role, duty.CommitteeID)
	if err != nil {
		return fmt.Errorf("make committee prefix (slot=%d role=%d committeeID=%x): %w", duty.Slot, role, duty.CommitteeID, err)
	}

	ctx := fmt.Sprintf("slot=%d role=%d committeeID=%x", duty.Slot, role, duty.CommitteeID)
	if duty.Role != role {
		return fmt.Errorf("duty role %d != keyed role %d (%s)", duty.Role, role, ctx)
	}
	value, err := duty.MarshalSSZ()
	if err != nil {
		return fmt.Errorf("marshal committee duty (%s): %w", ctx, err)
	}

	if err = s.db.Set(prefix, nil, value); err != nil {
		return fmt.Errorf("save committee duty (%s): %w", ctx, err)
	}

	return nil
}

// GetCommitteeDuties returns the slot's committee duties of the given roles (both committee roles if none),
// grouped by role in the order given. It reads legacy records as RoleCommittee duties (see
// decodeLegacyCommitteeDuty).
func (s *DutyTraceStore) GetCommitteeDuties(slot phase0.Slot, roles ...spectypes.RunnerRole) ([]*traces.CommitteeDutyTrace, error) {
	var errs *multierror.Error

	if len(roles) == 0 {
		roles = []spectypes.RunnerRole{
			spectypes.RoleCommittee,
			spectypes.RoleAggregatorCommittee,
		}
	}

	// wanted maps the key byte of each requested role back to the role.
	wanted := make(map[byte]spectypes.RunnerRole, len(roles))
	for _, role := range roles {
		roleByte, err := CommitteeRunnerRoleToPrefix(role)
		if err != nil {
			errs = multierror.Append(errs, fmt.Errorf("map committee role to its key byte (slot=%d role=%d): %w", slot, role, err))
			continue
		}
		wanted[roleByte] = role
	}
	if len(wanted) == 0 {
		return nil, errs.ErrorOrNil()
	}
	_, wantLegacy := wanted[committeeRolePrefixByte]

	type legacyDuty struct {
		committeeID spectypes.CommitteeID
		duty        *traces.CommitteeDutyTrace
	}
	byRole := make(map[spectypes.RunnerRole][]*traces.CommitteeDutyTrace, len(wanted))
	var legacyDuties []legacyDuty
	// roleAwareCommittees holds the committees with a role-aware RoleCommittee key at the slot.
	roleAwareCommittees := make(map[spectypes.CommitteeID]struct{})

	// One scan of the slot reads both key layouts: with the slot prefix trimmed, a role-aware key leaves its
	// role's byte and the committee ID, and a legacy key just the committee ID.
	iterationError := s.db.GetAll(s.makeCommitteeSlotPrefix(slot), func(_ int, obj basedb.Obj) error {
		switch len(obj.Key) {
		case 1 + committeeIDLen:
			role, ok := wanted[obj.Key[0]]
			if !ok {
				return nil
			}
			committeeID := spectypes.CommitteeID(obj.Key[1:])
			if role == spectypes.RoleCommittee {
				roleAwareCommittees[committeeID] = struct{}{}
			}
			duty := new(traces.CommitteeDutyTrace)
			if err := duty.UnmarshalSSZ(obj.Value); err != nil {
				errs = multierror.Append(errs, fmt.Errorf("unmarshal committee duty (slot=%d role=%d committeeID=%x): %w", slot, role, committeeID, err))
				return nil
			}
			byRole[role] = append(byRole[role], duty)
		case committeeIDLen:
			if !wantLegacy {
				return nil
			}
			committeeID := spectypes.CommitteeID(obj.Key)
			duty, err := decodeLegacyCommitteeDuty(obj.Value)
			if err != nil {
				errs = multierror.Append(errs, fmt.Errorf("unmarshal legacy committee duty (slot=%d committeeID=%x): %w", slot, committeeID, err))
				return nil
			}
			legacyDuties = append(legacyDuties, legacyDuty{committeeID: committeeID, duty: duty})
		}
		return nil
	})
	if iterationError != nil {
		errs = multierror.Append(errs, fmt.Errorf("iterate committee duties (slot=%d): %w", slot, iterationError))
	}

	// A committee has both keys at a slot only if the node traced the slot across an upgrade or a downgrade: the
	// role-aware one wins, as in GetCommitteeDuty.
	for _, legacy := range legacyDuties {
		if _, ok := roleAwareCommittees[legacy.committeeID]; !ok {
			byRole[spectypes.RoleCommittee] = append(byRole[spectypes.RoleCommittee], legacy.duty)
		}
	}

	var duties []*traces.CommitteeDutyTrace
	for _, role := range roles {
		duties = append(duties, byRole[role]...)
	}
	return duties, errs.ErrorOrNil()
}

// GetCommitteeDuty returns the committee's duty of the role at the slot. A RoleCommittee duty without a role-aware
// record is read from its legacy record, if any (see decodeLegacyCommitteeDuty).
func (s *DutyTraceStore) GetCommitteeDuty(slot phase0.Slot, role spectypes.RunnerRole, committeeID spectypes.CommitteeID) (duty *traces.CommitteeDutyTrace, err error) {
	prefix, err := s.makeCommitteePrefix(slot, role, committeeID)
	if err != nil {
		return nil, fmt.Errorf("make committee prefix (slot=%d role=%d committeeID=%x): %w", slot, role, committeeID, err)
	}
	ctx := fmt.Sprintf("slot=%d role=%d committeeID=%x", slot, role, committeeID)

	obj, found, err := s.db.Get(prefix, nil)
	if err != nil {
		return nil, fmt.Errorf("get committee duty (%s): %w", ctx, err)
	}
	if !found {
		if role == spectypes.RoleCommittee {
			return s.getLegacyCommitteeDuty(slot, committeeID)
		}
		return nil, fmt.Errorf("get committee duty (%s): %w", ctx, ErrNotFound)
	}

	duty = new(traces.CommitteeDutyTrace)
	if err := duty.UnmarshalSSZ(obj.Value); err != nil {
		return nil, fmt.Errorf("unmarshal committee duty (%s): %w", ctx, err)
	}

	return
}

// getLegacyCommitteeDuty reads the committee's RoleCommittee duty at the slot from its legacy key (see
// decodeLegacyCommitteeDuty).
func (s *DutyTraceStore) getLegacyCommitteeDuty(slot phase0.Slot, committeeID spectypes.CommitteeID) (*traces.CommitteeDutyTrace, error) {
	ctx := fmt.Sprintf("slot=%d role=%d committeeID=%x", slot, spectypes.RoleCommittee, committeeID)

	obj, found, err := s.db.Get(s.makeCommitteeSlotPrefix(slot), committeeID[:])
	if err != nil {
		return nil, fmt.Errorf("get legacy committee duty (%s): %w", ctx, err)
	}
	if !found {
		return nil, fmt.Errorf("get committee duty (%s): %w", ctx, ErrNotFound)
	}

	duty, err := decodeLegacyCommitteeDuty(obj.Value)
	if err != nil {
		return nil, fmt.Errorf("unmarshal legacy committee duty (%s): %w", ctx, err)
	}
	return duty, nil
}

// SetScheduledRole overwrites scheduled indices for a (slot, role).
func (s *DutyTraceStore) SetScheduledRole(slot phase0.Slot, role spectypes.BeaconRole, indices []phase0.ValidatorIndex) error {
	prefix := s.makeScheduledRolePrefix(slot, role)
	if len(indices) == 0 {
		return s.db.Delete(prefix, nil)
	}
	bm := roaring64.NewBitmap()
	for _, idx := range indices {
		bm.Add(uint64(idx))
	}
	var buf bytes.Buffer
	if _, err := bm.WriteTo(&buf); err != nil {
		return fmt.Errorf("set scheduled (slot=%d role=%d): serialize: %w", slot, role, err)
	}
	if err := s.db.Set(prefix, nil, buf.Bytes()); err != nil {
		return fmt.Errorf("set scheduled (slot=%d role=%d): %w", slot, role, err)
	}
	return nil
}

// AddScheduledRole unions indices into existing (slot, role) bitmap.
func (s *DutyTraceStore) AddScheduledRole(slot phase0.Slot, role spectypes.BeaconRole, indices []phase0.ValidatorIndex) error {
	if len(indices) == 0 {
		return nil
	}
	prefix := s.makeScheduledRolePrefix(slot, role)
	bm := roaring64.NewBitmap()
	for _, idx := range indices {
		bm.Add(uint64(idx))
	}
	if existing, found, err := s.db.Get(prefix, nil); err != nil {
		return fmt.Errorf("add scheduled (slot=%d role=%d): get existing: %w", slot, role, err)
	} else if found {
		var prev roaring64.Bitmap
		if _, err := prev.ReadFrom(bytes.NewReader(existing.Value)); err != nil {
			return fmt.Errorf("add scheduled (slot=%d role=%d): read existing: %w", slot, role, err)
		}
		bm.Or(&prev)
	}
	var buf bytes.Buffer
	if _, err := bm.WriteTo(&buf); err != nil {
		return fmt.Errorf("add scheduled (slot=%d role=%d): serialize: %w", slot, role, err)
	}
	if err := s.db.Set(prefix, nil, buf.Bytes()); err != nil {
		return fmt.Errorf("add scheduled (slot=%d role=%d): %w", slot, role, err)
	}
	return nil
}

// GetScheduledRole returns indices for a (slot, role).
func (s *DutyTraceStore) GetScheduledRole(slot phase0.Slot, role spectypes.BeaconRole) ([]phase0.ValidatorIndex, error) {
	prefix := s.makeScheduledRolePrefix(slot, role)
	obj, found, err := s.db.Get(prefix, nil)
	if err != nil {
		return nil, fmt.Errorf("get scheduled role (slot=%d role=%d): %w", slot, role, err)
	}
	if !found {
		return nil, ErrNotFound
	}
	var bm roaring64.Bitmap
	if _, err := bm.ReadFrom(bytes.NewReader(obj.Value)); err != nil {
		return nil, fmt.Errorf("get scheduled role (slot=%d role=%d): decode: %w", slot, role, err)
	}
	out := make([]phase0.ValidatorIndex, 0, bm.GetCardinality())
	it := bm.Iterator()
	for it.HasNext() {
		out = append(out, phase0.ValidatorIndex(it.Next()))
	}
	return out, nil
}

// DeleteScheduledRole removes scheduled indices for a (slot, role).
func (s *DutyTraceStore) DeleteScheduledRole(slot phase0.Slot, role spectypes.BeaconRole) error {
	prefix := s.makeScheduledRolePrefix(slot, role)
	return s.db.Delete(prefix, nil)
}

// DeleteScheduledSlot removes scheduled data for all roles at a slot.
func (s *DutyTraceStore) DeleteScheduledSlot(slot phase0.Slot) error {
	var errs *multierror.Error
	for _, role := range rolemask.All() {
		if err := s.db.Delete(s.makeScheduledRolePrefix(slot, role), nil); err != nil {
			errs = multierror.Append(errs, fmt.Errorf("delete scheduled (slot=%d role=%d): %w", slot, role, err))
		}
	}
	return errs.ErrorOrNil()
}

// SaveScheduled stores a compact map (validator index -> role mask) for a slot.
func (s *DutyTraceStore) SaveScheduled(slot phase0.Slot, schedule map[phase0.ValidatorIndex]rolemask.Mask) error {
	if len(schedule) == 0 {
		return nil
	}
	// Iterate roles together with their mask bit to avoid extra lookups.
	for role, bit := range rolemask.AllWithBits() {
		bm := roaring64.NewBitmap()
		for idx, m := range schedule {
			if m&bit != 0 {
				bm.Add(uint64(idx))
			}
		}
		if bm.IsEmpty() {
			continue
		}
		prefix := s.makeScheduledRolePrefix(slot, role)
		if existing, found, err := s.db.Get(prefix, nil); err != nil {
			return fmt.Errorf("save scheduled (slot=%d role=%d): get: %w", slot, role, err)
		} else if found {
			var prev roaring64.Bitmap
			if _, err := prev.ReadFrom(bytes.NewReader(existing.Value)); err != nil {
				return fmt.Errorf("save scheduled (slot=%d role=%d): read: %w", slot, role, err)
			}
			bm.Or(&prev)
		}
		var buf bytes.Buffer
		if _, err := bm.WriteTo(&buf); err != nil {
			return fmt.Errorf("save scheduled (slot=%d role=%d): serialize: %w", slot, role, err)
		}
		if err := s.db.Set(prefix, nil, buf.Bytes()); err != nil {
			return fmt.Errorf("save scheduled (slot=%d role=%d): %w", slot, role, err)
		}
	}
	return nil
}

// GetScheduled returns compact schedule map for a slot.
func (s *DutyTraceStore) GetScheduled(slot phase0.Slot) (map[phase0.ValidatorIndex]rolemask.Mask, error) {
	out := make(map[phase0.ValidatorIndex]rolemask.Mask)
	var errs *multierror.Error
	// Iterate roles together with their mask bit to avoid extra lookups.
	for role, bit := range rolemask.AllWithBits() {
		prefix := s.makeScheduledRolePrefix(slot, role)
		obj, found, err := s.db.Get(prefix, nil)
		if err != nil {
			errs = multierror.Append(errs, fmt.Errorf("get scheduled (slot=%d role=%d): %w", slot, role, err))
			continue
		}
		if !found {
			continue
		}
		var bm roaring64.Bitmap
		if _, err := bm.ReadFrom(bytes.NewReader(obj.Value)); err != nil {
			errs = multierror.Append(errs, fmt.Errorf("get scheduled (slot=%d role=%d): decode: %w", slot, role, err))
			continue
		}
		it := bm.Iterator()
		for it.HasNext() {
			idx := phase0.ValidatorIndex(it.Next())
			out[idx] |= bit
		}
	}
	return out, errs.ErrorOrNil()
}

func (s *DutyTraceStore) makeValidatorPrefix(slot phase0.Slot, role spectypes.BeaconRole, index ...phase0.ValidatorIndex) []byte {
	prefix := make([]byte, 0, len(validatorDutyTraceKey)+4+1)
	prefix = append(prefix, []byte(validatorDutyTraceKey)...)
	prefix = append(prefix, slotToByteSlice(slot)...)
	prefix = append(prefix, byte(role&0xff))
	if len(index) > 0 { // optional
		prefix = append(prefix, uInt64ToByteSlice(uint64(index[0]))...)
	}
	return prefix
}

// makeCommitteeSlotPrefix returns the prefix of every committee duty key of the slot, role-aware and legacy.
func (s *DutyTraceStore) makeCommitteeSlotPrefix(slot phase0.Slot) []byte {
	prefix := make([]byte, 0, len(committeeDutyTraceKey)+slotKeyLen)
	prefix = append(prefix, []byte(committeeDutyTraceKey)...)
	return append(prefix, slotToByteSlice(slot)...)
}

func (s *DutyTraceStore) makeCommitteeSlotRolePrefix(slot phase0.Slot, role spectypes.RunnerRole) ([]byte, error) {
	roleByte, err := CommitteeRunnerRoleToPrefix(role)
	if err != nil {
		return nil, err
	}
	prefix := make([]byte, 0, len(committeeDutyTraceKey)+4+1)
	prefix = append(prefix, []byte(committeeDutyTraceKey)...)
	prefix = append(prefix, slotToByteSlice(slot)...)
	// Include runner role to avoid collisions between committee and aggregator-committee duties.
	prefix = append(prefix, roleByte)
	return prefix, nil
}

func (s *DutyTraceStore) makeCommitteePrefix(slot phase0.Slot, role spectypes.RunnerRole, id spectypes.CommitteeID) ([]byte, error) {
	roleByte, err := CommitteeRunnerRoleToPrefix(role)
	if err != nil {
		return nil, err
	}
	prefix := make([]byte, 0, len(committeeDutyTraceKey)+4+1+32)
	prefix = append(prefix, []byte(committeeDutyTraceKey)...)
	prefix = append(prefix, slotToByteSlice(slot)...)
	// Include runner role to avoid collisions between committee and aggregator-committee duties.
	prefix = append(prefix, roleByte)
	prefix = append(prefix, id[:]...)
	return prefix, nil
}

func (s *DutyTraceStore) makeValidatorCommitteePrefix(slot phase0.Slot) []byte {
	prefix := make([]byte, 0, len(validatorCommitteeIndexKey)+4)
	prefix = append(prefix, []byte(validatorCommitteeIndexKey)...)
	return append(prefix, slotToByteSlice(slot)...)
}

func (s *DutyTraceStore) makeScheduledRolePrefix(slot phase0.Slot, role spectypes.BeaconRole) []byte {
	prefix := make([]byte, 0, len(scheduledDutyKey)+slotKeyLen+1)
	prefix = append(prefix, []byte(scheduledDutyKey)...)
	prefix = append(prefix, slotToByteSlice(slot)...)
	// Use the mask bit as the role discriminator in the key (instead of the
	// raw role value) to avoid depending on role numeric width.
	if b, ok := rolemask.BitOf(role); ok {
		prefix = append(prefix, b)
	} else {
		// Unknown roles should not appear here; keep a stable suffix anyway.
		prefix = append(prefix, 0)
	}
	return prefix
}

// helpers

func slotToByteSlice(v phase0.Slot) []byte {
	b := make([]byte, 4)
	// we're casting down but we should be good for now
	// #nosec G115
	slot := uint32(uint64(v))
	binary.LittleEndian.PutUint32(b, slot)
	return b
}

func uInt64ToByteSlice(n uint64) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, n)
	return b
}
