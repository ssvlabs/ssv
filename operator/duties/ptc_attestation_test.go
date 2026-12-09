package duties

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/operator/duties/dutystore"
	"github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

// captureExecutor records the duties handed to ExecuteDuties (and, when a deadlines channel is set,
// each call's duty deadline) so a test can assert on them.
type captureExecutor struct {
	executed  chan []*spectypes.ValidatorDuty
	deadlines chan time.Time
}

func (c *captureExecutor) ExecuteDuties(_ context.Context, duties []*spectypes.ValidatorDuty, deadline time.Time) {
	c.executed <- duties
	if c.deadlines != nil {
		c.deadlines <- deadline
	}
}

func (c *captureExecutor) ExecuteCommitteeDuties(context.Context, committeeDutiesMap, time.Time) {}

// fetchDuties records an epoch's duties once and short-circuits on repeat — the Times(1)
// expectations fail if the second call re-fetches.
func TestPTCAttestationHandler_fetchDuties_cachesPerEpoch(t *testing.T) {
	ctrl := gomock.NewController(t)

	epoch := phase0.Epoch(5)
	idx := phase0.ValidatorIndex(7)
	dutySlot := phase0.Slot(60)

	vp := NewMockValidatorProvider(ctrl)
	vp.EXPECT().Validators().Return([]*types.SSVShare{activeShare(idx)}).Times(1)
	vp.EXPECT().SelfParticipatingValidators(epoch).Return([]*types.SSVShare{activeShare(idx)}).Times(1)

	bn := NewMockBeaconNode(ctrl)
	bn.EXPECT().PayloadAttestationDuties(gomock.Any(), epoch, []phase0.ValidatorIndex{idx}).
		Return(&gloas.PTCDuties{Duties: []*gloas.PTCDuty{{ValidatorIndex: idx, Slot: dutySlot}}}, nil).
		Times(1)

	store := dutystore.NewDuties[gloas.PTCDuty]()
	h := NewPTCAttestationHandler(store, false)
	h.logger = zap.NewNop()
	h.netCfg = networkconfig.TestNetwork
	h.validatorProvider = vp
	h.beaconNode = bn

	h.fetchDuties(context.Background(), epoch)
	h.fetchDuties(context.Background(), epoch)

	require.True(t, store.IsEpochSet(epoch))
	require.NotNil(t, store.ValidatorDuty(epoch, dutySlot, idx))
}

// fetchDuties records every participating validator's duty so the message validator can check
// assignments, marking only this node's own InCommittee (executable).
func TestPTCAttestationHandler_fetchDuties_recordsAllMarksSelf(t *testing.T) {
	ctrl := gomock.NewController(t)

	epoch := phase0.Epoch(5)
	selfIdx := phase0.ValidatorIndex(7)
	otherIdx := phase0.ValidatorIndex(8)
	dutySlot := phase0.Slot(60)

	vp := NewMockValidatorProvider(ctrl)
	vp.EXPECT().Validators().Return([]*types.SSVShare{activeShare(selfIdx), activeShare(otherIdx)})
	vp.EXPECT().SelfParticipatingValidators(epoch).Return([]*types.SSVShare{activeShare(selfIdx)})

	bn := NewMockBeaconNode(ctrl)
	bn.EXPECT().PayloadAttestationDuties(gomock.Any(), epoch, gomock.Any()).
		Return(&gloas.PTCDuties{Duties: []*gloas.PTCDuty{
			{ValidatorIndex: selfIdx, Slot: dutySlot},
			{ValidatorIndex: otherIdx, Slot: dutySlot},
		}}, nil)

	store := dutystore.NewDuties[gloas.PTCDuty]()
	h := NewPTCAttestationHandler(store, false)
	h.logger = zap.NewNop()
	h.netCfg = networkconfig.TestNetwork
	h.validatorProvider = vp
	h.beaconNode = bn

	h.fetchDuties(context.Background(), epoch)

	// Both validators are recorded so the message validator can check assignments...
	require.NotNil(t, store.ValidatorDuty(epoch, dutySlot, selfIdx))
	require.NotNil(t, store.ValidatorDuty(epoch, dutySlot, otherIdx))
	// ...but only this node's own duty is executable.
	executable := store.CommitteeSlotDuties(epoch, dutySlot)
	require.Len(t, executable, 1)
	require.Equal(t, selfIdx, executable[0].ValidatorIndex)
}

