package store

import (
	"github.com/attestantio/go-eth2-client/spec/phase0"

	spectypes "github.com/ssvlabs/ssv-spec/types"

	"github.com/ssvlabs/ssv/exporter/traces"
)

// decodeLegacyCommitteeDuty decodes the value of a legacy committee duty record as the RoleCommittee trace it holds.
//
// Exporters wrote committee duty traces as legacy records before the runner role was part of them, so every legacy
// trace is a RoleCommittee one. A legacy record's key is "cd" + slot + committee ID, without the role byte a
// role-aware key has between the slot and the committee ID, and its value is a legacyCommitteeDutyTrace.
//
// The store reads legacy records where they are instead of rewriting them under role-aware keys: on an archive
// exporter, the rewrite (migration_9 until it became a no-op) needed about as much free disk as the traces took.
func decodeLegacyCommitteeDuty(value []byte) (*traces.CommitteeDutyTrace, error) {
	legacy := new(legacyCommitteeDutyTrace)
	if err := legacy.UnmarshalSSZ(value); err != nil {
		return nil, err
	}
	return &traces.CommitteeDutyTrace{
		ConsensusTrace: traces.ConsensusTrace{
			Rounds:   convertLegacyRounds(legacy.Rounds),
			Decideds: convertLegacyDecideds(legacy.Decideds),
		},
		Slot:          phase0.Slot(legacy.Slot),
		Role:          spectypes.RoleCommittee,
		CommitteeID:   spectypes.CommitteeID(legacy.CommitteeID),
		OperatorIDs:   convertLegacyOperatorIDs(legacy.OperatorIDs),
		ProposalData:  legacy.ProposalData,
		SyncCommittee: convertLegacySignerData(legacy.SyncCommittee),
		Attester:      convertLegacySignerData(legacy.Attester),
	}, nil
}

func convertLegacySignerData(in []*legacySignerData) []*traces.SignerData {
	out := make([]*traces.SignerData, 0, len(in))
	for _, item := range in {
		if item == nil {
			continue
		}
		validatorIdx := make([]phase0.ValidatorIndex, len(item.ValidatorIdx))
		for i, idx := range item.ValidatorIdx {
			validatorIdx[i] = phase0.ValidatorIndex(idx)
		}
		out = append(out, &traces.SignerData{
			Signer:       item.Signer,
			ValidatorIdx: validatorIdx,
			ReceivedTime: item.ReceivedTime,
		})
	}
	return out
}

func convertLegacyOperatorIDs(in []uint64) []spectypes.OperatorID {
	out := make([]spectypes.OperatorID, len(in))
	copy(out, in)
	return out
}

func convertLegacyDecideds(in []*legacyDecidedTrace) []*traces.DecidedTrace {
	out := make([]*traces.DecidedTrace, 0, len(in))
	for _, item := range in {
		if item == nil {
			continue
		}
		signers := convertLegacyOperatorIDs(item.Signers)
		out = append(out, &traces.DecidedTrace{
			Round:        item.Round,
			BeaconRoot:   phase0.Root(item.BeaconRoot),
			Signers:      signers,
			ReceivedTime: item.ReceivedTime,
		})
	}
	return out
}

func convertLegacyQBFTTrace(in *legacyQBFTTrace) *traces.QBFTTrace {
	if in == nil {
		return nil
	}
	return &traces.QBFTTrace{
		Round:        in.Round,
		BeaconRoot:   phase0.Root(in.BeaconRoot),
		Signer:       in.Signer,
		ReceivedTime: in.ReceivedTime,
	}
}

func convertLegacyQBFTTraces(in []*legacyQBFTTrace) []*traces.QBFTTrace {
	out := make([]*traces.QBFTTrace, 0, len(in))
	for _, item := range in {
		if item == nil {
			continue
		}
		out = append(out, convertLegacyQBFTTrace(item))
	}
	return out
}

func convertLegacyRoundChange(in *legacyRoundChangeTrace) *traces.RoundChangeTrace {
	if in == nil {
		return nil
	}
	return &traces.RoundChangeTrace{
		QBFTTrace:       *convertLegacyQBFTTrace(&in.legacyQBFTTrace),
		PreparedRound:   in.PreparedRound,
		PrepareMessages: convertLegacyQBFTTraces(in.PrepareMessages),
	}
}

func convertLegacyRoundChanges(in []*legacyRoundChangeTrace) []*traces.RoundChangeTrace {
	out := make([]*traces.RoundChangeTrace, 0, len(in))
	for _, item := range in {
		if item == nil {
			continue
		}
		out = append(out, convertLegacyRoundChange(item))
	}
	return out
}

func convertLegacyProposalTrace(in *legacyProposalTrace) *traces.ProposalTrace {
	if in == nil {
		return nil
	}
	return &traces.ProposalTrace{
		QBFTTrace:       *convertLegacyQBFTTrace(&in.legacyQBFTTrace),
		RoundChanges:    convertLegacyRoundChanges(in.RoundChanges),
		PrepareMessages: convertLegacyQBFTTraces(in.PrepareMessages),
	}
}

func convertLegacyRoundTrace(in *legacyRoundTrace) *traces.RoundTrace {
	if in == nil {
		return nil
	}
	return &traces.RoundTrace{
		Proposer:      in.Proposer,
		ProposalTrace: convertLegacyProposalTrace(in.ProposalTrace),
		Prepares:      convertLegacyQBFTTraces(in.Prepares),
		Commits:       convertLegacyQBFTTraces(in.Commits),
		RoundChanges:  convertLegacyRoundChanges(in.RoundChanges),
	}
}

func convertLegacyRounds(in []*legacyRoundTrace) []*traces.RoundTrace {
	out := make([]*traces.RoundTrace, 0, len(in))
	for _, item := range in {
		if item == nil {
			continue
		}
		out = append(out, convertLegacyRoundTrace(item))
	}
	return out
}
