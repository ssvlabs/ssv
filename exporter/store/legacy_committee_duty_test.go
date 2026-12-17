package store

import (
	"encoding/binary"
	"encoding/hex"
	"testing"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/cockroachdb/pebble"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	spectypes "github.com/ssvlabs/ssv-spec/types"

	"github.com/ssvlabs/ssv/exporter/traces"
	kv "github.com/ssvlabs/ssv/storage/badger"
	"github.com/ssvlabs/ssv/storage/basedb"
	pebbledb "github.com/ssvlabs/ssv/storage/pebble"
)

// legacyCommitteeDutyGoldenHex is testLegacyCommitteeDuty encoded by the legacy model migration_9 decoded mainnet
// archives with, and legacyCommitteeDutyConvertedGoldenHex is the role-aware trace migration_9 rewrote it to. Both
// were captured from that code before the store took the model over.
const (
	legacyCommitteeDutyGoldenHex          = "40000000a0020000040302010000000044550000000000000000000000000000000000000000000000000000000000003003000050030000540300007c03000008000000080200000300000000000000180000001001000048010000800100000100000000000000a1010000000000000000000000000000000000000000000000000000000000000b00000000000000e90300000000000040000000c0000000040000000100000000000000a2010000000000000000000000000000000000000000000000000000000000000c00000000000000ea030000000000000700000000000000440000000100000000000000a3010000000000000000000000000000000000000000000000000000000000000d00000000000000eb030000000000000100000000000000a4010000000000000000000000000000000000000000000000000000000000000e00000000000000ec030000000000000100000000000000a5010000000000000000000000000000000000000000000000000000000000000f00000000000000ed030000000000000100000000000000a6010000000000000000000000000000000000000000000000000000000000001000000000000000ee03000000000000040000000200000000000000a7010000000000000000000000000000000000000000000000000000000000001100000000000000ef030000000000000800000000000000440000000100000000000000a8010000000000000000000000000000000000000000000000000000000000001200000000000000f0030000000000000400000000000000180000005800000058000000580000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000400000004000000008000000540000000100000000000000b10000000000000000000000000000000000000000000000000000000000000034000000d1070000000000000100000000000000020000000000000003000000000000000200000000000000b20000000000000000000000000000000000000000000000000000000000000034000000d20700000000000004000000000000000100000000000000020000000000000003000000000000000400000000000000deadbeef04000000050000000000000014000000b90b000000000000c800000000000000c9000000000000000800000024000000060000000000000014000000a10f0000000000006400000000000000070000000000000014000000a20f000000000000650000000000000066000000000000006700000000000000"
	legacyCommitteeDutyConvertedGoldenHex = "48000000a802000004030201000000000000000000000000445500000000000000000000000000000000000000000000000000000000000038030000580300005c0300008403000008000000080200000300000000000000180000001001000048010000800100000100000000000000a1010000000000000000000000000000000000000000000000000000000000000b00000000000000e90300000000000040000000c0000000040000000100000000000000a2010000000000000000000000000000000000000000000000000000000000000c00000000000000ea030000000000000700000000000000440000000100000000000000a3010000000000000000000000000000000000000000000000000000000000000d00000000000000eb030000000000000100000000000000a4010000000000000000000000000000000000000000000000000000000000000e00000000000000ec030000000000000100000000000000a5010000000000000000000000000000000000000000000000000000000000000f00000000000000ed030000000000000100000000000000a6010000000000000000000000000000000000000000000000000000000000001000000000000000ee03000000000000040000000200000000000000a7010000000000000000000000000000000000000000000000000000000000001100000000000000ef030000000000000800000000000000440000000100000000000000a8010000000000000000000000000000000000000000000000000000000000001200000000000000f0030000000000000400000000000000180000005800000058000000580000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000400000004000000008000000540000000100000000000000b10000000000000000000000000000000000000000000000000000000000000034000000d1070000000000000100000000000000020000000000000003000000000000000200000000000000b20000000000000000000000000000000000000000000000000000000000000034000000d20700000000000004000000000000000100000000000000020000000000000003000000000000000400000000000000deadbeef04000000050000000000000014000000b90b000000000000c800000000000000c9000000000000000800000024000000060000000000000014000000a10f0000000000006400000000000000070000000000000014000000a20f000000000000650000000000000066000000000000006700000000000000"
)