// HandleInitialDuties pre-fetches the current epoch on startup, so the store is populated before the
// first tick.
func TestPTCAttestationHandler_HandleInitialDuties_prefetchesCurrentEpoch(t *testing.T) {
	ctrl := gomock.NewController(t)

	netCfg := networkconfig.TestNetworkWithGloas(0) // Gloas from genesis.
	idx := phase0.ValidatorIndex(7)

	vp := NewMockValidatorProvider(ctrl)
	vp.EXPECT().Validators().Return([]*types.SSVShare{activeShare(idx)}).AnyTimes()
	vp.EXPECT().SelfParticipatingValidators(gomock.Any()).Return([]*types.SSVShare{activeShare(idx)}).AnyTimes()

	bn := NewMockBeaconNode(ctrl)
	bn.EXPECT().PayloadAttestationDuties(gomock.Any(), gomock.Any(), gomock.Any()).
		Return(&gloas.PTCDuties{Duties: []*gloas.PTCDuty{{ValidatorIndex: idx}}}, nil).AnyTimes()

	store := dutystore.NewDuties[gloas.PTCDuty]()
	h := NewPTCAttestationHandler(store, false)
	h.logger = zap.NewNop()
	h.netCfg = netCfg
	h.validatorProvider = vp
	h.beaconNode = bn

	h.HandleInitialDuties(context.Background())

	require.True(t, store.IsEpochSet(netCfg.EstimatedCurrentEpoch()))
}

// An indices change drops the cached PTC duties so the next tick re-fetches them (SIP #94 §3).
func TestPTCAttestationHandler_invalidateDuties_clearsCache(t *testing.T) {
	store := dutystore.NewDuties[gloas.PTCDuty]()
	for _, epoch := range []phase0.Epoch{100, 101} {
		store.Set(epoch, []dutystore.StoreDuty[gloas.PTCDuty]{
			{Slot: 1, ValidatorIndex: 1, Duty: &gloas.PTCDuty{}},
		})
	}

	h := NewPTCAttestationHandler(store, false)
	h.logger = zap.NewNop()

	h.invalidateDuties()

	require.False(t, store.IsEpochSet(100))
	require.False(t, store.IsEpochSet(101))
}

// scheduleExecution fires the duty at the 75%-of-slot cutoff, not before.
func TestPTCAttestationHandler_scheduleExecution_firesAtCutoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		beaconCfg := *networkconfig.TestNetwork.Beacon
		beaconCfg.GenesisTime = time.Now()
		beaconCfg.SlotDuration = time.Second
		beaconCfg.SlotsPerEpoch = testSlotsPerEpoch
		netCfg := *networkconfig.TestNetwork
		netCfg.Beacon = &beaconCfg

		executed := make(chan []*spectypes.ValidatorDuty, 1)
		h := NewPTCAttestationHandler(dutystore.NewDuties[gloas.PTCDuty](), false)
		h.logger = zap.NewNop()
		h.netCfg = &netCfg
		h.dutiesExecutor = &captureExecutor{executed: executed}

		slot := phase0.Slot(3)
		duties := []*spectypes.ValidatorDuty{{Type: spectypes.BNRolePTCAttester, Slot: slot}}
		h.scheduleExecution(context.Background(), slot, duties)

		cutoff := netCfg.PayloadAttestationCutoff(slot)

		// Just shy of the cutoff: nothing executed yet.
		time.Sleep(time.Until(cutoff) - time.Millisecond)
		synctest.Wait()
		select {
		case <-executed:
			t.Fatal("duty executed before the 75% cutoff")
		default:
		}

		// Crossing the cutoff triggers execution with the scheduled duties.
		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		select {
		case got := <-executed:
			require.Equal(t, duties, got)
		default:
			t.Fatal("duty not executed at the cutoff")
		}
	})
}

// gloasTestNetwork returns a test network with Gloas from forkEpoch whose clock places the given slot
// at the present, so slot-bounded fetch deadlines lie in the future.
func gloasTestNetwork(forkEpoch phase0.Epoch, now phase0.Slot) *networkconfig.Network {
	netCfg := networkconfig.TestNetworkWithGloas(forkEpoch)
	netCfg.GenesisTime = time.Now().Add(-time.Duration(now) * netCfg.SlotDuration)
	return netCfg
}

