package types

import (
	"fmt"

	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/electra"
	eth2gloas "github.com/attestantio/go-eth2-client/spec/gloas"
	"github.com/attestantio/go-eth2-client/spec/phase0"

	spectypes "github.com/ssvlabs/ssv-spec/types"
)

// GetAggregateAndProof decodes the aggregate-and-proof payload carried in a (legacy, pre-AggregatorCommittee)
// aggregator duty's ProposerConsensusData.DataSSZ. It is a Deprecated compat shim: v1.2.3 ssv-spec removed
// ValidatorConsensusData.GetAggregateAndProof() in favor of the batched AggregatorCommitteeConsensusData.
func GetAggregateAndProof(cd *spectypes.ProposerConsensusData) (*spec.VersionedAggregateAndProof, spectypes.HashRoot, error) {
	switch cd.Version {
	case spec.DataVersionPhase0:
		ret := &phase0.AggregateAndProof{}
		if err := ret.UnmarshalSSZ(cd.DataSSZ); err != nil {
			return nil, nil, spectypes.WrapError(spectypes.UnmarshalSSZErrorCode, fmt.Errorf("could not unmarshal ssz: %w", err))
		}

		return &spec.VersionedAggregateAndProof{Version: cd.Version, Phase0: ret}, ret, nil
	case spec.DataVersionAltair:
		ret := &phase0.AggregateAndProof{}
		if err := ret.UnmarshalSSZ(cd.DataSSZ); err != nil {
			return nil, nil, spectypes.WrapError(spectypes.UnmarshalSSZErrorCode, fmt.Errorf("could not unmarshal ssz: %w", err))
		}

		return &spec.VersionedAggregateAndProof{Version: cd.Version, Altair: ret}, ret, nil
	case spec.DataVersionBellatrix:
		ret := &phase0.AggregateAndProof{}
		if err := ret.UnmarshalSSZ(cd.DataSSZ); err != nil {
			return nil, nil, spectypes.WrapError(spectypes.UnmarshalSSZErrorCode, fmt.Errorf("could not unmarshal ssz: %w", err))
		}

		return &spec.VersionedAggregateAndProof{Version: cd.Version, Bellatrix: ret}, ret, nil
	case spec.DataVersionCapella:
		ret := &phase0.AggregateAndProof{}
		if err := ret.UnmarshalSSZ(cd.DataSSZ); err != nil {
			return nil, nil, spectypes.WrapError(spectypes.UnmarshalSSZErrorCode, fmt.Errorf("could not unmarshal ssz: %w", err))
		}

		return &spec.VersionedAggregateAndProof{Version: cd.Version, Capella: ret}, ret, nil
	case spec.DataVersionDeneb:
		ret := &phase0.AggregateAndProof{}
		if err := ret.UnmarshalSSZ(cd.DataSSZ); err != nil {
			return nil, nil, spectypes.WrapError(spectypes.UnmarshalSSZErrorCode, fmt.Errorf("could not unmarshal ssz: %w", err))
		}

		return &spec.VersionedAggregateAndProof{Version: cd.Version, Deneb: ret}, ret, nil
	case spec.DataVersionElectra:
		ret := &electra.AggregateAndProof{}
		if err := ret.UnmarshalSSZ(cd.DataSSZ); err != nil {
			return nil, nil, spectypes.WrapError(spectypes.UnmarshalSSZErrorCode, fmt.Errorf("could not unmarshal ssz: %w", err))
		}

		return &spec.VersionedAggregateAndProof{Version: cd.Version, Electra: ret}, ret, nil
	case spec.DataVersionFulu:
		ret := &electra.AggregateAndProof{}
		if err := ret.UnmarshalSSZ(cd.DataSSZ); err != nil {
			return nil, nil, spectypes.WrapError(spectypes.UnmarshalSSZErrorCode, fmt.Errorf("could not unmarshal ssz: %w", err))
		}

		return &spec.VersionedAggregateAndProof{Version: cd.Version, Fulu: ret}, ret, nil
	case spec.DataVersionGloas:
		// Decode into the Gloas container: same bytes as Electra's, different hash tree root (#3009).
		ret := &eth2gloas.AggregateAndProof{}
		if err := ret.UnmarshalSSZ(cd.DataSSZ); err != nil {
			return nil, nil, spectypes.WrapError(spectypes.UnmarshalSSZErrorCode, fmt.Errorf("could not unmarshal ssz: %w", err))
		}

		return &spec.VersionedAggregateAndProof{Version: cd.Version, Gloas: ret}, ret, nil
	default:
		return nil, nil, fmt.Errorf("unknown aggregate and proof version %d", cd.Version)
	}
}