// TestDecodeLegacyCommitteeDuty checks that the store decodes a legacy record to the trace migration_9 rewrote it to.
func TestDecodeLegacyCommitteeDuty(t *testing.T) {
	encoded, err := testLegacyCommitteeDuty().MarshalSSZ()
	require.NoError(t, err)
	require.Equal(t, legacyCommitteeDutyGoldenHex, hex.EncodeToString(encoded), "the legacy model's layout changed")

	golden, err := hex.DecodeString(legacyCommitteeDutyGoldenHex)
	require.NoError(t, err)
	duty, err := decodeLegacyCommitteeDuty(golden)
	require.NoError(t, err)
	require.Equal(t, spectypes.RoleCommittee, duty.Role)
	require.Equal(t, phase0.Slot(0x01020304), duty.Slot)
	require.Equal(t, spectypes.CommitteeID{0x44, 0x55}, duty.CommitteeID)

	converted, err := duty.MarshalSSZ()
	require.NoError(t, err)
	require.Equal(t, legacyCommitteeDutyConvertedGoldenHex, hex.EncodeToString(converted))

	_, err = decodeLegacyCommitteeDuty([]byte{0x01, 0x02})
	require.Error(t, err)
}

func TestLegacyCommitteeDuties(t *testing.T) {
	backends := []struct {
		name string
		open func(t *testing.T) basedb.Database
	}{
		{name: "badger", open: openTestBadgerDB},
		{name: "pebble", open: openTestPebbleDB},
	}
	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			t.Run("GetCommitteeDuty reads a legacy duty as a RoleCommittee one", func(t *testing.T) {
				db := backend.open(t)
				s := New(db)
				slot := phase0.Slot(100)
				committeeID := spectypes.CommitteeID{0x11}
				saveLegacyCommitteeDuty(t, db, testLegacyCommitteeDutyOf(slot, committeeID, 1, 2, 3, 4))

				duty, err := s.GetCommitteeDuty(slot, spectypes.RoleCommittee, committeeID)
				require.NoError(t, err)
				require.Equal(t, spectypes.RoleCommittee, duty.Role)
				require.Equal(t, slot, duty.Slot)
				require.Equal(t, committeeID, duty.CommitteeID)
				require.Equal(t, []spectypes.OperatorID{1, 2, 3, 4}, duty.OperatorIDs)
				require.Len(t, duty.Attester, 1)
				require.Equal(t, []phase0.ValidatorIndex{100, 101}, duty.Attester[0].ValidatorIdx)

				_, err = s.GetCommitteeDuty(slot, spectypes.RoleAggregatorCommittee, committeeID)
				require.ErrorIs(t, err, ErrNotFound)
				_, err = s.GetCommitteeDuty(slot+1, spectypes.RoleCommittee, committeeID)
				require.ErrorIs(t, err, ErrNotFound)
			})

			t.Run("GetCommitteeDuty prefers a role-aware duty to a legacy one", func(t *testing.T) {
				db := backend.open(t)
				s := New(db)
				slot := phase0.Slot(101)
				committeeID := spectypes.CommitteeID{0x22}
				saveLegacyCommitteeDuty(t, db, testLegacyCommitteeDutyOf(slot, committeeID, 1, 2, 3, 4))
				require.NoError(t, s.SaveCommitteeDuty(spectypes.RoleCommittee, testRoleAwareCommitteeDuty(slot, spectypes.RoleCommittee, committeeID, 9)))

				duty, err := s.GetCommitteeDuty(slot, spectypes.RoleCommittee, committeeID)
				require.NoError(t, err)
				require.Equal(t, []spectypes.OperatorID{9}, duty.OperatorIDs)
			})

			t.Run("GetCommitteeDuty fails on a corrupt legacy duty", func(t *testing.T) {
				db := backend.open(t)
				s := New(db)
				slot := phase0.Slot(102)
				committeeID := spectypes.CommitteeID{0x33}
				require.NoError(t, db.Set(legacyCommitteeDutyPrefix(slot), committeeID[:], []byte{0x01, 0x02}))

				_, err := s.GetCommitteeDuty(slot, spectypes.RoleCommittee, committeeID)
				require.Error(t, err)
				require.NotErrorIs(t, err, ErrNotFound)
			})

			t.Run("GetCommitteeDuties reads legacy and role-aware duties", func(t *testing.T) {
				db := backend.open(t)
				s := New(db)
				slot := phase0.Slot(103)

				// Committee A has both a role-aware and a legacy duty: the role-aware one wins.
				committeeA := spectypes.CommitteeID{0xA0}
				saveLegacyCommitteeDuty(t, db, testLegacyCommitteeDutyOf(slot, committeeA, 1, 2, 3, 4))
				require.NoError(t, s.SaveCommitteeDuty(spectypes.RoleCommittee, testRoleAwareCommitteeDuty(slot, spectypes.RoleCommittee, committeeA, 9)))
				// Legacy committee IDs starting with a role's key byte: still RoleCommittee duties.
				committeeB := spectypes.CommitteeID{0x06, 0xB0}
				saveLegacyCommitteeDuty(t, db, testLegacyCommitteeDutyOf(slot, committeeB, 1, 2, 3, 4))
				committeeZ := spectypes.CommitteeID{0x00, 0x01}
				saveLegacyCommitteeDuty(t, db, testLegacyCommitteeDutyOf(slot, committeeZ, 1, 2, 3, 4))
				// Committee C has an aggregator committee duty.
				committeeC := spectypes.CommitteeID{0xC0}
				require.NoError(t, s.SaveCommitteeDuty(spectypes.RoleAggregatorCommittee, testRoleAwareCommitteeDuty(slot, spectypes.RoleAggregatorCommittee, committeeC, 8)))
				// Another slot's legacy duty stays out.
				saveLegacyCommitteeDuty(t, db, testLegacyCommitteeDutyOf(slot+1, spectypes.CommitteeID{0xD0}, 1))

				duties, err := s.GetCommitteeDuties(slot)
				require.NoError(t, err)
				require.Len(t, duties, 4)
				requireCommitteeDuties(t, duties[:3], spectypes.RoleCommittee, map[spectypes.CommitteeID][]spectypes.OperatorID{
					committeeA: {9},
					committeeB: {1, 2, 3, 4},
					committeeZ: {1, 2, 3, 4},
				})
				requireCommitteeDuties(t, duties[3:], spectypes.RoleAggregatorCommittee, map[spectypes.CommitteeID][]spectypes.OperatorID{
					committeeC: {8},
				})

				duties, err = s.GetCommitteeDuties(slot, spectypes.RoleCommittee)
				require.NoError(t, err)
				requireCommitteeDuties(t, duties, spectypes.RoleCommittee, map[spectypes.CommitteeID][]spectypes.OperatorID{
					committeeA: {9},
					committeeB: {1, 2, 3, 4},
					committeeZ: {1, 2, 3, 4},
				})

				duties, err = s.GetCommitteeDuties(slot, spectypes.RoleAggregatorCommittee)
				require.NoError(t, err)
				requireCommitteeDuties(t, duties, spectypes.RoleAggregatorCommittee, map[spectypes.CommitteeID][]spectypes.OperatorID{
					committeeC: {8},
				})
			})

			t.Run("GetCommitteeDuties reports a corrupt legacy duty and returns the rest", func(t *testing.T) {
				db := backend.open(t)
				s := New(db)
				slot := phase0.Slot(104)
				goodID := spectypes.CommitteeID{0x44}
				saveLegacyCommitteeDuty(t, db, testLegacyCommitteeDutyOf(slot, goodID, 1, 2, 3, 4))
				badID := spectypes.CommitteeID{0x55}
				require.NoError(t, db.Set(legacyCommitteeDutyPrefix(slot), badID[:], []byte{0x01, 0x02}))

				duties, err := s.GetCommitteeDuties(slot)
				require.Error(t, err)
				requireCommitteeDuties(t, duties, spectypes.RoleCommittee, map[spectypes.CommitteeID][]spectypes.OperatorID{
					goodID: {1, 2, 3, 4},
				})
			})
		})
	}
}