// newTestPTCHandler wires a handler over the given network, store and beacon mock, with validators
// selfIdx (this node's own) and others (recorded for message validation only).
func newTestPTCHandler(ctrl *gomock.Controller, netCfg *networkconfig.Network, store *dutystore.Duties[gloas.PTCDuty], bn *MockBeaconNode, selfIdx phase0.ValidatorIndex, others ...phase0.ValidatorIndex) *PTCAttestationHandler {
	all := make([]*types.SSVShare, 0, 1+len(others))
	all = append(all, activeShare(selfIdx))
	for _, idx := range others {
		all = append(all, activeShare(idx))
	}
	vp := NewMockValidatorProvider(ctrl)
	vp.EXPECT().Validators().Return(all).AnyTimes()
	vp.EXPECT().SelfParticipatingValidators(gomock.Any()).Return([]*types.SSVShare{activeShare(selfIdx)}).AnyTimes()

	h := NewPTCAttestationHandler(store, false)
	h.logger = zap.NewNop()
	h.netCfg = netCfg
	h.validatorProvider = vp
	h.beaconNode = bn
	return h
}

// No tick before the Gloas fork fetches, the look-ahead included: beacon nodes serve the fork epoch's PTC
// only from the fork on (ssv#3087).
func TestPTCAttestationHandler_handleTick_noFetchBeforeFork(t *testing.T) {
	ctrl := gomock.NewController(t)

	const forkEpoch = phase0.Epoch(10)
	idx := phase0.ValidatorIndex(7)
	firstForkSlot := networkconfig.TestNetwork.FirstSlotAtEpoch(forkEpoch)
	netCfg := networkconfig.TestNetworkWithGloas(forkEpoch)

	store := dutystore.NewDuties[gloas.PTCDuty]()
	h := newTestPTCHandler(ctrl, netCfg, store, NewMockBeaconNode(ctrl), idx) // any beacon call fails the test

	for slot := networkconfig.TestNetwork.FirstSlotAtEpoch(forkEpoch - 1); slot < firstForkSlot; slot++ {
		h.handleTick(context.Background(), slot)
	}

	require.False(t, store.IsEpochSet(forkEpoch))
	require.Empty(t, h.lookahead)
}

// A node starting before the Gloas fork fetches nothing, even in the second half of the epoch before it
// (ssv#3087).
func TestPTCAttestationHandler_HandleInitialDuties_noFetchBeforeFork(t *testing.T) {
	ctrl := gomock.NewController(t)

	const forkEpoch = phase0.Epoch(10)
	idx := phase0.ValidatorIndex(7)
	firstForkSlot := networkconfig.TestNetwork.FirstSlotAtEpoch(forkEpoch)
	netCfg := gloasTestNetwork(forkEpoch, firstForkSlot-8)

	store := dutystore.NewDuties[gloas.PTCDuty]()
	h := newTestPTCHandler(ctrl, netCfg, store, NewMockBeaconNode(ctrl), idx) // any beacon call fails the test

	h.HandleInitialDuties(context.Background())

	require.False(t, store.IsEpochSet(forkEpoch))
}

// A fork-slot fetch refused because the beacon node hasn't registered the fork yet (Teku answers 503) is
// retried within the slot, so the slot's duty still fires at its cutoff (ssv#3087).
func TestPTCAttestationHandler_handleTick_retriesWithinForkSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)

		const forkEpoch = phase0.Epoch(10)
		idx := phase0.ValidatorIndex(7)
		firstForkSlot := networkconfig.TestNetwork.FirstSlotAtEpoch(forkEpoch)
		netCfg := gloasTestNetwork(forkEpoch, firstForkSlot)

		bn := NewMockBeaconNode(ctrl)
		bn.EXPECT().PayloadAttestationDuties(gomock.Any(), forkEpoch, gomock.Any()).
			Return(nil, errors.New("503 Service Unavailable")).Times(2)
		bn.EXPECT().PayloadAttestationDuties(gomock.Any(), forkEpoch, gomock.Any()).
			Return(&gloas.PTCDuties{Duties: []*gloas.PTCDuty{{ValidatorIndex: idx, Slot: firstForkSlot}}}, nil).Times(1)

		store := dutystore.NewDuties[gloas.PTCDuty]()
		h := newTestPTCHandler(ctrl, netCfg, store, bn, idx)
		executed := make(chan []*spectypes.ValidatorDuty, 1)
		h.dutiesExecutor = &captureExecutor{executed: executed}

		h.handleTick(context.Background(), firstForkSlot)
		require.WithinDuration(t, netCfg.SlotStartTime(firstForkSlot).Add(2*ptcDutiesRetryInterval), time.Now(), 0,
			"settled on the third attempt")
		require.True(t, store.IsEpochSet(forkEpoch))

		time.Sleep(time.Until(netCfg.PayloadAttestationCutoff(firstForkSlot)) + time.Millisecond)
		synctest.Wait()
		select {
		case got := <-executed:
			require.Len(t, got, 1)
			require.Equal(t, idx, got[0].ValidatorIndex)
			require.Equal(t, firstForkSlot, got[0].Slot)
		default:
			t.Fatal("fork slot's duty not executed at the cutoff")
		}
	})
}

