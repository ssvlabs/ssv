package duties

import (
	"context"
	"math"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	eth2apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/prysmaticlabs/prysm/v4/async/event"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability/log"
	"github.com/ssvlabs/ssv/operator/slotticker"
	mockslotticker "github.com/ssvlabs/ssv/operator/slotticker/mocks"
)

const (
	baseDuration            = 400 * time.Millisecond
	slotDuration            = 15 * baseDuration
	timeout                 = 20 * baseDuration
	noActionTimeout         = 2 * baseDuration
	clockError              = baseDuration
	testBlockPropagateDelay = baseDuration
	// testSlotTickerTriggerDelay is used to wait for the slot ticker to be triggered
	// in the attester, sync committee, and cluster handlers.
	// This ensures that no attester duties are fetched before the cluster ticker is triggered,
	// preventing a scenario where the cluster handler executes duties in the same slot as the attester fetching them.
	testSlotTickerTriggerDelay = baseDuration
	testEpochsPerSCPeriod      = 4
	testSlotsPerEpoch          = 12
)

type MockSlotTicker struct {
	slotChan chan phase0.Slot
	timeChan chan time.Time

	// done is used to coordinate the graceful termination of MockSlotTicker
	done chan struct{}

	// mu ensures concurrently safe access to slot
	mu   sync.Mutex
	slot phase0.Slot
}

func NewMockSlotTicker(ctx context.Context) *MockSlotTicker {
	ticker := &MockSlotTicker{
		slotChan: make(chan phase0.Slot),
		timeChan: make(chan time.Time),
		done:     make(chan struct{}),
	}
	ticker.start(ctx)
	return ticker
}

func (m *MockSlotTicker) start(ctx context.Context) {
	go func() {
		defer close(m.done)

		for {
			select {
			case <-ctx.Done():
				return
			case slot, ok := <-m.slotChan:
				if !ok {
					return
				}
				m.mu.Lock()
				m.slot = slot
				m.mu.Unlock()
				select {
				case m.timeChan <- time.Now():
				case <-ctx.Done():
					return
				}
			}
		}
	}()
}

func (m *MockSlotTicker) Next() <-chan time.Time {
	return m.timeChan
}

func (m *MockSlotTicker) Slot() phase0.Slot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.slot
}

func (m *MockSlotTicker) Subscribe() chan phase0.Slot {
	return m.slotChan
}

func (m *MockSlotTicker) WaitShutdown() {
	<-m.done
}

type mockSlotTickerService struct {
	event.Feed

	// tickers keeps track of mocked tickers so we can gracefully shut them down.
	tickers []*MockSlotTicker
}

func (m *mockSlotTickerService) RegisterTicker(ticker *MockSlotTicker) {
	m.tickers = append(m.tickers, ticker)
}

func (m *mockSlotTickerService) WaitShutdown() {
	for _, ticker := range m.tickers {
		ticker.WaitShutdown()
	}
}

func waitForSlotN(beaconCfg *networkconfig.Beacon, slots phase0.Slot) {
	waitUntil := beaconCfg.GenesisTime.Add(beaconCfg.SlotDuration * time.Duration(slots))
	time.Sleep(time.Until(waitUntil))
}

func setupSchedulerAndMocks(
	ctx context.Context,
	t *testing.T,
	handlers []dutyHandler,
) (
	*Scheduler,
	*mockSlotTickerService,
) {
	return setupSchedulerAndMocksWithParams(ctx, t, handlers, time.Now(), slotDuration)
}

func setupSchedulerAndMocksWithStartSlot(
	ctx context.Context,
	t *testing.T,
	handlers []dutyHandler,
	startSlot phase0.Slot,
) (
	*Scheduler,
	*mockSlotTickerService,
) {
	genesisTime := time.Now().Add(-slotDuration * time.Duration(startSlot))
	return setupSchedulerAndMocksWithParams(ctx, t, handlers, genesisTime, slotDuration)
}

