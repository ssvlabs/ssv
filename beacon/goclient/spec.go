package goclient

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	client "github.com/attestantio/go-eth2-client"
	"github.com/attestantio/go-eth2-client/api"
	eth2clienthttp "github.com/attestantio/go-eth2-client/http"
	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability/log/fields"
)

const (
	DefaultSlotDuration                         = 12 * time.Second
	DefaultSlotsPerEpoch                        = uint64(32)
	DefaultEpochsPerSyncCommitteePeriod         = uint64(256)
	DefaultSyncCommitteeSize                    = uint64(512)
	DefaultSyncCommitteeSubnetCount             = uint64(4)
	DefaultTargetAggregatorsPerSyncSubcommittee = uint64(16)
	DefaultTargetAggregatorsPerCommittee        = uint64(16)
)

// BeaconConfig returns the network Beacon configuration. This method must be called only after GoClient
// is initialized (gc.beaconConfig is set) since it returns nil otherwise.
func (gc *GoClient) BeaconConfig() *networkconfig.Beacon {
	return gc.getBeaconConfig()
}

func (gc *GoClient) fetchNodeVersion(ctx context.Context, client *eth2clienthttp.Service) (string, error) {
	start := time.Now()
	nodeVersionResp, err := client.NodeVersion(ctx, &api.NodeVersionOpts{})
	recordRequest(ctx, gc.log, "NodeVersion", client, http.MethodGet, false, time.Since(start), err)
	if err != nil {
		return "", errSingleClient(fmt.Errorf("fetch node version response: %w", err), client.Address(), "NodeVersion")
	}
	if nodeVersionResp == nil {
		return "", errSingleClient(fmt.Errorf("node version response is nil"), client.Address(), "NodeVersion")
	}
	if nodeVersionResp.Data == "" {
		return "", errSingleClient(fmt.Errorf("node version response data is empty"), client.Address(), "NodeVersion")
	}

	return nodeVersionResp.Data, nil
}

func (gc *GoClient) specForClient(ctx context.Context, provider client.Service) (map[string]any, error) {
	start := time.Now()
	specResponse, err := provider.(client.SpecProvider).Spec(ctx, &api.SpecOpts{})
	recordRequest(ctx, gc.log, "Spec", provider, http.MethodGet, false, time.Since(start), err)
	if err != nil {
		return nil, errSingleClient(fmt.Errorf("fetch spec response: %w", err), provider.Address(), "Spec")
	}
	if err := checkMapResponse(specResponse, "spec"); err != nil {
		return nil, errSingleClient(err, provider.Address(), "Spec")
	}

	return specResponse.Data, nil
}