// A beacon node that keeps failing is retried every ptcDutiesRetryInterval while an attempt can still start
// before the slot's cutoff, and nothing executes.
func TestPTCAttestationHandler_handleTick_retriesUntilCutoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)

		idx := phase0.ValidatorIndex(7)
		epoch := phase0.Epoch(6)
		slot := networkconfig.TestNetwork.FirstSlotAtEpoch(epoch) + 2 // first half: no look-ahead
		netCfg := gloasTestNetwork(0, slot)
		cutoff := netCfg.PayloadAttestationCutoff(slot)
		lastAttempt := cutoff.Add(-ptcDutiesRetryInterval)

		var attemptsAt []time.Time
		bn := NewMockBeaconNode(ctrl)
		bn.EXPECT().PayloadAttestationDuties(gomock.Any(), epoch, gomock.Any()).
			DoAndReturn(func(context.Context, phase0.Epoch, []phase0.ValidatorIndex) (*gloas.PTCDuties, error) {
				attemptsAt = append(attemptsAt, time.Now())
				return nil, errors.New("beacon node unavailable")
			}).AnyTimes()

		store := dutystore.NewDuties[gloas.PTCDuty]()
		h := newTestPTCHandler(ctrl, netCfg, store, bn, idx)
		executed := make(chan []*spectypes.ValidatorDuty, 1)
		h.dutiesExecutor = &captureExecutor{executed: executed}

		h.handleTick(context.Background(), slot)

		require.Len(t, attemptsAt, int(cutoff.Sub(netCfg.SlotStartTime(slot))/ptcDutiesRetryInterval)) // 18 with 12 s slots
		require.WithinDuration(t, lastAttempt, attemptsAt[len(attemptsAt)-1], 0)
		require.WithinDuration(t, lastAttempt, time.Now(), 0, "the tick returns once the last attempt fails")
		require.False(t, store.IsEpochSet(epoch))

		time.Sleep(time.Until(netCfg.SlotStartTime(slot + 1)))
		synctest.Wait()
		require.Empty(t, executed)
	})
}

// Canceling the handler's context, as on shutdown, ends the retry at once rather than at the cutoff.
func TestPTCAttestationHandler_handleTick_stopsRetryingOnCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)

		idx := phase0.ValidatorIndex(7)
		epoch := phase0.Epoch(6)
		slot := networkconfig.TestNetwork.FirstSlotAtEpoch(epoch) + 2 // first half: no look-ahead
		netCfg := gloasTestNetwork(0, slot)

		bn := NewMockBeaconNode(ctrl)
		bn.EXPECT().PayloadAttestationDuties(gomock.Any(), epoch, gomock.Any()).
			Return(nil, errors.New("beacon node unavailable")).Times(3)

		h := newTestPTCHandler(ctrl, netCfg, dutystore.NewDuties[gloas.PTCDuty](), bn, idx)

		// Canceled while waiting to retry after the third attempt.
		ctx, cancel := context.WithCancel(context.Background())
		canceledAt := netCfg.SlotStartTime(slot).Add(2*ptcDutiesRetryInterval + ptcDutiesRetryInterval/2)
		time.AfterFunc(time.Until(canceledAt), cancel)

		h.handleTick(ctx, slot)
		require.WithinDuration(t, canceledAt, time.Now(), 0, "the tick returns once canceled")
	})
}