func setupSchedulerAndMocksWithParams(
	ctx context.Context,
	t *testing.T,
	handlers []dutyHandler,
	genesisTime time.Time,
	slotDuration time.Duration,
) (
	*Scheduler,
	*mockSlotTickerService,
) {
	ctrl := gomock.NewController(t)

	logger := log.TestLogger(t)

	mockBeaconNode := NewMockBeaconNode(ctrl)
	mockExecutionClient := NewMockExecutionClient(ctrl)
	mockValidatorProvider := NewMockValidatorProvider(ctrl)
	mockValidatorController := NewMockValidatorController(ctrl)
	mockDutyExecutor := NewMockDutyExecutor(ctrl)
	mockSlotService := &mockSlotTickerService{}

	beaconCfg := *networkconfig.TestNetwork.Beacon
	beaconCfg.SlotDuration = slotDuration
	beaconCfg.GenesisTime = genesisTime
	beaconCfg.EpochsPerSyncCommitteePeriod = testEpochsPerSCPeriod
	beaconCfg.SlotsPerEpoch = testSlotsPerEpoch

	ssvCfg := *networkconfig.TestNetwork.SSV
	ssvCfg.Forks.Boole = math.MaxUint64

	netCfg := *networkconfig.TestNetwork
	netCfg.Beacon = &beaconCfg
	netCfg.SSV = &ssvCfg

	opts := &SchedulerOptions{
		Ctx:                 ctx,
		BeaconNode:          mockBeaconNode,
		ExecutionClient:     mockExecutionClient,
		NetworkConfig:       &netCfg,
		ValidatorProvider:   mockValidatorProvider,
		ValidatorController: mockValidatorController,
		DutyExecutor:        mockDutyExecutor,
		SlotTickerProvider: func() slotticker.SlotTicker {
			ticker := NewMockSlotTicker(ctx)
			mockSlotService.RegisterTicker(ticker)
			mockSlotService.Subscribe(ticker.Subscribe())
			return ticker
		},
	}

	s := NewScheduler(logger, opts)
	s.blockPropagateDelay = testBlockPropagateDelay
	s.indicesChgCh = make(chan struct{})
	s.dutyHandlers = handlers

	mockBeaconNode.EXPECT().SubscribeToHeadEvents(ctx, "duty_scheduler", gomock.Any()).Return(nil)

	return s, mockSlotService
}

func setExecuteDutyFunc(s *Scheduler, executeDutiesCall chan []*spectypes.ValidatorDuty, executeDutiesCallSize int) {
	executeDutiesBuffer := make(chan *spectypes.ValidatorDuty, executeDutiesCallSize)

	s.dutyExecutor.(*MockDutyExecutor).EXPECT().ExecuteDuty(gomock.Any(), gomock.Any(), gomock.Any()).Times(executeDutiesCallSize).DoAndReturn(
		func(_ context.Context, _ *zap.Logger, duty *spectypes.ValidatorDuty) error {
			s.logger.Debug("🏃 Executing duty", zap.Any("duty", duty))

			executeDutiesBuffer <- duty

			// Once all expected duties have been received, build an array of duties and send it
			// over executeDutiesCall channel.
			if len(executeDutiesBuffer) == executeDutiesCallSize {
				var duties []*spectypes.ValidatorDuty
				for i := 0; i < executeDutiesCallSize; i++ {
					d := <-executeDutiesBuffer
					duties = append(duties, d)
				}
				executeDutiesCall <- duties
			}
			return nil
		},
	)
}