// fetchBeaconConfig reads a client's beacon config: when the client activates, to offer it for the node's config at
// startup and check the client against the node's (applyBeaconConfig), and on the periodic fork-schedule recheck
// (recheckForkSchedules).
func (gc *GoClient) fetchBeaconConfig(ctx context.Context, provider client.Service) (*networkconfig.Beacon, error) {
	specResponse, err := gc.specForClient(ctx, provider)
	if err != nil {
		return nil, fmt.Errorf("fetch spec: %w", err)
	}

	// types of most values are already cast: https://github.com/attestantio/go-eth2-client/blob/v0.21.7/http/spec.go#L78

	networkName, err := get[string](specResponse, "CONFIG_NAME")
	if err != nil {
		return nil, fmt.Errorf("get CONFIG_NAME: %w", err)
	}

	slotDuration, err := get[time.Duration](specResponse, "SECONDS_PER_SLOT")
	if err != nil {
		gc.log.Debug("could not get extract parameter from beacon node response, using default value",
			zap.Error(err),
			zap.String("parameter", "SECONDS_PER_SLOT"),
			zap.Any("default_value", DefaultSlotDuration))

		slotDuration = DefaultSlotDuration
	}

	slotsPerEpoch, err := get[uint64](specResponse, "SLOTS_PER_EPOCH")
	if err != nil {
		gc.log.Debug("could not get extract parameter from beacon node response, using default value",
			zap.Error(err),
			zap.String("parameter", "SLOTS_PER_EPOCH"),
			zap.Any("default_value", DefaultSlotsPerEpoch))

		slotsPerEpoch = DefaultSlotsPerEpoch
	}

	epochsPerSyncCommitteePeriod, err := get[uint64](specResponse, "EPOCHS_PER_SYNC_COMMITTEE_PERIOD")
	if err != nil {
		gc.log.Debug("could not get extract parameter from beacon node response, using default value",
			zap.Error(err),
			zap.String("parameter", "EPOCHS_PER_SYNC_COMMITTEE_PERIOD"),
			zap.Any("default_value", DefaultEpochsPerSyncCommitteePeriod))

		epochsPerSyncCommitteePeriod = DefaultEpochsPerSyncCommitteePeriod
	}

	syncCommitteeSize, err := get[uint64](specResponse, "SYNC_COMMITTEE_SIZE")
	if err != nil {
		gc.log.Debug("could not get extract parameter from beacon node response, using default value",
			zap.Error(err),
			zap.String("parameter", "SYNC_COMMITTEE_SIZE"),
			zap.Any("default_value", DefaultSyncCommitteeSize))

		syncCommitteeSize = DefaultSyncCommitteeSize
	}

	targetAggregatorsPerCommittee, err := get[uint64](specResponse, "TARGET_AGGREGATORS_PER_COMMITTEE")
	if err != nil {
		gc.log.Debug("could not get extract parameter from beacon node response, using default value",
			zap.Error(err),
			zap.String("parameter", "TARGET_AGGREGATORS_PER_COMMITTEE"),
			zap.Any("default_value", DefaultTargetAggregatorsPerCommittee))

		targetAggregatorsPerCommittee = DefaultTargetAggregatorsPerCommittee
	}

	targetAggregatorsPerSyncSubcommittee, err := get[uint64](specResponse, "TARGET_AGGREGATORS_PER_SYNC_SUBCOMMITTEE")
	if err != nil {
		gc.log.Debug("could not get extract parameter from beacon node response, using default value",
			zap.Error(err),
			zap.String("parameter", "TARGET_AGGREGATORS_PER_SYNC_SUBCOMMITTEE"),
			zap.Any("default_value", DefaultTargetAggregatorsPerSyncSubcommittee))

		targetAggregatorsPerSyncSubcommittee = DefaultTargetAggregatorsPerSyncSubcommittee
	}

	syncCommitteeSubnetCount, err := get[uint64](specResponse, "SYNC_COMMITTEE_SUBNET_COUNT")
	if err != nil {
		gc.log.Debug("could not get extract parameter from beacon node response, using default value",
			zap.Error(err),
			zap.String("parameter", "SYNC_COMMITTEE_SUBNET_COUNT"),
			zap.Any("default_value", DefaultSyncCommitteeSubnetCount))

		syncCommitteeSubnetCount = DefaultSyncCommitteeSubnetCount
	}

	forkData, err := gc.getForkData(specResponse)
	if err != nil {
		return nil, fmt.Errorf("extract fork data: %w", err)
	}

	gen, err := gc.genesisForClient(ctx, provider)
	if err != nil {
		return nil, fmt.Errorf("fetch genesis: %w", err)
	}

	// A malformed schedule must not stop the node: it is only the default for proposer preferences. This client's
	// schedule is dropped; the node may still take one from another client (chooseGasLimitSchedule), and without
	// any, proposer preferences use the configured or default gas limit. The schedule-difference check
	// (logGasLimitScheduleMismatch) still flags a client whose schedule parses differently from the node's.
	gasLimitSchedule, err := parseGasLimitSchedule(specResponse)
	gc.reportMalformedGasLimitSchedule(provider, err)
	if err != nil {
		gasLimitSchedule = nil
	}

	beaconConfig := &networkconfig.Beacon{
		Name:                                 networkName,
		SlotDuration:                         slotDuration,
		SlotsPerEpoch:                        slotsPerEpoch,
		EpochsPerSyncCommitteePeriod:         epochsPerSyncCommitteePeriod,
		SyncCommitteeSize:                    syncCommitteeSize,
		SyncCommitteeSubnetCount:             syncCommitteeSubnetCount,
		TargetAggregatorsPerSyncSubcommittee: targetAggregatorsPerSyncSubcommittee,
		TargetAggregatorsPerCommittee:        targetAggregatorsPerCommittee,
		GenesisForkVersion:                   gen.GenesisForkVersion,
		GenesisTime:                          gen.GenesisTime,
		GenesisValidatorsRoot:                gen.GenesisValidatorsRoot,
		Forks:                                forkData,
		GasLimitSchedule:                     gasLimitSchedule,
	}

	return beaconConfig, nil
}

