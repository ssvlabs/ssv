package networkconfig

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectypes "github.com/ssvlabs/ssv-spec/types"
)

type Network struct {
	*Beacon
	*SSV
}

func (n Network) String() string {
	jsonBytes, err := json.Marshal(n)
	if err != nil {
		panic(err)
	}

	return string(jsonBytes)
}

// storageCompatToken is the suffix baked into StorageName. It is an opaque
// storage-compatibility token, not a statement of the network's current fork:
// changing it makes every existing node fail startup with a config-lock mismatch
// until the DB is removed. A change to the stored data layout is normally handled
// by a migration instead — migrations run before the config-lock check and upgrade
// data in place with this token untouched (e.g. the gob→ssz share re-encoding).
// Bump the token only as the escape hatch for when old data is unrecoverable and
// a deliberate, coordinated network-wide resync is intended. The Boole fork keeps
// the schema dual-fork-aware on the same DB, so the historical "alan" value stays.
const storageCompatToken = "alan"

const boolePriorWindowEpochs = phase0.Epoch(1) // epochs before Boole to subscribe to both topic sets

// booleSubsequentWindowLateSlots is the lateness margin kept on top of a full epoch when deciding
// how long to keep the Alan topic set subscribed after the fork. It mirrors
// message/validation.LateSlotAllowance: a message for a pre-fork slot stays valid for maxStoredSlots
// (SlotsPerEpoch + LateSlotAllowance) slots, so the last pre-fork slots' committee-duty traffic
// (decided and post-consensus messages, published on the Alan topic keyed by their pre-fork slot)
// can legitimately arrive well after the fork. The Alan topics must remain subscribed at least that
// long or those messages are dropped by the subscription filter before validation ever sees them.
const booleSubsequentWindowLateSlots = phase0.Slot(2)

// MinSeedLookahead is the consensus specs' MIN_SEED_LOOKAHEAD, 1 in every preset: how many epochs past the
// current one the proposer lookahead reaches. Gloas proposer preferences are broadcast across that lookahead
// (SIP #94 §5), so it also sets their pre-fork emission window and how early §7 accepts them.
const MinSeedLookahead = 1

// StorageName returns a config name used to make sure the stored network doesn't differ.
// It combines the network name with the storage-compatibility token.
func (n Network) StorageName() string {
	return fmt.Sprintf("%s:%s", n.SSV.Name, storageCompatToken)
}

func (n Network) DomainTypeAtSlot(slot phase0.Slot) spectypes.DomainType {
	if n.BooleForkAtSlot(slot) {
		return n.NextDomainType
	}
	return n.DomainType
}

func (n Network) CurrentDomainType() spectypes.DomainType {
	return n.DomainTypeAtSlot(n.EstimatedCurrentSlot())
}

func (n Network) BooleFork() bool {
	return n.BooleForkAtEpoch(n.EstimatedCurrentEpoch())
}

func (n Network) BooleForkAtEpoch(epoch phase0.Epoch) bool {
	return epoch >= n.SSV.Forks.Boole
}

// BooleForkScheduled reports whether the Boole fork has an activation epoch set.
// Networks without a scheduled fork pin Forks.Boole to math.MaxUint64; scheduling
// the fork ships in a release, so a node restart is guaranteed before activation.
func (n Network) BooleForkScheduled() bool {
	return n.SSV.Forks.Boole != math.MaxUint64
}

// GlamsterdamForkScheduled reports whether the SSV Glamsterdam fork (Forks.Glamsterdam) is scheduled.
func (n Network) GlamsterdamForkScheduled() bool {
	return n.SSV.Forks.Glamsterdam != nil
}

// SharePoPForkScheduled reports whether the share PoP rule is scheduled. It is part of the
// Glamsterdam fork, so this is GlamsterdamForkScheduled.
func (n Network) SharePoPForkScheduled() bool {
	return n.GlamsterdamForkScheduled()
}

// SharePoPAtBlockTime reports whether the share PoP fork is active for an event in a block with the
// given timestamp (seconds since the Unix epoch): the block's timestamp is at or after the start of the
// Glamsterdam fork epoch. It depends on the event's block only.
func (n Network) SharePoPAtBlockTime(blockTimestamp uint64) bool {
	fork := n.SSV.Forks.Glamsterdam
	if fork == nil {
		return false
	}
	start := n.EpochStartTime(fork.Epoch).Unix()
	// #nosec G115 -- a negative start (pre-1970 genesis) is reached by any block
	return start <= 0 || blockTimestamp >= uint64(start)
}