func setExecuteDutyFuncs(s *Scheduler, executeDutiesCall chan committeeDutiesMap, executeDutiesCallSize int) {
	executeDutiesBuffer := make(chan *committeeDuty, executeDutiesCallSize)

	// We are not super interested in checking the exact number of ExecuteDuty calls, hence allow
	// AnyTimes of these calls here.
	s.dutyExecutor.(*MockDutyExecutor).EXPECT().ExecuteDuty(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().DoAndReturn(
		func(ctx context.Context, _ *zap.Logger, duty *spectypes.ValidatorDuty) error {
			s.logger.Debug("🏃 Executing duty", zap.Any("duty", duty))
			return nil
		},
	)

	s.dutyExecutor.(*MockDutyExecutor).EXPECT().ExecuteCommitteeDuty(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(executeDutiesCallSize).DoAndReturn(
		func(ctx context.Context, _ *zap.Logger, committeeID spectypes.CommitteeID, duty *spectypes.CommitteeDuty) {
			s.logger.Debug("🏃 Executing committee duty", zap.Any("duty", duty))
			executeDutiesBuffer <- &committeeDuty{id: committeeID, duty: duty}

			// Check if all expected duties have been received
			if len(executeDutiesBuffer) == executeDutiesCallSize {
				// Build the array of duties
				duties := make(committeeDutiesMap)
				for i := 0; i < executeDutiesCallSize; i++ {
					d := <-executeDutiesBuffer

					if _, ok := duties[d.id]; !ok {
						duties[d.id] = d
					}
				}

				// Send the array of duties to executeDutiesCall
				executeDutiesCall <- duties
			}
		},
	)
}

func waitForDutiesFetch(
	t *testing.T,
	fetchDutiesCall chan struct{},
	timeout time.Duration,
) {
	logger := log.TestLogger(t)

	select {
	case <-fetchDutiesCall:
		logger.Debug("duties fetched")
	case <-time.After(timeout):
		require.FailNow(t, "timed out waiting for duties to be fetched")
	}
}

func waitForNoAction(
	t *testing.T,
	fetchDutiesCall chan struct{},
	executeDutiesCall chan []*spectypes.ValidatorDuty,
	timeout time.Duration,
) {
	select {
	case <-fetchDutiesCall:
		require.FailNow(t, "unexpected fetch-duties call")
	case <-executeDutiesCall:
		require.FailNow(t, "unexpected execute-duties call")
	case <-time.After(timeout):
		// No action as expected.
	}
}

func waitForDutiesExecution(
	t *testing.T,
	fetchDutiesCall chan struct{},
	executeDutiesCall chan []*spectypes.ValidatorDuty,
	timeout time.Duration,
	expectedDuties []*spectypes.ValidatorDuty,
) {
	logger := log.TestLogger(t)

	select {
	case <-fetchDutiesCall:
		require.FailNow(t, "unexpected fetch-duties call")
	case duties := <-executeDutiesCall:
		logger.Debug("duties executed", zap.Any("duties", duties))
		logger.Debug("duties expected", zap.Any("duties", expectedDuties))
		require.Len(t, duties, len(expectedDuties))
		for _, e := range expectedDuties {
			found := false
			for _, d := range duties {
				if e.Type == d.Type && e.PubKey == d.PubKey && e.ValidatorIndex == d.ValidatorIndex && e.Slot == d.Slot {
					found = true
					break
				}
			}
			require.True(t, found)
		}
		// Wait a tiny bit more to make sure no more duties are coming (mock expectations will catch that
		// if that's the case).
		time.Sleep(1 * time.Millisecond)
	case <-time.After(timeout):
		require.FailNow(t, "timed out waiting for duty to be executed")
	}
}

func waitForDutiesFetchCommittee(
	t *testing.T,
	fetchDutiesCall chan struct{},
	executeDutiesCall chan committeeDutiesMap,
	timeout time.Duration,
) {
	select {
	case <-fetchDutiesCall:
		break
	case <-executeDutiesCall:
		require.FailNow(t, "unexpected execute-duties call")
	case <-time.After(timeout):
		require.FailNow(t, "timed out waiting for duties to be fetched")
	}
}

func waitForNoActionCommittee(
	t *testing.T,
	fetchDutiesCall chan struct{},
	executeDutiesCall chan committeeDutiesMap,
	timeout time.Duration,
) {
	select {
	case <-fetchDutiesCall:
		require.FailNow(t, "unexpected fetch-duties call")
	case <-executeDutiesCall:
		require.FailNow(t, "unexpected execute-duties call")
	case <-time.After(timeout):
		// No action as expected.
	}
}

func waitForDutiesExecutionCommittee(
	t *testing.T,
	fetchDutiesCall chan struct{},
	executeDutiesCall chan committeeDutiesMap,
	timeout time.Duration,
	expectedDuties committeeDutiesMap,
) {
	select {
	case <-fetchDutiesCall:
		require.FailNow(t, "unexpected fetch-duties call")
	case actualDuties := <-executeDutiesCall:
		require.Len(t, actualDuties, len(expectedDuties))
		for eCommitteeID, eCommDuty := range expectedDuties {
			aCommDuty, ok := actualDuties[eCommitteeID]
			if !ok {
				require.FailNow(t, "missing cluster id")
			}
			require.Len(t, aCommDuty.validatorDuties(), len(eCommDuty.validatorDuties()))

			for _, e := range eCommDuty.validatorDuties() {
				found := false
				for _, d := range aCommDuty.validatorDuties() {
					if e.Type == d.Type && e.PubKey == d.PubKey && e.ValidatorIndex == d.ValidatorIndex && e.Slot == d.Slot {
						found = true
						break
					}
				}
				require.True(t, found)
			}
		}

	case <-time.After(timeout):
		require.FailNow(t, "timed out waiting for duty to be executed")
	}
}

// SafeValue is a generic type that can hold any type specified by T.
type SafeValue[T any] struct {
	mu sync.Mutex
	v  T
}

// Set sets the value of SafeValue to the specified value of type T.
func (sv *SafeValue[T]) Set(v T) {
	sv.mu.Lock()
	defer sv.mu.Unlock()
	sv.v = v
}

// Get returns the current value of SafeValue of type T.
func (sv *SafeValue[T]) Get() T {
	sv.mu.Lock()
	defer sv.mu.Unlock()
	return sv.v
}

func testRoot(value byte) phase0.Root {
	var root phase0.Root
	root[0] = value
	return root
}

func setupSchedulerForHeadEventTest(currentSlot phase0.Slot) *Scheduler {
	beaconCfg := *networkconfig.TestNetwork.Beacon
	netCfg := *networkconfig.TestNetwork
	beaconCfg.SlotDuration = time.Hour
	beaconCfg.SlotsPerEpoch = testSlotsPerEpoch
	beaconCfg.GenesisTime = time.Now().Add(-(time.Duration(currentSlot) * beaconCfg.SlotDuration) - beaconCfg.SlotDuration/2)
	netCfg.Beacon = &beaconCfg

	return &Scheduler{
		logger:              zap.NewNop(),
		netCfg:              &netCfg,
		blockPropagateDelay: 0,
		reorgCh:             make(chan ReorgEvent, reorgChannelBuffer),
		waitCond:            sync.NewCond(&sync.Mutex{}),
	}
}

func drainReorgEvents(ch chan ReorgEvent) []ReorgEvent {
	events := make([]ReorgEvent, 0, len(ch))
	for {
		select {
		case event := <-ch:
			events = append(events, event)
		default:
			return events
		}
	}
}

func TestScheduler_Run(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		// Duty executor expects deadline to be set on the parent context (see "parent-context has no deadline set").
		// This deadline needs to be large enough to not prevent tests from executing their intended flow.
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		logger := log.TestLogger(t)

		mockBeaconNode := NewMockBeaconNode(ctrl)
		mockValidatorProvider := NewMockValidatorProvider(ctrl)
		mockTicker := mockslotticker.NewMockSlotTicker(ctrl)
		// create multiple mock duty handlers
		mockDutyHandler1 := NewMockdutyHandler(ctrl)
		mockDutyHandler2 := NewMockdutyHandler(ctrl)

		mockDutyHandler1.EXPECT().HandleInitialDuties(gomock.Any()).AnyTimes()
		mockDutyHandler2.EXPECT().HandleInitialDuties(gomock.Any()).AnyTimes()

		opts := &SchedulerOptions{
			Ctx:               ctx,
			BeaconNode:        mockBeaconNode,
			NetworkConfig:     networkconfig.TestNetwork,
			ValidatorProvider: mockValidatorProvider,
			SlotTickerProvider: func() slotticker.SlotTicker {
				return mockTicker
			},
		}

		s := NewScheduler(logger, opts)
		// add multiple mock duty handlers
		s.dutyHandlers = []dutyHandler{mockDutyHandler1, mockDutyHandler2}

		mockBeaconNode.EXPECT().SubscribeToHeadEvents(ctx, "duty_scheduler", gomock.Any()).Return(nil)
		mockTicker.EXPECT().Next().Return(nil).AnyTimes()

		// setup mock duty handler expectations
		for _, mockDutyHandler := range s.dutyHandlers {
			mockDutyHandler.(*MockdutyHandler).EXPECT().Setup(gomock.Any(), gomock.Any()).Times(1)
			mockDutyHandler.(*MockdutyHandler).EXPECT().HandleDuties(gomock.Any()).
				DoAndReturn(func(ctx context.Context) {
					<-ctx.Done()
				}).
				Times(1)
			mockDutyHandler.(*MockdutyHandler).EXPECT().Name().Times(1)
			mockDutyHandler.(*MockdutyHandler).EXPECT().WaitShutdown().Times(1)
		}

		require.NoError(t, s.Start(ctx))

		// Cancel the context and test that the scheduler stops.
		cancel()
		require.NoError(t, s.Wait())
	})
}