// reportMalformedGasLimitSchedule logs a client's GAS_LIMIT_SCHEDULE parse error, once per client and distinct error
// (fetchBeaconConfig runs on every activation and every fork-schedule recheck), and forgets the client once its
// schedule parses. An error, not a warning: the whole schedule is dropped (it is all-or-nothing, as the consensus
// specs say duplicate epochs MUST NOT exist), which changes the gas limit the operator signs in proposer preferences.
func (gc *GoClient) reportMalformedGasLimitSchedule(provider client.Service, err error) {
	gc.malformedGasLimitScheduleMu.Lock()
	if err == nil {
		delete(gc.malformedGasLimitSchedules, provider)
		gc.malformedGasLimitScheduleMu.Unlock()
		return
	}
	if gc.malformedGasLimitSchedules[provider] == err.Error() {
		gc.malformedGasLimitScheduleMu.Unlock()
		return
	}
	if gc.malformedGasLimitSchedules == nil {
		gc.malformedGasLimitSchedules = make(map[client.Service]string)
	}
	gc.malformedGasLimitSchedules[provider] = err.Error()
	gc.malformedGasLimitScheduleMu.Unlock()

	gc.logGasLimitScheduleProblem("beacon node serves a malformed GAS_LIMIT_SCHEDULE: this client's schedule is "+
		"ignored, all of it; the node takes its schedule from another client that serves a valid one, and if none "+
		"does, proposer preferences target the configured gas limit (ExperimentalGasLimit) or else the default one "+
		"instead of the scheduled one, so the cluster may miss quorum on proposer preferences if other operators' "+
		"beacon nodes serve a valid schedule; fix or upgrade the beacon node",
		fields.Address(provider.Address()), zap.Error(err))
}

// gasLimitScheduleKey is the EIP-8261 beacon config key: a list of {EPOCH, GAS_LIMIT} objects, possibly empty or
// absent.
const gasLimitScheduleKey = "GAS_LIMIT_SCHEDULE"

// parseGasLimitSchedule reads GAS_LIMIT_SCHEDULE from a go-eth2-client spec map, where a JSON list of objects
// arrives as []any of map[string]any, and each decimal-string value already converted to uint64 (go-eth2-client
// http/spec.go parseSpecArray/parseSpecString); numeric JSON values arrive as float64 and unconverted strings are
// accepted too. An absent, null or empty value is no schedule (nil, no error).
func parseGasLimitSchedule(specResponse map[string]any) ([]networkconfig.GasLimitScheduleEntry, error) {
	raw, ok := specResponse[gasLimitScheduleKey]
	if !ok || raw == nil {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%s of type %T is not a list", gasLimitScheduleKey, raw)
	}
	entries := make([]networkconfig.GasLimitScheduleEntry, 0, len(list))
	for i, item := range list {
		obj, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("entry %d of type %T is not an object", i, item)
		}
		epoch, err := specUint64Field(obj, "EPOCH")
		if err != nil {
			return nil, fmt.Errorf("entry %d: %w", i, err)
		}
		gasLimit, err := specUint64Field(obj, "GAS_LIMIT")
		if err != nil {
			return nil, fmt.Errorf("entry %d: %w", i, err)
		}
		entries = append(entries, networkconfig.GasLimitScheduleEntry{Epoch: phase0.Epoch(epoch), GasLimit: gasLimit})
	}
	return networkconfig.NewGasLimitSchedule(entries)
}