// An epoch without participating validators has nothing to fetch: the tick neither calls the beacon node
// nor waits to retry.
func TestPTCAttestationHandler_handleTick_noRetryWithoutParticipants(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)

		epoch := phase0.Epoch(6)
		slot := networkconfig.TestNetwork.FirstSlotAtEpoch(epoch) + 2 // first half: no look-ahead

		vp := NewMockValidatorProvider(ctrl)
		vp.EXPECT().Validators().Return(nil).AnyTimes()

		h := NewPTCAttestationHandler(dutystore.NewDuties[gloas.PTCDuty](), false)
		h.logger = zap.NewNop()
		h.netCfg = gloasTestNetwork(0, slot)
		h.validatorProvider = vp
		h.beaconNode = NewMockBeaconNode(ctrl) // any beacon call fails the test

		start := time.Now()
		h.handleTick(context.Background(), slot)
		require.WithinDuration(t, start, time.Now(), 0)
	})
}

// An epoch cached by the look-ahead is re-fetched at its first tick and the settled answer replaces
// the cached one, for the slot being scheduled included (ssv#3027).
func TestPTCAttestationHandler_handleTick_reconcilesLookaheadAtFirstTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)

		selfIdx, otherIdx := phase0.ValidatorIndex(7), phase0.ValidatorIndex(8)
		epoch := phase0.Epoch(6)
		firstSlot := networkconfig.TestNetwork.FirstSlotAtEpoch(epoch)
		lookaheadSlot := firstSlot - 8
		netCfg := gloasTestNetwork(0, lookaheadSlot)

		dependentRoot := phase0.Root{0xaa}
		bn := NewMockBeaconNode(ctrl)
		// Look-ahead view: our duty in the epoch's second slot.
		bn.EXPECT().PayloadAttestationDuties(gomock.Any(), epoch, gomock.Any()).
			Return(&gloas.PTCDuties{DependentRoot: dependentRoot, Duties: []*gloas.PTCDuty{{ValidatorIndex: selfIdx, Slot: firstSlot + 1}}}, nil).
			Times(1)
		// Settled view at the first tick, under the same dependent_root: our duty moved to the first
		// slot, another validator's appeared.
		bn.EXPECT().PayloadAttestationDuties(gomock.Any(), epoch, gomock.Any()).
			Return(&gloas.PTCDuties{DependentRoot: dependentRoot, Duties: []*gloas.PTCDuty{
				{ValidatorIndex: selfIdx, Slot: firstSlot},
				{ValidatorIndex: otherIdx, Slot: firstSlot + 1},
			}}, nil).
			Times(1)

		store := dutystore.NewDuties[gloas.PTCDuty]()
		h := newTestPTCHandler(ctrl, netCfg, store, bn, selfIdx, otherIdx)
		executed := make(chan []*spectypes.ValidatorDuty, 1)
		h.dutiesExecutor = &captureExecutor{executed: executed}

		// Mid-epoch tick: the look-ahead fills the next epoch. The current epoch is pre-filled so
		// only the look-ahead reaches the beacon node.
		store.Set(epoch-1, nil)
		h.handleTick(context.Background(), lookaheadSlot)
		require.NotNil(t, store.ValidatorDuty(epoch, firstSlot+1, selfIdx))
		require.Equal(t, dependentRoot, h.lookahead[epoch])

		// First tick of the epoch: reconciled before scheduling, so the moved duty is what fires.
		time.Sleep(time.Until(netCfg.SlotStartTime(firstSlot)))
		h.handleTick(context.Background(), firstSlot)

		require.Nil(t, store.ValidatorDuty(epoch, firstSlot+1, selfIdx), "look-ahead assignment replaced")
		require.NotNil(t, store.ValidatorDuty(epoch, firstSlot, selfIdx))
		require.NotNil(t, store.ValidatorDuty(epoch, firstSlot+1, otherIdx))
		require.NotContains(t, h.lookahead, epoch)

		time.Sleep(time.Until(netCfg.PayloadAttestationCutoff(firstSlot)) + time.Millisecond)
		synctest.Wait()
		select {
		case got := <-executed:
			require.Len(t, got, 1)
			require.Equal(t, selfIdx, got[0].ValidatorIndex)
			require.Equal(t, firstSlot, got[0].Slot)
		default:
			t.Fatal("reconciled duty not executed at the cutoff")
		}

		// Later ticks in the epoch serve the settled view without further fetches.
		time.Sleep(time.Until(netCfg.SlotStartTime(firstSlot + 1)))
		h.handleTick(context.Background(), firstSlot+1)
	})
}

// timedExecutor records when duties are handed over for execution.
type timedExecutor struct{ at chan time.Time }

func (e timedExecutor) ExecuteDuties(context.Context, []*spectypes.ValidatorDuty, time.Time) {
	e.at <- time.Now()
}