func TestScheduler_Regression_IndicesChangeStuck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		// Duty executor expects deadline to be set on the parent context (see "parent-context has no deadline set").
		// This deadline needs to be large enough to not prevent tests from executing their intended flow.
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		logger := log.TestLogger(t)

		mockBeaconNode := NewMockBeaconNode(ctrl)
		mockValidatorProvider := NewMockValidatorProvider(ctrl)
		mockTicker := mockslotticker.NewMockSlotTicker(ctrl)
		// create multiple mock duty handlers

		opts := &SchedulerOptions{
			Ctx:               ctx,
			BeaconNode:        mockBeaconNode,
			NetworkConfig:     networkconfig.TestNetwork,
			ValidatorProvider: mockValidatorProvider,
			SlotTickerProvider: func() slotticker.SlotTicker {
				return mockTicker
			},
			IndicesChgCh: make(chan struct{}),
		}

		s := NewScheduler(logger, opts)

		// add multiple mock duty handlers
		s.dutyHandlers = []dutyHandler{NewValidatorRegistrationHandler(nil)}
		mockBeaconNode.EXPECT().SubscribeToHeadEvents(ctx, "duty_scheduler", gomock.Any()).Return(nil)
		mockTicker.EXPECT().Next().Return(nil).AnyTimes()
		err := s.Start(ctx)
		require.NoError(t, err)
		t.Cleanup(func() {
			cancel()
			require.NoError(t, s.Wait())
		})

		s.indicesChgCh <- struct{}{} // first time make fanout stuck
		select {
		case s.indicesChgCh <- struct{}{}: // second send should hang
			break
		case <-time.After(timeout):
			t.Fatal("Channel is jammed")
		}

		// Ensure in-flight fanout work is drained before cleanup cancels the scheduler.
		synctest.Wait()
	})
}

