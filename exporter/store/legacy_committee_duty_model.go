package store

//go:generate go tool -modfile=../../tool.mod sszgen -path ./legacy_committee_duty_model.go --objs legacyCommitteeDutyTrace

// The types below freeze the committee duty trace schema from before the runner role was part of it, to decode
// legacy records (see decodeLegacyCommitteeDuty). Don't change them: they must keep matching the records on disk.

type legacyConsensusTrace struct {
	Rounds   []*legacyRoundTrace   `ssz-max:"15"`
	Decideds []*legacyDecidedTrace `ssz-max:"256"`
}

type legacyDecidedTrace struct {
	Round        uint64
	BeaconRoot   [32]byte `ssz-size:"32"`
	Signers      []uint64 `ssz-max:"13"`
	ReceivedTime uint64
}

type legacyRoundTrace struct {
	Proposer      uint64
	ProposalTrace *legacyProposalTrace

	Prepares     []*legacyQBFTTrace        `ssz-max:"13"`
	Commits      []*legacyQBFTTrace        `ssz-max:"13"`
	RoundChanges []*legacyRoundChangeTrace `ssz-max:"13"`
}

type legacyRoundChangeTrace struct {
	legacyQBFTTrace
	PreparedRound   uint64
	PrepareMessages []*legacyQBFTTrace `ssz-max:"13"`
}

type legacyProposalTrace struct {
	legacyQBFTTrace
	RoundChanges    []*legacyRoundChangeTrace `ssz-max:"13"`
	PrepareMessages []*legacyQBFTTrace        `ssz-max:"13"`
}

type legacyQBFTTrace struct {
	Round        uint64
	BeaconRoot   [32]byte `ssz-size:"32"`
	Signer       uint64
	ReceivedTime uint64
}

type legacySignerData struct {
	Signer       uint64
	ValidatorIdx []uint64 `ssz-max:"3000"`
	ReceivedTime uint64
}

// legacyCommitteeDutyTrace is a committee duty trace as stored before the runner role was part of the schema:
// every legacy trace is a RoleCommittee one.
type legacyCommitteeDutyTrace struct {
	legacyConsensusTrace

	Slot uint64

	CommitteeID [32]byte `ssz-size:"32"`
	OperatorIDs []uint64 `ssz-max:"13"`

	ProposalData []byte `ssz-max:"4194532"`

	SyncCommittee []*legacySignerData `ssz-max:"1512"`
	Attester      []*legacySignerData `ssz-max:"1512"`
}