// GossipMsgIDV2AtEpoch reports whether the gossip message id v2 is in use at the given epoch: the
// Glamsterdam fork is scheduled and the epoch is at or after it.
func (n Network) GossipMsgIDV2AtEpoch(epoch phase0.Epoch) bool {
	fork := n.SSV.Forks.Glamsterdam
	return fork != nil && epoch >= fork.Epoch
}

// GossipMsgIDV2AtTime reports whether the gossip message id v2 is in use at the given wall-clock time.
// Before genesis the epoch is taken as 0, so a fork at genesis uses v2 from the start and never
// switches, and the call never panics (unlike EstimatedSlotAtTime).
func (n Network) GossipMsgIDV2AtTime(t time.Time) bool {
	if n.SSV.Forks.Glamsterdam == nil {
		return false
	}
	epoch := phase0.Epoch(0)
	if !t.Before(n.GenesisTime) {
		epoch = n.EstimatedEpochAtSlot(n.EstimatedSlotAtTime(t))
	}
	return n.GossipMsgIDV2AtEpoch(epoch)
}

// GossipMsgIDSwitchGraceAtTime reports whether the given wall-clock time is in the Glamsterdam fork
// epoch: the time after this node switched to the gossip message id v2, during which a peer
// can deliver once more a message it delivered before the switch (see topics.NewPubsubMsgIDFn). The
// node asks for such a message again within a few heartbeats of its switch, but nothing bounds when
// the reply arrives (a slow link, a full queue, a stalled event loop), so the grace is the whole
// epoch and not its first slot. False while the fork is unscheduled.
func (n Network) GossipMsgIDSwitchGraceAtTime(t time.Time) bool {
	fork := n.SSV.Forks.Glamsterdam
	if fork == nil {
		return false
	}
	start := n.EpochStartTime(fork.Epoch)
	return !t.Before(start) && t.Before(start.Add(n.EpochDuration()))
}

// GossipMsgIDV2 reports whether the gossip message id v2 is in use now, by the node's wall clock: like
// the Boole domain switch, gossip has no block to key on.
func (n Network) GossipMsgIDV2() bool {
	return n.GossipMsgIDV2AtTime(time.Now())
}

func (n Network) BooleForkAtSlot(slot phase0.Slot) bool {
	return n.BooleForkAtEpoch(n.EstimatedEpochAtSlot(slot))
}

// Validate checks the assembled network configuration for internal inconsistencies that fork
// activation logic can't catch on its own, returning an error for configurations that would
// panic or misbehave. It stays logger-free by design: the caller decides whether/how to abort.
func (n Network) Validate() error {
	// A zero SlotsPerEpoch is a malformed config regardless of fork scheduling: slot/epoch
	// conversions divide by it unconditionally (e.g. Beacon.EstimatedEpochAtSlot), so it would
	// panic on the first duty long before any fork logic runs.
	if n.SlotsPerEpoch == 0 {
		return fmt.Errorf("slots per epoch must be positive")
	}

	if n.BooleForkScheduled() {
		if maxEpoch := n.maxEpochConvertibleToSlot(); n.SSV.Forks.Boole > maxEpoch {
			return fmt.Errorf("boole fork epoch %d overflows slot conversion (max supported epoch %d)", n.SSV.Forks.Boole, maxEpoch)
		}

		// The Boole topics are slash-separated and contain the name, so with a slash in it the node couldn't
		// subscribe to any of them.
		if strings.Contains(n.SSV.Name, "/") {
			return fmt.Errorf("boole fork is scheduled but the network name %q contains a slash", n.SSV.Name)
		}

		// unmarshalFromConfig defaults NextDomainType to DomainType when the field is absent, so
		// equality while the fork is still ahead is exactly the signature of a scheduled fork that
		// forgot to set NextDomainType: it would "activate" with zero observable domain change, and
		// a restart is guaranteed before activation (see BooleForkScheduled), so refusing to start
		// is the last safe moment to catch it. Once the fork is active, equality is legitimate
		// steady state — a config written post-fork may set DomainType to the post-fork domain and
		// omit NextDomainType.
		// The wall-clock read must be guarded: EstimatedCurrentSlot panics while the clock is
		// still before GenesisTime, and before genesis a scheduled fork is by definition not
		// yet active.
		booleForkActive := !time.Now().Before(n.GenesisTime) && n.BooleFork()
		if n.NextDomainType == n.DomainType && !booleForkActive {
			return fmt.Errorf(
				"boole fork is scheduled at epoch %d but NextDomainType equals DomainType: the fork would activate with no observable domain change",
				n.SSV.Forks.Boole,
			)
		}
	}

	if fork := n.SSV.Forks.Glamsterdam; fork != nil {
		// EpochStartTime must not overflow for the fork epoch (SharePoPAtBlockTime relies on it).
		if fork.Epoch > n.maxEpochConvertibleToSlot() {
			return fmt.Errorf("glamsterdam fork: epoch %d overflows slot conversion", fork.Epoch)
		}
		if _, ok := n.slotsDuration(uint64(fork.Epoch) * n.SlotsPerEpoch); !ok {
			return fmt.Errorf("glamsterdam fork: epoch %d overflows time conversion", fork.Epoch)
		}
		// The share proofs sign the chain ID, so a scheduled fork without one would reject every PoP event.
		if n.ChainID == 0 {
			return fmt.Errorf("glamsterdam fork (share PoP) is scheduled but ChainID is not set")
		}
	}

	return nil
}