func TestScheduler_HandleHeadEvent_ReorgFlags(t *testing.T) {
	currentSlot := phase0.Slot(testSlotsPerEpoch*2 + 1)

	tests := []struct {
		name      string
		configure func(s *Scheduler, event *eth2apiv1.HeadEvent)
		expected  []ReorgEvent
	}{
		{
			name: "no root change emits no reorg",
			configure: func(s *Scheduler, event *eth2apiv1.HeadEvent) {
				currentEpoch := s.netCfg.EstimatedEpochAtSlot(event.Slot)
				s.lastEpoch = currentEpoch
				s.lastBlockRoot = testRoot(0x10)
				s.previousDutyDependentRoot = testRoot(0x20)
				s.currentDutyDependentRoot = testRoot(0x21)
				event.Block = testRoot(0x22)
				event.PreviousDutyDependentRoot = s.previousDutyDependentRoot
				event.CurrentDutyDependentRoot = s.currentDutyDependentRoot
			},
			expected: []ReorgEvent{},
		},
		{
			name: "epoch transition emits previous epoch reorg",
			configure: func(s *Scheduler, event *eth2apiv1.HeadEvent) {
				currentEpoch := s.netCfg.EstimatedEpochAtSlot(event.Slot)
				s.lastEpoch = currentEpoch - 1
				s.lastBlockRoot = testRoot(0x11)
				s.previousDutyDependentRoot = testRoot(0x01)
				s.currentDutyDependentRoot = testRoot(0x02)
				event.Block = testRoot(0x12)
				event.PreviousDutyDependentRoot = testRoot(0x03)
				event.CurrentDutyDependentRoot = s.lastBlockRoot
			},
			expected: []ReorgEvent{{
				CurrentDutyDependentRootChanged:  false,
				PreviousDutyDependentRootChanged: true,
			}},
		},
		{
			name: "same epoch previous root change emits previous epoch reorg",
			configure: func(s *Scheduler, event *eth2apiv1.HeadEvent) {
				currentEpoch := s.netCfg.EstimatedEpochAtSlot(event.Slot)
				s.lastEpoch = currentEpoch
				s.lastBlockRoot = testRoot(0x13)
				s.previousDutyDependentRoot = testRoot(0x04)
				s.currentDutyDependentRoot = testRoot(0x05)
				event.Block = testRoot(0x14)
				event.PreviousDutyDependentRoot = testRoot(0x06)
				event.CurrentDutyDependentRoot = s.currentDutyDependentRoot
			},
			expected: []ReorgEvent{{
				CurrentDutyDependentRootChanged:  false,
				PreviousDutyDependentRootChanged: true,
			}},
		},
		{
			name: "epoch transition emits current epoch reorg",
			configure: func(s *Scheduler, event *eth2apiv1.HeadEvent) {
				currentEpoch := s.netCfg.EstimatedEpochAtSlot(event.Slot)
				s.lastEpoch = currentEpoch - 1
				s.lastBlockRoot = testRoot(0x22)
				s.previousDutyDependentRoot = testRoot(0x23)
				s.currentDutyDependentRoot = testRoot(0x24)
				event.Block = testRoot(0x25)
				event.PreviousDutyDependentRoot = s.currentDutyDependentRoot
				event.CurrentDutyDependentRoot = testRoot(0x26)
			},
			expected: []ReorgEvent{{
				CurrentDutyDependentRootChanged:  true,
				PreviousDutyDependentRootChanged: false,
			}},
		},
		{
			name: "same epoch current root change emits current epoch reorg",
			configure: func(s *Scheduler, event *eth2apiv1.HeadEvent) {
				currentEpoch := s.netCfg.EstimatedEpochAtSlot(event.Slot)
				s.lastEpoch = currentEpoch
				s.lastBlockRoot = testRoot(0x15)
				s.previousDutyDependentRoot = testRoot(0x07)
				s.currentDutyDependentRoot = testRoot(0x08)
				event.Block = testRoot(0x16)
				event.PreviousDutyDependentRoot = s.previousDutyDependentRoot
				event.CurrentDutyDependentRoot = testRoot(0x09)
			},
			expected: []ReorgEvent{{
				CurrentDutyDependentRootChanged:  true,
				PreviousDutyDependentRootChanged: false,
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := setupSchedulerForHeadEventTest(currentSlot)
			event := &eth2apiv1.HeadEvent{Slot: currentSlot}

			tt.configure(s, event)
			s.HandleHeadEvent()(t.Context(), event)

			require.Equal(t, tt.expected, drainReorgEvents(s.reorgCh))
		})
	}
}

func TestScheduler_HandleHeadEvent_DoesNotBlockWithoutReorgConsumer(t *testing.T) {
	currentSlot := phase0.Slot(testSlotsPerEpoch*2 + 2)
	s := setupSchedulerForHeadEventTest(currentSlot)
	s.lastEpoch = s.netCfg.EstimatedEpochAtSlot(currentSlot)
	s.lastBlockRoot = testRoot(0x17)
	s.previousDutyDependentRoot = testRoot(0x0a)
	s.currentDutyDependentRoot = testRoot(0x0b)

	event := &eth2apiv1.HeadEvent{
		Slot:                      currentSlot,
		Block:                     testRoot(0x18),
		PreviousDutyDependentRoot: testRoot(0x0c),
		CurrentDutyDependentRoot:  testRoot(0x0d),
	}

	done := make(chan struct{})
	go func() {
		s.HandleHeadEvent()(t.Context(), event)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(noActionTimeout):
		t.Fatal("HandleHeadEvent blocked on reorg send")
	}

	require.Equal(t, []ReorgEvent{{
		CurrentDutyDependentRootChanged:  true,
		PreviousDutyDependentRootChanged: true,
	}}, drainReorgEvents(s.reorgCh))
}

// TestScheduler_ExecuteCommitteeDuties_ShutdownWakesWait checks that a committee duty waiting for the
// head event does not keep the scheduler waiting forever when the context is canceled: the wait wakes
// up, the duty is not executed, and the background task finishes.
func TestScheduler_ExecuteCommitteeDuties_ShutdownWakesWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		netCfg := *networkconfig.TestNetwork
		beaconCfg := *networkconfig.TestNetwork.Beacon
		// synctest starts the clock in 2000, so anchor genesis at the bubble's current time.
		beaconCfg.GenesisTime = time.Now()
		netCfg.Beacon = &beaconCfg
		// No EXPECT calls on the executor: executing the duty after cancellation would fail the test.
		s := &Scheduler{
			logger:       zap.NewNop(),
			ctx:          ctx,
			netCfg:       &netCfg,
			waitCond:     sync.NewCond(&sync.Mutex{}),
			dutyExecutor: NewMockDutyExecutor(ctrl),
			headSlot:     0,
		}

		slot := phase0.Slot(100)
		committeeID := spectypes.CommitteeID{1}
		duties := committeeDutiesMap{
			committeeID: &committeeDuty{
				id:   committeeID,
				duty: &spectypes.CommitteeDuty{Slot: slot},
			},
		}

		done := make(chan struct{})
		go func() {
			s.ExecuteCommitteeDuties(ctx, duties, netCfg.SlotStartTime(slot+phase0.Slot(netCfg.SlotsPerEpoch)+1))
			s.backgroundTasks.Wait()
			close(done)
		}()

		// Let the duty goroutine reach the wait on the condition variable.
		synctest.Wait()

		cancel()
		synctest.Wait()

		select {
		case <-done:
		default:
			t.Fatal("committee duty goroutine is still waiting after the scheduler context was canceled")
		}
	})
}