// maxExactFloat64Int is 2^53: integers above it don't all round-trip through a float64.
const maxExactFloat64Int = 1 << 53

// specUint64Field reads an unsigned integer field of a spec object, matching its key case-insensitively.
func specUint64Field(obj map[string]any, key string) (uint64, error) {
	var (
		raw   any
		found bool
	)
	for k, v := range obj {
		if strings.EqualFold(k, key) {
			if found {
				return 0, fmt.Errorf("%s given more than once", key)
			}
			raw, found = v, true
		}
	}
	if !found {
		return 0, fmt.Errorf("missing %s", key)
	}
	switch v := raw.(type) {
	case uint64:
		return v, nil
	case float64:
		if v < 0 || v > maxExactFloat64Int || v != math.Trunc(v) {
			return 0, fmt.Errorf("%s %v is not an exact unsigned integer", key, v)
		}
		return uint64(v), nil
	case string:
		parsed, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%s %q is not a decimal unsigned integer", key, v)
		}
		return parsed, nil
	default:
		return 0, fmt.Errorf("%s of type %T is not an unsigned integer", key, raw)
	}
}

func (gc *GoClient) getForkData(specResponse map[string]any) (map[spec.DataVersion]phase0.Fork, error) {
	getForkEpoch := func(key string, required bool) (phase0.Epoch, error) {
		raw, ok := specResponse[key]
		if !ok {
			if required {
				return 0, fmt.Errorf("%s is not known by chain", key)
			}
			return FarFutureEpoch, nil
		}
		forkVal, ok := raw.(uint64)
		if !ok {
			return 0, fmt.Errorf("failed to decode %s", key)
		}
		return phase0.Epoch(forkVal), nil
	}

	getForkVersion := func(key string) (phase0.Version, error) {
		raw, ok := specResponse[key]
		if !ok {
			return phase0.Version{}, fmt.Errorf("%s is not known by chain", key)
		}
		versionVal, ok := raw.(phase0.Version)
		if !ok {
			return phase0.Version{}, fmt.Errorf("failed to decode %s", key)
		}
		return versionVal, nil
	}

	genesisForkVersion, err := getForkVersion("GENESIS_FORK_VERSION")
	if err != nil {
		return nil, err
	}
	altairEpoch, err := getForkEpoch("ALTAIR_FORK_EPOCH", true)
	if err != nil {
		return nil, err
	}
	altairForkVersion, err := getForkVersion("ALTAIR_FORK_VERSION")
	if err != nil {
		return nil, err
	}
	bellatrixEpoch, err := getForkEpoch("BELLATRIX_FORK_EPOCH", true)
	if err != nil {
		return nil, err
	}
	bellatrixForkVersion, err := getForkVersion("BELLATRIX_FORK_VERSION")
	if err != nil {
		return nil, err
	}
	capellaEpoch, err := getForkEpoch("CAPELLA_FORK_EPOCH", true)
	if err != nil {
		return nil, err
	}
	capellaForkVersion, err := getForkVersion("CAPELLA_FORK_VERSION")
	if err != nil {
		return nil, err
	}
	denebEpoch, err := getForkEpoch("DENEB_FORK_EPOCH", true)
	if err != nil {
		return nil, err
	}
	denebForkVersion, err := getForkVersion("DENEB_FORK_VERSION")
	if err != nil {
		return nil, err
	}
	electraEpoch, err := getForkEpoch("ELECTRA_FORK_EPOCH", true)
	if err != nil {
		return nil, err
	}
	electraForkVersion, err := getForkVersion("ELECTRA_FORK_VERSION")
	if err != nil {
		return nil, err
	}
	fuluEpoch, err := getForkEpoch("FULU_FORK_EPOCH", true)
	if err != nil {
		return nil, err
	}

	// GLOAS_FORK_EPOCH is optional, unlike every earlier fork's epoch: a beacon node that predates
	// Gloas keeps serving the node, and its Gloas entry stands for "not scheduled" (far-future epoch,
	// zero version) — the same answer a node that knows the fork but has not scheduled it gives. Two
	// clients that disagree on whether the fork is scheduled are the same network at different
	// configuration versions: AssertSame reports it as a networkconfig.ForkScheduleLagError, and
	// reportForkScheduleLag says which side has to move (recheckForkSchedules keeps looking, since the
	// node's own schedule is fixed at start).
	gloasEpoch, err := getForkEpoch("GLOAS_FORK_EPOCH", false)
	if err != nil {
		return nil, err
	}

	// Only get fork version if the fork is scheduled (not FarFutureEpoch)
	var fuluForkVersion phase0.Version
	if fuluEpoch != FarFutureEpoch {
		fuluForkVersion, err = getForkVersion("FULU_FORK_VERSION")
		if err != nil {
			return nil, err
		}
	}

	var gloasForkVersion phase0.Version
	if gloasEpoch != FarFutureEpoch {
		gloasForkVersion, err = getForkVersion("GLOAS_FORK_VERSION")
		if err != nil {
			return nil, err
		}
	}

	if gloasEpoch == FarFutureEpoch {
		gc.log.Debug("Gloas (ePBS) fork not scheduled by the beacon node")
	} else {
		gc.log.Info("Gloas (ePBS) fork scheduled", zap.Uint64("epoch", uint64(gloasEpoch)))
	}

	forkEpochs := map[spec.DataVersion]phase0.Fork{
		spec.DataVersionPhase0: {
			PreviousVersion: genesisForkVersion,
			CurrentVersion:  genesisForkVersion,
			Epoch:           0,
		},
		spec.DataVersionAltair: {
			PreviousVersion: genesisForkVersion,
			CurrentVersion:  altairForkVersion,
			Epoch:           altairEpoch,
		},
		spec.DataVersionBellatrix: {
			PreviousVersion: altairForkVersion,
			CurrentVersion:  bellatrixForkVersion,
			Epoch:           bellatrixEpoch,
		},
		spec.DataVersionCapella: {
			PreviousVersion: bellatrixForkVersion,
			CurrentVersion:  capellaForkVersion,
			Epoch:           capellaEpoch,
		},
		spec.DataVersionDeneb: {
			PreviousVersion: capellaForkVersion,
			CurrentVersion:  denebForkVersion,
			Epoch:           denebEpoch,
		},
		spec.DataVersionElectra: {
			PreviousVersion: denebForkVersion,
			CurrentVersion:  electraForkVersion,
			Epoch:           electraEpoch,
		},
		spec.DataVersionFulu: {
			PreviousVersion: electraForkVersion,
			CurrentVersion:  fuluForkVersion,
			Epoch:           fuluEpoch,
		},
		networkconfig.DataVersionGloas: {
			PreviousVersion: fuluForkVersion,
			CurrentVersion:  gloasForkVersion,
			Epoch:           gloasEpoch,
		},
	}

	return forkEpochs, nil
}

func get[T any](response map[string]any, key string) (T, error) {
	var zero T

	val, ok := response[key]
	if !ok {
		return zero, fmt.Errorf("missing key '%s' in response", key)
	}

	switch t := val.(type) {
	case T:
		return t, nil
	default:
		return zero, fmt.Errorf("key %s of type '%T' cannot be converted to '%T'", key, val, zero)
	}
}