// maxEpochConvertibleToSlot returns the highest epoch whose first slot still fits the slot
// range; FirstSlotAtEpoch would overflow beyond it. Callers must rule out a zero SlotsPerEpoch
// first, or the division panics.
func (n Network) maxEpochConvertibleToSlot() phase0.Epoch {
	return phase0.Epoch(math.MaxUint64 / n.SlotsPerEpoch)
}

// InBooleTransitionWindow checks if the slot is in the Boole transition window,
// i.e., in `PRIOR_WINDOW` or `SUBSEQUENT_WINDOW` according to https://github.com/ssvlabs/SIPs/pull/43.
func (n Network) InBooleTransitionWindow(slot phase0.Slot) bool {
	return n.inBoolePriorWindow(slot) || n.inBooleSubsequentWindow(slot)
}

func (n Network) inBoolePriorWindow(slot phase0.Slot) bool {
	return n.inBoolePriorWindowWithEpochs(slot, boolePriorWindowEpochs)
}

func (n Network) inBoolePriorWindowWithEpochs(slot phase0.Slot, windowEpochs phase0.Epoch) bool {
	priorWindowStartEpoch := phase0.Epoch(0)
	if windowEpochs <= n.SSV.Forks.Boole {
		priorWindowStartEpoch = n.SSV.Forks.Boole - windowEpochs
	}

	return n.EstimatedEpochAtSlot(slot) >= priorWindowStartEpoch && !n.BooleForkAtSlot(slot)
}

func (n Network) inBooleSubsequentWindow(slot phase0.Slot) bool {
	// #nosec G115 -- SlotsPerEpoch is bounded well below math.MaxInt64
	return n.inBooleSubsequentWindowWithSlots(slot, phase0.Slot(n.SlotsPerEpoch)+booleSubsequentWindowLateSlots)
}

func (n Network) inBooleSubsequentWindowWithSlots(slot phase0.Slot, windowSlots phase0.Slot) bool {
	// If Boole is at genesis there is no transition/unsubscription window to apply; without
	// this guard we would treat slot 0 as being inside the window.
	if n.SSV.Forks.Boole == 0 {
		return false
	}

	// A malformed custom config can carry SlotsPerEpoch == 0; without this guard the
	// overflow check below would panic with a divide-by-zero.
	if n.SlotsPerEpoch == 0 {
		return false
	}

	// Avoid FirstSlotAtEpoch overflow when Boole is beyond the representable epoch range;
	// without this guard the multiplication would wrap and could treat small slots as in-window.
	if n.SSV.Forks.Boole > n.maxEpochConvertibleToSlot() {
		return false
	}

	start := n.FirstSlotAtEpoch(n.SSV.Forks.Boole)
	end := start + windowSlots
	return slot >= start && slot < end
}

// InGloasPriorWindow reports whether slot falls in the MIN_SEED_LOOKAHEAD epoch(s) immediately before
// the Gloas fork, where proposers pre-broadcast preferences for the first Gloas epoch so builders have
// them before the fork (SIP #94 §5). False when no Gloas fork is scheduled.
func (n Network) InGloasPriorWindow(slot phase0.Slot) bool {
	gloasEpoch, ok := n.GloasForkEpoch()
	if !ok {
		return false
	}
	priorWindowStart := phase0.Epoch(0)
	if MinSeedLookahead <= gloasEpoch {
		priorWindowStart = gloasEpoch - MinSeedLookahead
	}
	epoch := n.EstimatedEpochAtSlot(slot)
	return epoch >= priorWindowStart && epoch < gloasEpoch
}