// TestScheduler_ExecuteCommitteeDuties_ExecutesAfterHeadSlot checks that the wait still lets the duty run
// once the head slot has reached the duty slot while the context is live.
func TestScheduler_ExecuteCommitteeDuties_ExecutesAfterHeadSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		netCfg := *networkconfig.TestNetwork
		beaconCfg := *networkconfig.TestNetwork.Beacon
		// synctest starts the clock in 2000, so anchor genesis at the bubble's current time.
		beaconCfg.GenesisTime = time.Now()
		netCfg.Beacon = &beaconCfg

		slot := phase0.Slot(100)
		committeeID := spectypes.CommitteeID{1}
		duty := &spectypes.CommitteeDuty{Slot: slot}

		dutyExecutor := NewMockDutyExecutor(ctrl)
		dutyExecutor.EXPECT().
			ExecuteCommitteeDuty(gomock.Any(), gomock.Any(), committeeID, duty).
			Times(1)

		s := &Scheduler{
			logger:       zap.NewNop(),
			ctx:          ctx,
			netCfg:       &netCfg,
			waitCond:     sync.NewCond(&sync.Mutex{}),
			dutyExecutor: dutyExecutor,
			headSlot:     slot,
		}
		duties := committeeDutiesMap{
			committeeID: &committeeDuty{id: committeeID, duty: duty},
		}

		s.ExecuteCommitteeDuties(ctx, duties, netCfg.SlotStartTime(slot+phase0.Slot(netCfg.SlotsPerEpoch)+1))
		s.backgroundTasks.Wait()
	})
}
