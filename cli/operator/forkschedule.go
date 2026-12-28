package operator

import (
	"context"
	"fmt"
	"math/big"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/networkconfig"
	operatorstorage "github.com/ssvlabs/ssv/operator/storage"
)

// blockHeaders reads block headers by number from the EL.
type blockHeaders interface {
	HeaderByNumber(ctx context.Context, number *big.Int) (*ethtypes.Header, error)
}

// ensureRegistryForkSchedule makes sure the registry was synced under the configured SSV Glamsterdam
// fork schedule, and records that schedule. A registry synced under a schedule that gives another
// verdict than the configured one on a block it has processed is stale: with dropStale its data is
// dropped, so that the event sync builds it again from the first block, and without it the call fails.
//
// The node calls it twice. First with dropStale, before anything has read the registry or the key
// manager's wallet. Only the registry and its share accounts are dropped
// (operatorstorage.DropRegistryData): the rest of the database, such as slashing protection records, the
// p2p key and an exporter's duty history, isn't stale and stays. Then without dropStale right before the
// event sync, where nothing is left to do unless the first call was skipped, and where dropping would
// leave components holding what they read from the registry.
//
// The registry records its schedule with every processed block (operatorstorage.RegistryForkSchedule).
// Blocks processed by a version without the record, which includes every database from before it,
// were processed with the fork unscheduled. Two schedules give the same verdict on every block before
// the earlier of their fork starts (an unscheduled fork starts at infinity), and block timestamps
// increase with the block number, so a span of blocks processed under another schedule is harmless
// exactly when its last block is before both fork starts. That takes the last block's timestamp from
// the EL, and only when the schedule differs: a node whose schedule didn't change makes no request.
// A span past the fork start is treated as stale whether or not it holds a registration: the check
// doesn't look for one.
//
// A fresh database, and one in local-events mode (whose events have no block and are always before
// the fork), has no processed block and just records the configured schedule.
func ensureRegistryForkSchedule(
	ctx context.Context,
	logger *zap.Logger,
	network *networkconfig.Network,
	nodeStorage operatorstorage.Storage,
	headers blockHeaders,
	dropStale bool,
) error {
	// A drop that an earlier start began and didn't finish: what is left of the registry is unusable.
	pending, err := nodeStorage.RegistryDropPending()
	if err != nil {
		return fmt.Errorf("could not check for an unfinished registry drop: %w", err)
	}
	if pending {
		if !dropStale {
			return fmt.Errorf("a drop of the registry data didn't finish: the registry must be dropped and synced again from scratch")
		}
		logger.Warn("a drop of the registry data didn't finish, dropping it again; the registry is synced from scratch")
		if err := nodeStorage.DropRegistryData(); err != nil {
			return fmt.Errorf("could not drop the registry data: %w", err)
		}
	}

	lastProcessed, found, err := nodeStorage.GetLastProcessedBlock(nil)
	if err != nil {
		return fmt.Errorf("could not get last processed block: %w", err)
	}
	var last uint64
	if found && lastProcessed != nil {
		last = lastProcessed.Uint64()
	}
	stored, storedFound, err := nodeStorage.GetRegistryForkSchedule(nil)
	if err != nil {
		return fmt.Errorf("could not get the registry's fork schedule: %w", err)
	}
	configured := operatorstorage.NewRegistryForkSchedule(network, last)

	// The processed blocks, as spans by the schedule they were processed under.
	type span struct {
		upTo     uint64
		schedule *operatorstorage.RegistryForkSchedule
	}
	var spans []span
	var recorded uint64
	if storedFound {
		recorded = min(stored.LastProcessedBlock, last)
		if recorded > 0 {
			spans = append(spans, span{upTo: recorded, schedule: stored})
		}
	}
	if last > recorded {
		spans = append(spans, span{upTo: last, schedule: &operatorstorage.RegistryForkSchedule{}})
	}

	previous := "none"
	if storedFound {
		previous = fmt.Sprintf("glamsterdam %s up to block %d", describeFork(stored.GlamsterdamEpoch), stored.LastProcessedBlock)
	}

	for _, sp := range spans {
		if sp.schedule.SameSchedule(configured) {
			continue
		}
		ts, err := blockTimestampByNumber(ctx, headers, sp.upTo)
		if err != nil {
			return fmt.Errorf("could not check the registry's Glamsterdam fork schedule: %w", err)
		}
		if !glamsterdamActiveAt(network, sp.schedule.GlamsterdamEpoch, ts) && !glamsterdamActiveAt(network, configured.GlamsterdamEpoch, ts) {
			continue
		}
		// At least one of the two is active, so the earlier fork is scheduled.
		boundary := *earlierFork(sp.schedule.GlamsterdamEpoch, configured.GlamsterdamEpoch)
		if !dropStale {
			return fmt.Errorf("the registry was synced under another SSV Glamsterdam fork schedule: "+
				"blocks up to %d were processed with the fork %s, the node is configured with the fork %s, "+
				"and block %d (timestamp %d) is at or after the start of epoch %d, from which the two schedules "+
				"can give different verdicts on validator registrations. The registry data must be dropped "+
				"and synced again from scratch",
				sp.upTo, describeFork(sp.schedule.GlamsterdamEpoch), describeFork(configured.GlamsterdamEpoch),
				sp.upTo, ts, boundary)
		}
		logger.Warn("the registry was synced under another SSV Glamsterdam fork schedule, which can give "+
			"different verdicts on validator registrations: dropping the registry data, including the share "+
			"keys in the database, and syncing it again from scratch. The node runs no duties until the sync is "+
			"done. Nothing else in the database is dropped (slashing protection records, the p2p key and an "+
			"exporter's duty history stay)",
			zap.Uint64("processed_up_to_block", sp.upTo),
			zap.Uint64("block_timestamp", ts),
			zap.String("processed_with_glamsterdam_fork", describeFork(sp.schedule.GlamsterdamEpoch)),
			zap.String("configured_glamsterdam_fork", describeFork(configured.GlamsterdamEpoch)),
			zap.Uint64("schedules_differ_from_epoch", uint64(boundary)),
			zap.Uint64("last_processed_block", last))
		if err := nodeStorage.DropRegistryData(); err != nil {
			return fmt.Errorf("could not drop the registry data: %w", err)
		}
		// Nothing is processed any more: record the configured schedule as for a fresh database.
		last, storedFound = 0, false
		configured = operatorstorage.NewRegistryForkSchedule(network, 0)
		break
	}

	if storedFound && stored.SameSchedule(configured) && stored.LastProcessedBlock == last {
		return nil
	}
	if err := nodeStorage.SaveRegistryForkSchedule(nil, configured); err != nil {
		return fmt.Errorf("could not save the registry's fork schedule: %w", err)
	}
	logger.Info("recorded the registry's fork schedule",
		zap.String("previous", previous),
		zap.String("glamsterdam_fork", describeFork(configured.GlamsterdamEpoch)),
		zap.Uint64("last_processed_block", last))
	return nil
}