// AggregateAndProofFork returns the fork that introduced the container GetAggregateAndProof decodes the version's
// aggregate-and-proof as: Phase0 before Electra, Electra for Electra and Fulu, and Gloas for Gloas.
func AggregateAndProofFork(version spec.DataVersion) spec.DataVersion {
	switch {
	case version >= spec.DataVersionGloas:
		return spec.DataVersionGloas
	case version >= spec.DataVersionElectra:
		return spec.DataVersionElectra
	default:
		return spec.DataVersionPhase0
	}
}

// GetAggregatorIndexAndData returns the aggregator index of an aggregator duty's aggregate-and-proof and the data of the
// attestation it aggregates.
func GetAggregatorIndexAndData(cd *spectypes.ProposerConsensusData) (phase0.ValidatorIndex, *phase0.AttestationData, error) {
	_, aggregateAndProof, err := GetAggregateAndProof(cd)
	if err != nil {
		return 0, nil, err
	}
	switch aggregateAndProof := aggregateAndProof.(type) {
	case *phase0.AggregateAndProof:
		return aggregateAndProof.AggregatorIndex, aggregateAndProof.Aggregate.Data, nil
	case *electra.AggregateAndProof:
		return aggregateAndProof.AggregatorIndex, aggregateAndProof.Aggregate.Data, nil
	case *eth2gloas.AggregateAndProof:
		return aggregateAndProof.AggregatorIndex, aggregateAndProof.Aggregate.Data, nil
	default:
		return 0, nil, fmt.Errorf("unexpected aggregate and proof type %T", aggregateAndProof)
	}
}

// GetSyncCommitteeContributions decodes the sync-committee-contribution payload carried in a (legacy,
// pre-AggregatorCommittee) sync committee contribution duty's ProposerConsensusData.DataSSZ.
// It is a Deprecated compat shim: v1.2.3 ssv-spec removed ValidatorConsensusData.GetSyncCommitteeContributions()
// in favor of the batched AggregatorCommitteeConsensusData.
func GetSyncCommitteeContributions(cd *spectypes.ProposerConsensusData) (spectypes.Contributions, error) {
	ret := spectypes.Contributions{}
	if err := ret.UnmarshalSSZ(cd.DataSSZ); err != nil {
		return nil, spectypes.WrapError(spectypes.UnmarshalSSZErrorCode, fmt.Errorf("could not unmarshal ssz: %w", err))
	}
	return ret, nil
}

// ValidateConsensusData validates duty-specific consensus data and returns spec-style errors.
// Deprecated compat shim: v1.2.3 ssv-spec's ProposerConsensusData.Validate() only accepts BNRoleProposer
// duties, since aggregator/sync-committee-contribution consensus data now lives on the batched
// AggregatorCommitteeConsensusData. This shim restores the pre-AggregatorCommittee per-role validation.
func ValidateConsensusData(cd *spectypes.ProposerConsensusData) error {
	switch cd.Duty.Type {
	case spectypes.BNRoleProposer:
		if _, _, err := PreGloasBlockData(cd); err != nil {
			return spectypes.NewError(spectypes.QBFTValueInvalidErrorCode, "invalid value")
		}
	case spectypes.BNRoleAggregator:
		if _, _, err := GetAggregateAndProof(cd); err != nil {
			return spectypes.NewError(spectypes.QBFTValueInvalidErrorCode, "invalid value")
		}
	case spectypes.BNRoleSyncCommitteeContribution:
		if _, err := GetSyncCommitteeContributions(cd); err != nil {
			return spectypes.NewError(spectypes.QBFTValueInvalidErrorCode, "invalid value")
		}
	case BNRoleValidatorRegistration:
		return spectypes.NewError(ValidatorRegistrationNoConsensusPhaseErrorCode, "validator registration has no consensus data")
	case spectypes.BNRoleVoluntaryExit:
		return spectypes.NewError(spectypes.ValidatorExitNoConsensusPhaseErrorCode, "voluntary exit has no consensus data")
	default:
		return spectypes.NewError(spectypes.UnknownDutyRoleDataErrorCode, "unknown duty role")
	}
	return nil
}