func (e timedExecutor) ExecuteCommitteeDuties(context.Context, committeeDutiesMap, time.Time) {}

// A slow look-ahead doesn't hold back the slot's own duty: the duty is scheduled before the next epoch is
// fetched, so it fires at the cutoff even while the look-ahead's beacon node hangs until slot end.
func TestPTCAttestationHandler_handleTick_schedulesBeforeLookahead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)

		selfIdx := phase0.ValidatorIndex(7)
		epoch := phase0.Epoch(6)
		slot := networkconfig.TestNetwork.FirstSlotAtEpoch(epoch) + phase0.Slot(networkconfig.TestNetwork.SlotsPerEpoch/2) // second half: the look-ahead runs
		netCfg := gloasTestNetwork(0, slot)

		bn := NewMockBeaconNode(ctrl)
		bn.EXPECT().PayloadAttestationDuties(gomock.Any(), epoch, gomock.Any()).
			Return(&gloas.PTCDuties{Duties: []*gloas.PTCDuty{{ValidatorIndex: selfIdx, Slot: slot}}}, nil).Times(1)
		bn.EXPECT().PayloadAttestationDuties(gomock.Any(), epoch+1, gomock.Any()).
			DoAndReturn(func(ctx context.Context, _ phase0.Epoch, _ []phase0.ValidatorIndex) (*gloas.PTCDuties, error) {
				<-ctx.Done() // hangs until the fetch's slot-end deadline
				return nil, ctx.Err()
			}).Times(1)

		h := newTestPTCHandler(ctrl, netCfg, dutystore.NewDuties[gloas.PTCDuty](), bn, selfIdx)
		executedAt := make(chan time.Time, 1)
		h.dutiesExecutor = timedExecutor{at: executedAt}

		h.handleTick(context.Background(), slot)
		synctest.Wait()
		require.WithinDuration(t, netCfg.PayloadAttestationCutoff(slot), <-executedAt, 0)
	})
}

// A failed reconciliation keeps the look-ahead view in use and is retried at the next tick.
func TestPTCAttestationHandler_handleTick_reconcileFailureKeepsLookahead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)

		idx := phase0.ValidatorIndex(7)
		epoch := phase0.Epoch(6)
		firstSlot := networkconfig.TestNetwork.FirstSlotAtEpoch(epoch)
		lookaheadSlot := firstSlot - 8
		netCfg := gloasTestNetwork(0, lookaheadSlot)
		lookaheadDuties := &gloas.PTCDuties{Duties: []*gloas.PTCDuty{{ValidatorIndex: idx, Slot: firstSlot + 5}}}

		bn := NewMockBeaconNode(ctrl)
		bn.EXPECT().PayloadAttestationDuties(gomock.Any(), epoch, gomock.Any()).Return(lookaheadDuties, nil).Times(1)
		bn.EXPECT().PayloadAttestationDuties(gomock.Any(), epoch, gomock.Any()).Return(nil, context.DeadlineExceeded).Times(1)
		bn.EXPECT().PayloadAttestationDuties(gomock.Any(), epoch, gomock.Any()).Return(lookaheadDuties, nil).Times(1)

		store := dutystore.NewDuties[gloas.PTCDuty]()
		store.Set(epoch-1, nil)
		h := newTestPTCHandler(ctrl, netCfg, store, bn, idx)

		h.handleTick(context.Background(), lookaheadSlot)

		// The first tick's reconciliation fails: the look-ahead view stays and the epoch stays pending.
		time.Sleep(time.Until(netCfg.SlotStartTime(firstSlot)))
		h.handleTick(context.Background(), firstSlot)
		require.NotNil(t, store.ValidatorDuty(epoch, firstSlot+5, idx))
		require.Contains(t, h.lookahead, epoch)

		// The next tick retries and settles.
		time.Sleep(time.Until(netCfg.SlotStartTime(firstSlot + 1)))
		h.handleTick(context.Background(), firstSlot+1)
		require.NotNil(t, store.ValidatorDuty(epoch, firstSlot+5, idx))
		require.NotContains(t, h.lookahead, epoch)
	})
}

// Invalidation forgets pending look-aheads along with the cache: the re-fetch that follows decides
// afresh whether an epoch is a look-ahead.
func TestPTCAttestationHandler_invalidateDuties_forgetsLookahead(t *testing.T) {
	h := NewPTCAttestationHandler(dutystore.NewDuties[gloas.PTCDuty](), false)
	h.logger = zap.NewNop()
	h.lookahead[7] = phase0.Root{1}

	h.invalidateDuties()

	require.Empty(t, h.lookahead)
}