// blockTimestampByNumber returns the timestamp of block number from the EL.
func blockTimestampByNumber(ctx context.Context, headers blockHeaders, number uint64) (uint64, error) {
	header, err := headers.HeaderByNumber(ctx, new(big.Int).SetUint64(number))
	if err != nil {
		return 0, fmt.Errorf("could not get block %d: %w", number, err)
	}
	if header == nil || header.Number == nil || !header.Number.IsUint64() || header.Number.Uint64() != number {
		return 0, fmt.Errorf("EL returned another header for block %d", number)
	}
	return header.Time, nil
}

// glamsterdamActiveAt reports whether the Glamsterdam fork at epoch (nil: unscheduled) is active for a
// block with timestamp ts on network, by the rule the event handler applies.
func glamsterdamActiveAt(network *networkconfig.Network, epoch *phase0.Epoch, ts uint64) bool {
	if epoch == nil {
		return false
	}
	ssv := *network.SSV
	ssv.Forks.Glamsterdam = &networkconfig.GlamsterdamFork{Epoch: *epoch}
	n := *network
	n.SSV = &ssv
	return n.SharePoPAtBlockTime(ts)
}

// earlierFork returns the earlier of two fork epochs, nil being unscheduled.
func earlierFork(a, b *phase0.Epoch) *phase0.Epoch {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case *a <= *b:
		return a
	default:
		return b
	}
}

func describeFork(epoch *phase0.Epoch) string {
	if epoch == nil {
		return "unscheduled"
	}
	return fmt.Sprintf("at epoch %d", *epoch)
}