// requireCommitteeDuties asserts that duties are exactly the given committees' duties of the role, with the given
// operators.
func requireCommitteeDuties(t *testing.T, duties []*traces.CommitteeDutyTrace, role spectypes.RunnerRole, want map[spectypes.CommitteeID][]spectypes.OperatorID) {
	t.Helper()

	got := make(map[spectypes.CommitteeID][]spectypes.OperatorID, len(duties))
	for _, duty := range duties {
		require.Equal(t, role, duty.Role)
		require.NotContains(t, got, duty.CommitteeID, "duplicate duty")
		got[duty.CommitteeID] = duty.OperatorIDs
	}
	require.Equal(t, want, got)
}

func openTestBadgerDB(t *testing.T) basedb.Database {
	t.Helper()

	db, err := kv.NewInMemory(zap.NewNop(), basedb.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func openTestPebbleDB(t *testing.T) basedb.Database {
	t.Helper()

	db, err := pebbledb.New(zap.NewNop(), t.TempDir(), &pebble.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db
}

// legacyCommitteeDutyPrefix spells out the legacy key's prefix, "cd" + little-endian slot, for its committee ID to
// follow.
func legacyCommitteeDutyPrefix(slot phase0.Slot) []byte {
	prefix := []byte("cd")
	return binary.LittleEndian.AppendUint32(prefix, uint32(slot))
}

func saveLegacyCommitteeDuty(t *testing.T, db basedb.Database, legacy *legacyCommitteeDutyTrace) {
	t.Helper()

	value, err := legacy.MarshalSSZ()
	require.NoError(t, err)
	require.NoError(t, db.Set(legacyCommitteeDutyPrefix(phase0.Slot(legacy.Slot)), legacy.CommitteeID[:], value))
}

func testLegacyCommitteeDutyOf(slot phase0.Slot, committeeID spectypes.CommitteeID, operatorIDs ...uint64) *legacyCommitteeDutyTrace {
	return &legacyCommitteeDutyTrace{
		Slot:        uint64(slot),
		CommitteeID: committeeID,
		OperatorIDs: operatorIDs,
		Attester: []*legacySignerData{
			{Signer: operatorIDs[0], ValidatorIdx: []uint64{100, 101}, ReceivedTime: 999},
		},
	}
}

func testRoleAwareCommitteeDuty(slot phase0.Slot, role spectypes.RunnerRole, committeeID spectypes.CommitteeID, operatorIDs ...spectypes.OperatorID) *traces.CommitteeDutyTrace {
	return &traces.CommitteeDutyTrace{
		Slot:        slot,
		Role:        role,
		CommitteeID: committeeID,
		OperatorIDs: operatorIDs,
	}
}

// testLegacyCommitteeDuty fills every field of the legacy model, with values distinct enough to catch a mixed-up
// field.
func testLegacyCommitteeDuty() *legacyCommitteeDutyTrace {
	qbft := func(round, signer, receivedTime uint64, rootByte byte) legacyQBFTTrace {
		return legacyQBFTTrace{Round: round, BeaconRoot: [32]byte{rootByte, 0x01}, Signer: signer, ReceivedTime: receivedTime}
	}
	proposal := qbft(1, 11, 1001, 0xA1)
	proposalRoundChange := qbft(1, 12, 1002, 0xA2)
	proposalRoundChangePrepare := qbft(1, 13, 1003, 0xA3)
	proposalPrepare := qbft(1, 14, 1004, 0xA4)
	prepare := qbft(1, 15, 1005, 0xA5)
	commit := qbft(1, 16, 1006, 0xA6)
	roundChange := qbft(2, 17, 1007, 0xA7)
	roundChangePrepare := qbft(1, 18, 1008, 0xA8)

	return &legacyCommitteeDutyTrace{
		legacyConsensusTrace: legacyConsensusTrace{
			Rounds: []*legacyRoundTrace{
				{
					Proposer: 3,
					ProposalTrace: &legacyProposalTrace{
						legacyQBFTTrace: proposal,
						RoundChanges: []*legacyRoundChangeTrace{
							{legacyQBFTTrace: proposalRoundChange, PreparedRound: 7, PrepareMessages: []*legacyQBFTTrace{&proposalRoundChangePrepare}},
						},
						PrepareMessages: []*legacyQBFTTrace{&proposalPrepare},
					},
					Prepares: []*legacyQBFTTrace{&prepare},
					Commits:  []*legacyQBFTTrace{&commit},
					RoundChanges: []*legacyRoundChangeTrace{
						{legacyQBFTTrace: roundChange, PreparedRound: 8, PrepareMessages: []*legacyQBFTTrace{&roundChangePrepare}},
					},
				},
				{Proposer: 4},
			},
			Decideds: []*legacyDecidedTrace{
				{Round: 1, BeaconRoot: [32]byte{0xB1}, Signers: []uint64{1, 2, 3}, ReceivedTime: 2001},
				{Round: 2, BeaconRoot: [32]byte{0xB2}, Signers: []uint64{4}, ReceivedTime: 2002},
			},
		},
		Slot:         0x01020304,
		CommitteeID:  [32]byte{0x44, 0x55},
		OperatorIDs:  []uint64{1, 2, 3, 4},
		ProposalData: []byte{0xDE, 0xAD, 0xBE, 0xEF},
		SyncCommittee: []*legacySignerData{
			{Signer: 5, ValidatorIdx: []uint64{200, 201}, ReceivedTime: 3001},
		},
		Attester: []*legacySignerData{
			{Signer: 6, ValidatorIdx: []uint64{100}, ReceivedTime: 4001},
			{Signer: 7, ValidatorIdx: []uint64{101, 102, 103}, ReceivedTime: 4002},
		},
	}
}