func TestDiffDuties(t *testing.T) {
	duty := func(slot phase0.Slot, idx phase0.ValidatorIndex) dutystore.StoreDuty[gloas.PTCDuty] {
		return dutystore.StoreDuty[gloas.PTCDuty]{Slot: slot, ValidatorIndex: idx, Duty: &gloas.PTCDuty{}}
	}
	before := []dutystore.StoreDuty[gloas.PTCDuty]{duty(1, 7), duty(2, 8), duty(3, 9)}
	after := []dutystore.StoreDuty[gloas.PTCDuty]{duty(1, 7), duty(2, 9), duty(4, 8)}

	added, removed := diffDuties(before, after)
	require.Equal(t, 2, added)   // (2, 9) and (4, 8)
	require.Equal(t, 2, removed) // (2, 8) and (3, 9)

	added, removed = diffDuties(before, before)
	require.Zero(t, added)
	require.Zero(t, removed)
}

// A reorg drops only the epoch whose dependent_root changed: the "previous" root covers the current
// epoch, the "current" root the next one, here still a pending look-ahead.
func TestPTCAttestationHandler_handleReorg_dropsAffectedEpochOnly(t *testing.T) {
	epoch := phase0.Epoch(6)
	netCfg := gloasTestNetwork(0, networkconfig.TestNetwork.FirstSlotAtEpoch(epoch)+20)

	newHandler := func() (*PTCAttestationHandler, *dutystore.Duties[gloas.PTCDuty]) {
		store := dutystore.NewDuties[gloas.PTCDuty]()
		store.Set(epoch, nil)
		store.Set(epoch+1, nil)
		h := NewPTCAttestationHandler(store, false)
		h.logger = zap.NewNop()
		h.netCfg = netCfg
		h.lookahead[epoch+1] = phase0.Root{1}
		return h, store
	}

	t.Run("previous root changed: the current epoch is re-fetched", func(t *testing.T) {
		h, store := newHandler()
		h.handleReorg(ReorgEvent{PreviousDutyDependentRootChanged: true})

		require.False(t, store.IsEpochSet(epoch))
		require.True(t, store.IsEpochSet(epoch+1))
		require.Contains(t, h.lookahead, epoch+1)
	})

	t.Run("current root changed: the next epoch is re-fetched", func(t *testing.T) {
		h, store := newHandler()
		h.handleReorg(ReorgEvent{CurrentDutyDependentRootChanged: true})

		require.True(t, store.IsEpochSet(epoch))
		require.False(t, store.IsEpochSet(epoch+1))
		require.NotContains(t, h.lookahead, epoch+1)
	})
}

// During the Gloas fork epoch, its PTC depends on the "current" root (the last pre-fork block), so a change
// of that root drops the fork epoch too, not only the next one (ssv#3087).
func TestPTCAttestationHandler_handleReorg_forkEpoch(t *testing.T) {
	const forkEpoch = phase0.Epoch(10)
	netCfg := gloasTestNetwork(forkEpoch, networkconfig.TestNetwork.FirstSlotAtEpoch(forkEpoch)+3)

	newHandler := func() (*PTCAttestationHandler, *dutystore.Duties[gloas.PTCDuty]) {
		store := dutystore.NewDuties[gloas.PTCDuty]()
		store.Set(forkEpoch, nil)
		store.Set(forkEpoch+1, nil)
		h := NewPTCAttestationHandler(store, false)
		h.logger = zap.NewNop()
		h.netCfg = netCfg
		return h, store
	}

	t.Run("current root changed: the fork epoch and the next are re-fetched", func(t *testing.T) {
		h, store := newHandler()
		h.handleReorg(ReorgEvent{CurrentDutyDependentRootChanged: true})

		require.False(t, store.IsEpochSet(forkEpoch))
		require.False(t, store.IsEpochSet(forkEpoch+1))
	})

	t.Run("previous root changed: the fork epoch is re-fetched", func(t *testing.T) {
		h, store := newHandler()
		h.handleReorg(ReorgEvent{PreviousDutyDependentRootChanged: true})

		require.False(t, store.IsEpochSet(forkEpoch))
		require.True(t, store.IsEpochSet(forkEpoch+1))
	})
}
