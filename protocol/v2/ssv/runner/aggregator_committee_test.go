package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	spectestingutils "github.com/ssvlabs/ssv-spec/types/testingutils"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/protocol/v2/blockchain/beacon"
	"github.com/ssvlabs/ssv/protocol/v2/qbft/roundtimer"
	"github.com/ssvlabs/ssv/protocol/v2/ssv"
	protocoltesting "github.com/ssvlabs/ssv/protocol/v2/testing"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/protocol/v2/types/ssvtestingutils"
	"github.com/ssvlabs/ssv/ssvsigner"
	"github.com/ssvlabs/ssv/ssvsigner/ekm"
	"github.com/ssvlabs/ssv/ssvsigner/web3signer"
)

// faultyAggregateSubmitBeacon wraps the testing beacon node and forces the aggregate-selection-proof
// submission to fail, so we can exercise the terminal post-quorum "submit failed" path in
// AggregatorCommitteeRunner.ProcessPostConsensus. All other beacon behavior is inherited unchanged
// via the embedded *BeaconNodeWrapped (method promotion).
type faultyAggregateSubmitBeacon struct {
	*protocoltesting.BeaconNodeWrapped
	submitErr error
}

func (b *faultyAggregateSubmitBeacon) SubmitSignedAggregateSelectionProof(_ context.Context, _ *spec.VersionedSignedAggregateAndProof) error {
	return b.submitErr
}

type aggregatorCommitteeRunnerEnv struct {
	logger    *zap.Logger
	runner    *AggregatorCommitteeRunner
	network   *protocoltesting.TestingNetwork
	keySetMap map[phase0.ValidatorIndex]*spectestingutils.TestKeySet
	sampleKey *spectestingutils.TestKeySet
}

// newAggregatorCommitteeRunnerEnv builds an AggregatorCommitteeRunner wired to the supplied beacon
// node, mirroring newCommitteeRunnerEnv. The beacon is injected so a test can substitute a faulty one.
func newAggregatorCommitteeRunnerEnv(
	t *testing.T,
	validatorIndices []int,
	beaconNode beacon.BeaconNode,
) *aggregatorCommitteeRunnerEnv {
	t.Helper()

	keySetMap := spectestingutils.KeySetMapForValidatorIndexList(validatorIndices)
	sampleKey := keySetMap[phase0.ValidatorIndex(validatorIndices[0])]
	shareMap := spectestingutils.ShareMapFromKeySetMap(keySetMap)

	msgID := spectestingutils.AggregatorCommitteeMsgIDForKeySet(sampleKey)
	network := protocoltesting.NewTestingNetwork(1, sampleKey.OperatorKeys[1])
	logger := zaptest.NewLogger(t)
	signer := ekm.NewTestingKeyManagerAdapter(spectestingutils.NewTestingKeyManager())

	config := protocoltesting.TestingConfig(logger, sampleKey)
	config.Network = network
	ctrl := protocoltesting.NewTestingQBFTController(
		sampleKey,
		msgID[:],
		spectestingutils.TestingCommitteeMember(sampleKey),
		config,
		false,
	)

	// The fixtures stamp Electra on duties at slots TestNetwork places in Fulu. Push Fulu out so those slots
	// resolve to Electra, the fork the value check pins the value's Version to.
	netCfg := cloneTestNetworkConfig()
	fulu := netCfg.Beacon.Forks[spec.DataVersionFulu]
	fulu.Epoch = math.MaxUint64
	netCfg.Beacon.Forks[spec.DataVersionFulu] = fulu

	runnerI, err := NewAggregatorCommitteeRunner(AggregatorCommitteeRunnerOptions{
		BaseRunnerOptions: BaseRunnerOptions{
			NetworkConfig:  netCfg,
			Share:          shareMap,
			Beacon:         beaconNode,
			Network:        network,
			Signer:         signer,
			OperatorSigner: spectestingutils.NewOperatorSigner(sampleKey, 1),
		},
		QBFTController: ctrl,
	})
	require.NoError(t, err)

	arunner := runnerI.(*AggregatorCommitteeRunner)
	arunner.SetQBFTRoundTimerF(func(_ context.Context, _ *zap.Logger, _ phase0.Slot) ssv.QBFTRoundTimer {
		return roundtimer.NewTestingTimer()
	})

	return &aggregatorCommitteeRunnerEnv{
		logger:    logger,
		runner:    arunner,
		network:   network,
		keySetMap: keySetMap,
		sampleKey: sampleKey,
	}
}

// startAndFeedThroughConsensus starts the duty and feeds the pre-consensus and consensus messages from
// the spec fixtures (everything except post-consensus), leaving the runner decided and ready to process
// post-consensus. It returns a channel that observes the duty's conclusion and the first error
// ProcessConsensus returns.
func (e *aggregatorCommitteeRunnerEnv) startAndFeedThroughConsensus(t *testing.T, ctx context.Context, duty *spectypes.AggregatorCommitteeDuty, version spec.DataVersion) (chan dutyConclusion, error) {
	t.Helper()

	require.NoError(t, e.runner.StartNewDuty(ctx, e.logger, duty, e.sampleKey.Threshold))
	concluded := observeDutyConclusion(e.runner.BaseRunner)

	for _, msg := range ssvtestingutils.AggregatorCommitteeInputForDuty(duty, e.keySetMap, version) {
		switch msg.SSVMessage.MsgType {
		case spectypes.SSVConsensusMsgType:
			if err := e.runner.ProcessConsensus(ctx, e.logger, msg); err != nil {
				return concluded, err
			}
		case spectypes.SSVPartialSignatureMsgType:
			psig := &spectypes.PartialSignatureMessages{}
			require.NoError(t, psig.Decode(msg.SSVMessage.Data))
			if psig.Type != spectypes.PostConsensusPartialSig {
				require.NoError(t, e.runner.ProcessPreConsensus(ctx, e.logger, psig))
			}
		default:
		}
	}
	return concluded, nil
}

// postConsensusValidators returns, in ascending order, the validators the runner broadcast post-consensus partial
// signatures for. It fails the test if the runner broadcast more than one post-consensus message, or one with no
// partials.
func (e *aggregatorCommitteeRunnerEnv) postConsensusValidators(t *testing.T) []phase0.ValidatorIndex {
	t.Helper()

	var validators []phase0.ValidatorIndex
	broadcasts := 0
	for _, msg := range partialSigBroadcasts(e.network.BroadcastedMsgs) {
		if psig := decodeBroadcastedPartialSig(t, msg); psig.Type == spectypes.PostConsensusPartialSig {
			broadcasts++
			require.NotEmpty(t, psig.Messages, "a post-consensus message with no partials")
			for _, partial := range psig.Messages {
				validators = append(validators, partial.ValidatorIndex)
			}
		}
	}
	require.LessOrEqual(t, broadcasts, 1, "at most one post-consensus message per duty")
	slices.Sort(validators)
	return slices.Compact(validators)
}

// The runner's value check pins the value's Version to the fork of the duty it runs (see
// NewAggregatorCommitteeChecker): skipped before a duty starts, a value for another fork is rejected once one runs.
func TestAggregatorCommitteeRunnerValCheck_PinsVersionToDutySlotFork(t *testing.T) {
	const version = spec.DataVersionElectra

	env := newAggregatorCommitteeRunnerEnv(t, []int{1}, protocoltesting.NewTestingBeaconNodeWrapped())
	duty := ssvtestingutils.TestingAggregatorCommitteeDutyForValidators([]int{1}, []int{}, version)
	cd := ssvtestingutils.TestAggregatorCommitteeConsensusDataForDuty(duty, version, nil)
	value := func(version spec.DataVersion) []byte {
		cd.Version = version
		encoded, err := cd.Encode()
		require.NoError(t, err)
		return encoded
	}

	require.Zero(t, env.runner.RunningDutySlot())
	require.NoError(t, env.runner.ValCheck.CheckValue(value(spec.DataVersionFulu)))

	env.runner.State = NewRunnerState(env.sampleKey.Threshold, duty)
	require.Equal(t, duty.DutySlot(), env.runner.RunningDutySlot())
	require.NoError(t, env.runner.ValCheck.CheckValue(value(version)))
	require.ErrorContains(t, env.runner.ValCheck.CheckValue(value(spec.DataVersionFulu)), "value version does not match slot fork")
}

// An error after the instance decides — here an aggregate can't be signed — leaves the duty open with the failure
// noted: the other operators' partials can still complete it, and the watcher reports the failure only if not.
func TestAggregatorCommitteeRunnerProcessConsensus_NotesFailureAfterDecision(t *testing.T) {
	const version = spec.DataVersionElectra

	env := newAggregatorCommitteeRunnerEnv(t, []int{1}, protocoltesting.NewTestingBeaconNodeWrapped())
	env.runner.signer = failingDomainSigner{BeaconSigner: env.runner.signer, domain: spectypes.DomainAggregateAndProof}
	duty := ssvtestingutils.TestingAggregatorCommitteeDutyForValidators([]int{1}, []int{}, version)

	concluded, err := env.startAndFeedThroughConsensus(t, t.Context(), duty, version)
	require.ErrorContains(t, err, "signing failed")
	requireNotedFailure(t, env.runner.BaseRunner, concluded, "signing failed")
}

// A signing failure skips only the failing entries: the rest are still broadcast, whether a whole role fails, as
// every Gloas aggregate does with a Web3Signer older than 26.9.0, or one of its validators. The failure is still
// returned and noted for the watcher.
func TestAggregatorCommitteeRunnerProcessConsensus_SigningFailureKeepsOtherPartials(t *testing.T) {
	const version = spec.DataVersionElectra

	// Validator 1 fails to sign under failDomain: alone in its role in the first two cases, one of two in the others.
	tests := []struct {
		name         string
		aggregators  []int
		contributors []int
		failDomain   phase0.DomainType
		wantErr      string
		wantSigned   []phase0.ValidatorIndex
	}{
		{
			name:         "aggregator fails",
			aggregators:  []int{1},
			contributors: []int{2},
			failDomain:   spectypes.DomainAggregateAndProof,
			wantErr:      "failed to sign aggregate and proof for validator 1",
			wantSigned:   []phase0.ValidatorIndex{2},
		},
		{
			name:         "contributor fails",
			aggregators:  []int{2},
			contributors: []int{1},
			failDomain:   spectypes.DomainContributionAndProof,
			wantErr:      "failed to sign contribution and proof for validator 1",
			wantSigned:   []phase0.ValidatorIndex{2},
		},
		{
			name:         "one of two aggregators fails",
			aggregators:  []int{1, 2},
			contributors: []int{3},
			failDomain:   spectypes.DomainAggregateAndProof,
			wantErr:      "failed to sign aggregate and proof for validator 1",
			wantSigned:   []phase0.ValidatorIndex{2, 3},
		},
		{
			name:         "one of two contributors fails",
			aggregators:  []int{3},
			contributors: []int{1, 2},
			failDomain:   spectypes.DomainContributionAndProof,
			wantErr:      "failed to sign contribution and proof for validator 1",
			wantSigned:   []phase0.ValidatorIndex{2, 3},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newAggregatorCommitteeRunnerEnv(t, []int{1, 2, 3}, protocoltesting.NewTestingBeaconNodeWrapped())
			env.runner.signer = failingDomainSigner{
				BeaconSigner: env.runner.signer,
				domain:       tt.failDomain,
				pubKey:       phase0.BLSPubKey(env.runner.Share[1].SharePubKey),
			}
			duty := ssvtestingutils.TestingAggregatorCommitteeDutyForValidators(tt.aggregators, tt.contributors, version)

			concluded, err := env.startAndFeedThroughConsensus(t, t.Context(), duty, version)
			require.ErrorContains(t, err, tt.wantErr)
			requireNotedFailure(t, env.runner.BaseRunner, concluded, "signing failed")
			require.Equal(t, tt.wantSigned, env.postConsensusValidators(t))
		})
	}
}

// A signing timeout means the signer isn't answering, so ProcessConsensus stops signing rather than waiting out a
// timeout for each remaining aggregate and contribution. Any failure but a refusal that took slowSigningFailure counts
// as one, as when a server behind the signer times out. The entries signed before the stop are still broadcast, and
// the failure is still returned and noted for the watcher.
func TestAggregatorCommitteeRunnerProcessConsensus_SigningTimeoutStopsSigning(t *testing.T) {
	const version = spec.DataVersionElectra

	// Validators 1 and 2 are both aggregators and contributors, and the aggregates are signed first.
	tests := []struct {
		name          string
		timeoutDomain phase0.DomainType
		slow          bool
		wantCause     error
		wantErr       string
		wantSigned    []phase0.ValidatorIndex
	}{
		{
			name:          "aggregate times out",
			timeoutDomain: spectypes.DomainAggregateAndProof,
			wantCause:     context.DeadlineExceeded,
			wantErr:       "failed to sign aggregate and proof for validator 1",
		},
		{
			name:          "contribution times out",
			timeoutDomain: spectypes.DomainContributionAndProof,
			wantCause:     context.DeadlineExceeded,
			wantErr:       "failed to sign contribution and proof for validator 1",
			wantSigned:    []phase0.ValidatorIndex{1, 2}, // their aggregates
		},
		{
			name:          "aggregate fails slowly",
			timeoutDomain: spectypes.DomainAggregateAndProof,
			slow:          true,
			wantCause:     errSlowSigningFailure,
			wantErr:       "failed to sign aggregate and proof for validator 1",
		},
		{
			name:          "contribution fails slowly",
			timeoutDomain: spectypes.DomainContributionAndProof,
			slow:          true,
			wantCause:     errSlowSigningFailure,
			wantErr:       "failed to sign contribution and proof for validator 1",
			wantSigned:    []phase0.ValidatorIndex{1, 2}, // their aggregates
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel() // a slow failure takes slowSigningFailure

			env := newAggregatorCommitteeRunnerEnv(t, []int{1, 2}, protocoltesting.NewTestingBeaconNodeWrapped())
			signer := &hangingSigner{BeaconSigner: env.runner.signer, domain: tt.timeoutDomain, slow: tt.slow}
			env.runner.signer = signer
			duty := ssvtestingutils.TestingAggregatorCommitteeDutyForValidators([]int{1, 2}, []int{1, 2}, version)

			concluded, err := env.startAndFeedThroughConsensus(t, t.Context(), duty, version)
			require.ErrorIs(t, err, tt.wantCause)
			require.ErrorContains(t, err, tt.wantErr)
			requireNotedFailure(t, env.runner.BaseRunner, concluded, tt.wantErr)

			require.EqualValues(t, 1, signer.asked.Load(), "signing must stop after the first timeout")
			require.Equal(t, tt.wantSigned, env.postConsensusValidators(t))
		})
	}
}

// Once the duty's context ends, as on shutdown, the remote signer fails every request at once, so ProcessConsensus
// stops signing as on a timeout. A cancellation isn't the duty's failure, so it's returned but not noted.
func TestAggregatorCommitteeRunnerProcessConsensus_CanceledContextStopsSigning(t *testing.T) {
	const version = spec.DataVersionElectra

	// Validators 1 and 2 are both aggregators and contributors, and the aggregates are signed first.
	tests := []struct {
		name         string
		cancelDomain phase0.DomainType
		wantErr      string
		wantSigned   []phase0.ValidatorIndex
	}{
		{
			name:         "canceled while signing an aggregate",
			cancelDomain: spectypes.DomainAggregateAndProof,
			wantErr:      "failed to sign aggregate and proof for validator 1",
		},
		{
			name:         "canceled while signing a contribution",
			cancelDomain: spectypes.DomainContributionAndProof,
			wantErr:      "failed to sign contribution and proof for validator 1",
			wantSigned:   []phase0.ValidatorIndex{1, 2}, // their aggregates
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			env := newAggregatorCommitteeRunnerEnv(t, []int{1, 2}, protocoltesting.NewTestingBeaconNodeWrapped())
			signer := &hangingSigner{BeaconSigner: env.runner.signer, domain: tt.cancelDomain, endCtx: cancel}
			env.runner.signer = signer
			duty := ssvtestingutils.TestingAggregatorCommitteeDutyForValidators([]int{1, 2}, []int{1, 2}, version)

			concluded, err := env.startAndFeedThroughConsensus(t, ctx, duty, version)
			require.ErrorIs(t, err, context.Canceled)
			require.ErrorContains(t, err, tt.wantErr)
			require.Empty(t, concluded, "the duty stays open")
			require.Empty(t, env.runner.dutyFailureNoted, "a cancellation isn't noted")

			require.EqualValues(t, 1, signer.asked.Load(), "signing must stop once the context ends")
			require.Equal(t, tt.wantSigned, env.postConsensusValidators(t))
		})
	}
}

// Signing goes on past a slow request the signer answered: a refusal never counts as a timeout, however long it
// took, and each request is timed on its own, so a slow aggregate doesn't make a prompt contribution failure count
// as one.
func TestAggregatorCommitteeRunnerProcessConsensus_SlowAnswerKeepsSigning(t *testing.T) {
	t.Parallel() // each case takes slowSigningFailure

	const version = spec.DataVersionElectra
	refusal := signerRefusal(t)

	// Validator 1 is the aggregator, validators 1 and 2 are the contributors, and the aggregate is signed first.
	tests := []struct {
		name       string
		signer     func(ekm.BeaconSigner) ekm.BeaconSigner
		wantErr    string
		wantSigned []phase0.ValidatorIndex
	}{
		{
			name: "aggregate refused slowly",
			signer: func(s ekm.BeaconSigner) ekm.BeaconSigner {
				return slowSigner{BeaconSigner: s, domain: spectypes.DomainAggregateAndProof, err: refusal}
			},
			wantErr:    "failed to sign aggregate and proof for validator 1",
			wantSigned: []phase0.ValidatorIndex{1, 2}, // their contributions
		},
		{
			name: "contribution fails at once after a slow aggregate",
			signer: func(s ekm.BeaconSigner) ekm.BeaconSigner {
				slow := slowSigner{BeaconSigner: s, domain: spectypes.DomainAggregateAndProof}
				return &failingOnceSigner{BeaconSigner: slow, domain: spectypes.DomainContributionAndProof}
			},
			wantErr:    "failed to sign contribution and proof for validator 1",
			wantSigned: []phase0.ValidatorIndex{1, 2}, // validator 1's aggregate, validator 2's contributions
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := newAggregatorCommitteeRunnerEnv(t, []int{1, 2}, protocoltesting.NewTestingBeaconNodeWrapped())
			env.runner.signer = tt.signer(env.runner.signer)
			duty := ssvtestingutils.TestingAggregatorCommitteeDutyForValidators([]int{1}, []int{1, 2}, version)

			concluded, err := env.startAndFeedThroughConsensus(t, t.Context(), duty, version)
			require.ErrorContains(t, err, tt.wantErr)
			requireNotedFailure(t, env.runner.BaseRunner, concluded, tt.wantErr)
			require.Equal(t, tt.wantSigned, env.postConsensusValidators(t))
		})
	}
}

// errSlowSigningFailure is the error a slow hangingSigner fails with: ssv-signer's answer when its own request to
// Web3Signer times out.
var errSlowSigningFailure = errors.New("500 Internal Server Error")

// hangingSigner never answers a signing request under domain in time: each one ends with its timeout, with
// errSlowSigningFailure after slowSigningFailure if slow is set, or by ending the duty's context if endCtx is set.
// It counts the requests.
type hangingSigner struct {
	ekm.BeaconSigner
	domain phase0.DomainType
	slow   bool
	endCtx context.CancelFunc
	asked  atomic.Int32
}

func (s *hangingSigner) SignBeaconObject(
	ctx context.Context,
	obj spectypes.HashRoot,
	domain phase0.Domain,
	pubKey phase0.BLSPubKey,
	slot phase0.Slot,
	signatureDomain phase0.DomainType,
) (spectypes.Signature, phase0.Root, error) {
	if signatureDomain != s.domain {
		return s.BeaconSigner.SignBeaconObject(ctx, obj, domain, pubKey, slot, signatureDomain)
	}
	s.asked.Add(1)
	err := context.DeadlineExceeded
	switch {
	case s.slow:
		time.Sleep(slowSigningFailure)
		err = errSlowSigningFailure
	case s.endCtx != nil:
		s.endCtx()
		err = ctx.Err()
	}
	return nil, phase0.Root{}, fmt.Errorf("remote signer: request failed: %w", err)
}

// signerRefusal returns the error the remote key manager fails with when ssv-signer relays Web3Signer's refusal of a
// request, e.g. of AGGREGATE_AND_PROOF_V2 by a Web3Signer older than 26.9.0.
func signerRefusal(t *testing.T) error {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	_, err := ssvsigner.NewClient(server.URL).Sign(t.Context(), phase0.BLSPubKey{}, web3signer.SignRequest{})
	require.Error(t, err)
	return fmt.Errorf("remote signer: %w", err)
}

// slowSigner answers every signing request under domain only after slowSigningFailure: with err if set, or else with
// the embedded signer's answer.
type slowSigner struct {
	ekm.BeaconSigner
	domain phase0.DomainType
	err    error
}

func (s slowSigner) SignBeaconObject(
	ctx context.Context,
	obj spectypes.HashRoot,
	domain phase0.Domain,
	pubKey phase0.BLSPubKey,
	slot phase0.Slot,
	signatureDomain phase0.DomainType,
) (spectypes.Signature, phase0.Root, error) {
	if signatureDomain == s.domain {
		time.Sleep(slowSigningFailure)
		if s.err != nil {
			return nil, phase0.Root{}, s.err
		}
	}
	return s.BeaconSigner.SignBeaconObject(ctx, obj, domain, pubKey, slot, signatureDomain)
}

// failingOnceSigner fails the first signing request under domain at once, and passes the others to the embedded
// signer.
type failingOnceSigner struct {
	ekm.BeaconSigner
	domain phase0.DomainType
	failed atomic.Bool
}

func (s *failingOnceSigner) SignBeaconObject(
	ctx context.Context,
	obj spectypes.HashRoot,
	domain phase0.Domain,
	pubKey phase0.BLSPubKey,
	slot phase0.Slot,
	signatureDomain phase0.DomainType,
) (spectypes.Signature, phase0.Root, error) {
	if signatureDomain == s.domain && s.failed.CompareAndSwap(false, true) {
		return nil, phase0.Root{}, errors.New("signing failed")
	}
	return s.BeaconSigner.SignBeaconObject(ctx, obj, domain, pubKey, slot, signatureDomain)
}

// postConsensusMsgsFromFixture returns the (valid) post-consensus PartialSignatureMessages from signers
// 1..3 for the duty — the same messages AggregatorCommitteeInputForDuty carries.
func postConsensusMsgsFromFixture(duty *spectypes.AggregatorCommitteeDuty, ksMap map[phase0.ValidatorIndex]*spectestingutils.TestKeySet, version spec.DataVersion) []*spectypes.PartialSignatureMessages {
	msgs := make([]*spectypes.PartialSignatureMessages, 0, 3)
	for id := spectypes.OperatorID(1); id <= 3; id++ {
		msgs = append(msgs, ssvtestingutils.PostConsensusAggregatorCommitteeMsgForDuty(duty, ksMap, id, version))
	}
	return msgs
}

// TestAggregatorCommitteeRunnerProcessPostConsensus_MarksFailedOnSubmitError asserts that a beacon
// submit failure (a terminal post-quorum error) concludes the duty as failed — not left to surface
// as a false "stuck".
func TestAggregatorCommitteeRunnerProcessPostConsensus_MarksFailedOnSubmitError(t *testing.T) {
	ctx := t.Context()
	const version = spec.DataVersionElectra

	base := protocoltesting.NewTestingBeaconNodeWrapped().(*protocoltesting.BeaconNodeWrapped)
	submitErr := errors.New("beacon rejected aggregate")
	faulty := &faultyAggregateSubmitBeacon{BeaconNodeWrapped: base, submitErr: submitErr}

	env := newAggregatorCommitteeRunnerEnv(t, []int{1}, faulty)
	duty := ssvtestingutils.TestingAggregatorCommitteeDutyForValidators([]int{1}, []int{}, version)

	concluded, err := env.startAndFeedThroughConsensus(t, ctx, duty, version)
	require.NoError(t, err)

	var postConsensusErr error
	for _, psig := range postConsensusMsgsFromFixture(duty, env.keySetMap, version) {
		if err := env.runner.ProcessPostConsensus(ctx, env.logger, psig); err != nil {
			postConsensusErr = err
		}
	}

	require.ErrorIs(t, postConsensusErr, submitErr, "submit failure should surface from ProcessPostConsensus")

	select {
	case c := <-concluded:
		require.Equal(t, dutyOutcomeFailed, c.outcome, "a terminal submit failure must be classified failed")
		require.ErrorIs(t, c.reason, submitErr)
	default:
		t.Fatal("expected a failed duty conclusion, got none")
	}
	require.False(t, env.runner.State.Succeeded, "a failed duty must not be marked succeeded")
}

// TestAggregatorCommitteeRunnerProcessPostConsensus_MarksFailedOnNoBeaconObjects pins the
// empty-objects terminal as an invariant violation, NOT a benign no-op: beaconObjects is built purely
// from the decided value (every construction error surfaced), and a decided value with zero
// aggregators and zero contributors is rejected by ValidateAggregatorCommitteeConsensusData before
// it can ever be stored as decided. So reaching the branch means decided-value validation was
// bypassed or regressed — it must conclude failed (loud, via the outcome watcher's warn) while still
// carrying the sentinel for the queue's terminal-drop handling. The test necessarily hand-installs
// State.DecidedValue to force the condition, because the normal flow cannot produce it.
func TestAggregatorCommitteeRunnerProcessPostConsensus_MarksFailedOnNoBeaconObjects(t *testing.T) {
	ctx := t.Context()
	const version = spec.DataVersionElectra

	base := protocoltesting.NewTestingBeaconNodeWrapped().(*protocoltesting.BeaconNodeWrapped)
	env := newAggregatorCommitteeRunnerEnv(t, []int{1}, base)
	duty := ssvtestingutils.TestingAggregatorCommitteeDutyForValidators([]int{1}, []int{}, version)

	concluded, err := env.startAndFeedThroughConsensus(t, ctx, duty, version)
	require.NoError(t, err)

	emptyDecided := &spectypes.AggregatorCommitteeConsensusData{Version: version}
	encoded, err := emptyDecided.Encode()
	require.NoError(t, err)
	env.runner.State.DecidedValue = encoded

	var postConsensusErr error
	for _, psig := range postConsensusMsgsFromFixture(duty, env.keySetMap, version) {
		if err := env.runner.ProcessPostConsensus(ctx, env.logger, psig); err != nil {
			postConsensusErr = err
		}
	}

	require.ErrorIs(t, postConsensusErr, ErrNoValidDutiesToExecute, "the sentinel must surface so the queue drops the message and terminates the runner")
	require.ErrorIs(t, postConsensusErr, ErrDutyInvariantViolation, "the invariant marker must ride along so the queue keeps the trace span red instead of green")

	select {
	case c := <-concluded:
		require.Equal(t, dutyOutcomeFailed, c.outcome, "empty beacon objects from decided data is an invariant violation and must conclude failed")
		require.ErrorIs(t, c.reason, ErrNoValidDutiesToExecute)
		require.ErrorIs(t, c.reason, ErrDutyInvariantViolation)
	default:
		t.Fatal("expected a failed duty conclusion, got none")
	}
	require.False(t, env.runner.State.Succeeded, "an invariant violation must not be marked succeeded")
}

// TestAggregatorCommitteeRunnerProcessPostConsensus_DoesNotMarkFailedOnInvalidSigs asserts that the
// recoverable reconstruct-invalid-signatures case is NOT concluded failed: the root can later re-cross
// quorum on a subsequent message, so concluding here would mask a duty that still completes.
func TestAggregatorCommitteeRunnerProcessPostConsensus_DoesNotMarkFailedOnInvalidSigs(t *testing.T) {
	ctx := t.Context()
	const version = spec.DataVersionElectra

	base := protocoltesting.NewTestingBeaconNodeWrapped().(*protocoltesting.BeaconNodeWrapped)
	env := newAggregatorCommitteeRunnerEnv(t, []int{1}, base)
	duty := ssvtestingutils.TestingAggregatorCommitteeDutyForValidators([]int{1}, []int{}, version)

	concluded, err := env.startAndFeedThroughConsensus(t, ctx, duty, version)
	require.NoError(t, err)

	// Corrupt the beacon partial signatures. For the aggregator role, ValidatePostConsensusMsg only
	// checks message structure (not the beacon sigs), so these still reach optimistic quorum, then
	// ReconstructBeaconSig fails → the runner reports PostConsensusQuorumWithInvalidSignatures.
	var postConsensusErr error
	for _, psig := range postConsensusMsgsFromFixture(duty, env.keySetMap, version) {
		for _, m := range psig.Messages {
			m.PartialSignature = bytes.Repeat([]byte{0xEE}, len(m.PartialSignature))
		}
		if err := env.runner.ProcessPostConsensus(ctx, env.logger, psig); err != nil {
			postConsensusErr = err
		}
	}

	require.Error(t, postConsensusErr, "invalid signatures should surface an error")
	var specErr *spectypes.Error
	require.ErrorAs(t, postConsensusErr, &specErr)
	require.Equal(t, spectypes.PostConsensusQuorumWithInvalidSignatures, specErr.Code,
		"invalid-sigs must carry the spec code")
	require.True(t, isRecoverableReconstructError(postConsensusErr),
		"the spec code must not hide the recoverableReconstructError tag")

	require.Empty(t, concluded, "a recoverable invalid-sigs error must NOT conclude the duty")
	require.False(t, env.runner.State.Succeeded)
}

// TestAggregatorCommitteeRunnerProcessPostConsensus_RecoverableInvalidSigsThenSucceeds is the
// regression test for the last coverage gap on #2919/#2918: a quorum that optimistically crosses
// threshold but contains one non-deserializable partial signature must NOT conclude the duty (the
// offending signer is dropped by FallBackAndVerifyEachSignature, so the root falls back below
// quorum and the duty is left un-marked, recoverable), and a subsequent valid partial signature that
// re-crosses quorum must let the duty conclude succeeded. This mirrors
// TestCommitteeRunnerProcessPostConsensus_RecoverableInvalidSigsThenSucceeds
// (committee_postconsensus_classification_test.go) for the aggregator-committee runner, closing the
// gap left by TestAggregatorCommitteeRunnerProcessPostConsensus_DoesNotMarkFailedOnInvalidSigs above,
// which only proves the "stays un-marked" half and never re-attempts a successful retry.
func TestAggregatorCommitteeRunnerProcessPostConsensus_RecoverableInvalidSigsThenSucceeds(t *testing.T) {
	ctx := t.Context()
	const version = spec.DataVersionElectra

	// A healthy (non-faulty) beacon node: submission on the retry round must actually succeed.
	base := protocoltesting.NewTestingBeaconNodeWrapped().(*protocoltesting.BeaconNodeWrapped)
	env := newAggregatorCommitteeRunnerEnv(t, []int{1}, base)
	duty := ssvtestingutils.TestingAggregatorCommitteeDutyForValidators([]int{1}, []int{}, version)

	concluded, err := env.startAndFeedThroughConsensus(t, ctx, duty, version)
	require.NoError(t, err)

	// Round 1: signers 1 and 2 send valid post-consensus partial sigs; signer 3 sends a
	// non-deserializable one. ValidatePostConsensusMsg only checks message structure (not the beacon
	// signature), so all three enter the container and cross quorum (3-of-4) optimistically. Then
	// ReconstructBeaconSig fails on the garbage signature, FallBackAndVerifyEachSignature drops only
	// signer 3, and the root falls back below quorum (2-of-4) — recoverable, nothing submitted, and
	// the duty must NOT be concluded.
	msg1 := ssvtestingutils.PostConsensusAggregatorCommitteeMsgForDuty(duty, env.keySetMap, 1, version)
	require.NoError(t, env.runner.ProcessPostConsensus(ctx, env.logger, msg1))

	msg2 := ssvtestingutils.PostConsensusAggregatorCommitteeMsgForDuty(duty, env.keySetMap, 2, version)
	require.NoError(t, env.runner.ProcessPostConsensus(ctx, env.logger, msg2))

	badMsg3 := ssvtestingutils.PostConsensusAggregatorCommitteeMsgForDuty(duty, env.keySetMap, 3, version)
	for _, m := range badMsg3.Messages {
		m.PartialSignature = bytes.Repeat([]byte{0xEE}, len(m.PartialSignature))
	}
	recoverableErr := env.runner.ProcessPostConsensus(ctx, env.logger, badMsg3)
	require.Error(t, recoverableErr, "a quorum with invalid signatures should surface an error")
	var specErr *spectypes.Error
	require.ErrorAs(t, recoverableErr, &specErr)
	require.Equal(t, spectypes.PostConsensusQuorumWithInvalidSignatures, specErr.Code,
		"invalid-sigs must carry the spec code")
	require.True(t, isRecoverableReconstructError(recoverableErr),
		"the spec code must not hide the recoverableReconstructError tag")

	// The recoverable case must NOT conclude the duty: nothing has been sent on the conclusion channel.
	require.Empty(t, concluded, "a recoverable invalid-sigs error must NOT conclude the duty")
	require.False(t, env.runner.State.Succeeded)

	// Round 2: a subsequent valid partial signature from signer 4 re-crosses quorum with three good
	// sigs (1, 2, 4) → reconstruction succeeds → the duty submits and concludes succeeded.
	msg4 := ssvtestingutils.PostConsensusAggregatorCommitteeMsgForDuty(duty, env.keySetMap, 4, version)
	require.NoError(t, env.runner.ProcessPostConsensus(ctx, env.logger, msg4))

	require.True(t, env.runner.State.Succeeded, "a valid quorum after recovery must conclude succeeded")

	select {
	case c := <-concluded:
		require.Equal(t, dutyOutcomeSucceeded, c.outcome, "recovery must conclude the duty succeeded, not failed")
	default:
		t.Fatal("expected a succeeded duty conclusion after recovery, got none")
	}
}

// A reconstruction that fails with no bad share to drop can't be fixed by more shares, so it goes without the
// recoverable tag and concludes the duty failed with the reason, rather than leaving it to surface as stuck. It
// still reports the spec code, which the spec attaches to every post-consensus reconstruct failure.
func TestAggregatorCommitteeRunnerProcessPostConsensus_MarksFailedWhenNoShareToDrop(t *testing.T) {
	ctx := t.Context()
	const version = spec.DataVersionElectra

	base := protocoltesting.NewTestingBeaconNodeWrapped().(*protocoltesting.BeaconNodeWrapped)
	env := newAggregatorCommitteeRunnerEnv(t, []int{1}, base)
	duty := ssvtestingutils.TestingAggregatorCommitteeDutyForValidators([]int{1}, []int{}, version)

	concluded, err := env.startAndFeedThroughConsensus(t, ctx, duty, version)
	require.NoError(t, err)
	env.runner.Share[1] = withUnrelatedValidatorKey(env.runner.Share[1])

	var postConsensusErr error
	for _, psig := range postConsensusMsgsFromFixture(duty, env.keySetMap, version) {
		if err := env.runner.ProcessPostConsensus(ctx, env.logger, psig); err != nil {
			postConsensusErr = err
		}
	}

	require.ErrorContains(t, postConsensusErr, "invalid signatures")
	var specErr *spectypes.Error
	require.ErrorAs(t, postConsensusErr, &specErr)
	require.Equal(t, spectypes.PostConsensusQuorumWithInvalidSignatures, specErr.Code)
	require.False(t, isRecoverableReconstructError(postConsensusErr))
	requireConcluded(t, concluded, dutyOutcomeFailed)
	require.Empty(t, base.GetBroadcastedRoots())
}

// A selection proof that fails to reconstruct with no bad share to drop only skips its validator, like any
// pre-consensus failure, and the failure is logged as not recoverable.
func TestAggregatorCommitteeRunnerProcessPreConsensus_NoShareToDropSkipsValidator(t *testing.T) {
	ctx := t.Context()
	const version = spec.DataVersionElectra

	base := protocoltesting.NewTestingBeaconNodeWrapped().(*protocoltesting.BeaconNodeWrapped)
	env := newAggregatorCommitteeRunnerEnv(t, []int{1}, base)
	duty := ssvtestingutils.TestingAggregatorCommitteeDutyForValidators([]int{1}, []int{}, version)
	require.NoError(t, env.runner.StartNewDuty(ctx, env.logger, duty, env.sampleKey.Threshold))
	concluded := observeDutyConclusion(env.runner.BaseRunner)
	env.runner.Share[1] = withUnrelatedValidatorKey(env.runner.Share[1])

	core, logs := observer.New(zapcore.ErrorLevel)
	var preConsensusErr error
	for _, msg := range ssvtestingutils.AggregatorCommitteeInputForDuty(duty, env.keySetMap, version) {
		psig := &spectypes.PartialSignatureMessages{}
		if msg.SSVMessage.MsgType != spectypes.SSVPartialSignatureMsgType || psig.Decode(msg.SSVMessage.Data) != nil ||
			psig.Type == spectypes.PostConsensusPartialSig {
			continue
		}
		preConsensusErr = env.runner.ProcessPreConsensus(ctx, zap.New(core), psig)
	}

	require.ErrorContains(t, preConsensusErr, "invalid signatures")
	require.False(t, isRecoverableReconstructError(preConsensusErr))
	require.Empty(t, concluded, "the duty goes on without the validator")
	failures := logs.FilterMessage("got pre-consensus quorum but it has invalid signatures").All()
	require.Len(t, failures, 1)
	require.Equal(t, false, failures[0].ContextMap()["recoverable"])
}

// TestAggregatorCommitteeRunnerProcessPostConsensus_TerminalWinsOverConcurrentRecoverable is the
// regression test for the terminal/recoverable split (batchErrs): within a single ProcessPostConsensus
// call, one validator's post-consensus signatures reconstruct fine but then fail to submit (terminal,
// set from the submit loop after the roots loop), while a second validator's signatures are corrupted
// and reconstruct-fails recoverably (set from the errCh receive site during the roots loop). Both land
// in the same call, so which one is observed first by the listener select is not controlled by the
// test. Before the split, a single last-write-wins `executionErr` made the final classification depend
// on that arrival order; the fixed code always classifies the duty failed here because a terminal
// failure wins, independent of goroutine/channel scheduling. We assert on the conclusion outcome, not on which
// error message ends up attached (that part is still last-write-wins by design for same-class
// errors).
func TestAggregatorCommitteeRunnerProcessPostConsensus_TerminalWinsOverConcurrentRecoverable(t *testing.T) {
	ctx := t.Context()
	const version = spec.DataVersionElectra

	base := protocoltesting.NewTestingBeaconNodeWrapped().(*protocoltesting.BeaconNodeWrapped)
	submitErr := errors.New("beacon rejected aggregate")
	faulty := &faultyAggregateSubmitBeacon{BeaconNodeWrapped: base, submitErr: submitErr}

	env := newAggregatorCommitteeRunnerEnv(t, []int{1, 2}, faulty)
	duty := ssvtestingutils.TestingAggregatorCommitteeDutyForValidators([]int{1, 2}, []int{}, version)

	concluded, err := env.startAndFeedThroughConsensus(t, ctx, duty, version)
	require.NoError(t, err)

	var postConsensusErr error
	for _, psig := range postConsensusMsgsFromFixture(duty, env.keySetMap, version) {
		// Corrupt only validator 2's signature in this signer's batch: validator 1 keeps a valid
		// signature (reconstructs fine, submits, and fails there — terminal), validator 2's
		// reconstruct fails outright (recoverable).
		for _, m := range psig.Messages {
			if m.ValidatorIndex == phase0.ValidatorIndex(2) {
				m.PartialSignature = bytes.Repeat([]byte{0xEE}, len(m.PartialSignature))
			}
		}
		if err := env.runner.ProcessPostConsensus(ctx, env.logger, psig); err != nil {
			postConsensusErr = err
		}
	}

	require.Error(t, postConsensusErr, "a terminal error concurrent with a recoverable one must still surface")

	select {
	case c := <-concluded:
		require.Equal(t, dutyOutcomeFailed, c.outcome,
			"terminal must win deterministically over a concurrent recoverable error in the same round")
	default:
		t.Fatal("expected a failed duty conclusion, got none")
	}
	require.False(t, env.runner.State.Succeeded, "a failed duty must not be marked succeeded")
}

// TestAggregatorCommitteeRunnerProcessPostConsensus_DrainsBufferedErrCh is a best-effort regression
// test for Ovi finding 1 (the drainErrCh block): when the reconstruct goroutines' errCh sends race
// against signatureCh's close, a buffered recoverable error could previously be skipped by the
// listener select (which may take the "signatureCh closed" branch over a simultaneously-ready errCh
// receive), silently discarding the error and letting ProcessPostConsensus return nil despite a
// validator's post-consensus signature never having been submitted (a false "stuck", never
// concluded). The fix drains any leftover errCh value right after the listener loop, so the error is
// classified and returned regardless of which branch the race took.
//
// This exercises many validators corrupted in the same call and repeats the scenario to raise the
// odds of hitting the race window on any single run; the assertion (a non-nil, correctly-coded error
// on every iteration) is unconditionally guaranteed by the fix regardless of which branch fires, so
// the test is not flaky when the drain is present — it only has a chance (not a guarantee) of
// reproducing the pre-fix bug on a revert.
func TestAggregatorCommitteeRunnerProcessPostConsensus_DrainsBufferedErrCh(t *testing.T) {
	const version = spec.DataVersionElectra
	aggValidators := []int{1, 2, 3, 4, 5, 6, 7, 8}

	for iter := 0; iter < 20; iter++ {
		ctx := t.Context()
		base := protocoltesting.NewTestingBeaconNodeWrapped().(*protocoltesting.BeaconNodeWrapped)
		env := newAggregatorCommitteeRunnerEnv(t, aggValidators, base)
		duty := ssvtestingutils.TestingAggregatorCommitteeDutyForValidators(aggValidators, []int{}, version)

		_, err := env.startAndFeedThroughConsensus(t, ctx, duty, version)
		require.NoError(t, err)

		var postConsensusErr error
		for _, psig := range postConsensusMsgsFromFixture(duty, env.keySetMap, version) {
			for _, m := range psig.Messages {
				m.PartialSignature = bytes.Repeat([]byte{0xEE}, len(m.PartialSignature))
			}
			if err := env.runner.ProcessPostConsensus(ctx, env.logger, psig); err != nil {
				postConsensusErr = err
			}
		}

		require.Error(t, postConsensusErr, "iteration %d: a fully-corrupted quorum must surface an error, not vanish", iter)
		var specErr *spectypes.Error
		require.ErrorAs(t, postConsensusErr, &specErr, "iteration %d", iter)
		require.Equal(t, spectypes.PostConsensusQuorumWithInvalidSignatures, specErr.Code, "iteration %d", iter)
		require.False(t, env.runner.State.Succeeded, "iteration %d", iter)
	}
}

// TestAggregatorCommitteeRunnerPreConsensus_DuplicateCommitteeAggregators is the regression test for
// #2950: when two validators are selected as aggregators for the SAME beacon committee, the
// selectionLoop in the aggregator-committee pre-consensus path (aggregator_committee.go) must append a
// second AssignedAggregator entry to consensusData.Aggregators for the repeat committee, while
// AggregatorsCommitteeIndexes and AggregatedAttestations keep exactly one entry per unique committee
// (fetched/marshaled once, not once per aggregator). This shape is otherwise only enforced by
// ValidateAggregatorCommitteeConsensusData at runtime and by ssv-spec tests, not by anything in this repo.
func TestAggregatorCommitteeRunnerPreConsensus_DuplicateCommitteeAggregators(t *testing.T) {
	ctx := t.Context()
	const version = spec.DataVersionElectra

	base := protocoltesting.NewTestingBeaconNodeWrapped()
	env := newAggregatorCommitteeRunnerEnv(t, []int{1, 2}, base)
	// Validators 1 and 2 both selected as aggregators for the same beacon committee (TestingCommitteeIndex).
	duty := ssvtestingutils.TestingAggregatorCommitteeDutyMultipleAggregators(version)

	require.NoError(t, env.runner.StartNewDuty(ctx, env.logger, duty, env.sampleKey.Threshold))

	// Feed only pre-consensus messages (skip consensus and post-consensus) so we can inspect exactly
	// what the selectionLoop handed to decide, before any QBFT round-change activity can happen.
	for _, msg := range ssvtestingutils.AggregatorCommitteeInputForDuty(duty, env.keySetMap, version) {
		if msg.SSVMessage.MsgType != spectypes.SSVPartialSignatureMsgType {
			continue
		}
		psig := &spectypes.PartialSignatureMessages{}
		require.NoError(t, psig.Decode(msg.SSVMessage.Data))
		if psig.Type != spectypes.PostConsensusPartialSig {
			require.NoError(t, env.runner.ProcessPreConsensus(ctx, env.logger, psig))
		}
	}

	require.True(t, env.runner.HasStartedConsensus(), "pre-consensus quorum on two same-committee aggregators must start consensus")
	require.NotNil(t, env.runner.State.RunningInstance, "decide must have set a running QBFT instance")

	consensusData := &spectypes.AggregatorCommitteeConsensusData{}
	require.NoError(t, consensusData.Decode(env.runner.State.RunningInstance.StartValue))

	require.NoError(t, ssvtypes.ValidateAggregatorCommitteeConsensusData(consensusData), "the proposed consensus data must satisfy the spec-mandated shape")

	require.Len(t, consensusData.Aggregators, 2, "both same-committee aggregators must appear in Aggregators")
	require.Len(t, consensusData.AggregatorsCommitteeIndexes, 1,
		"a repeated committee must not add a second AggregatorsCommitteeIndexes entry")
	require.Len(t, consensusData.AggregatedAttestations, 1,
		"a repeated committee must not fetch/marshal a second aggregate attestation")

	committeeIndex := consensusData.AggregatorsCommitteeIndexes[0]
	gotValidatorIndexes := make([]phase0.ValidatorIndex, 0, 2)
	for _, agg := range consensusData.Aggregators {
		require.Equal(t, committeeIndex, agg.CommitteeIndex, "both aggregators must reference the single shared committee index")
		gotValidatorIndexes = append(gotValidatorIndexes, agg.ValidatorIndex)
	}
	require.ElementsMatch(t, []phase0.ValidatorIndex{1, 2}, gotValidatorIndexes)

	proofs, err := ssvtypes.GetAggregateAndProofs(consensusData)
	require.NoError(t, err)
	require.Len(t, proofs, 2, "GetAggregateAndProofs must return one proof per aggregator, even when they share a committee")
	require.Equal(t, consensusData.Version, proofs[0].Version)
	require.Equal(t, consensusData.Version, proofs[1].Version)

	// Both proofs must wrap the same underlying aggregate attestation (same fetched-once attestation,
	// not two independently-fetched copies), which is a stronger check than comparing the raw
	// AggregatedAttestations bytes above. Compare the Aggregate sub-field's own hash tree root, not the
	// whole AggregateAndProof's root (that also embeds the per-validator AggregatorIndex/SelectionProof,
	// which legitimately differ between the two aggregators — the whole-proof roots are asserted
	// distinct below for exactly that reason). proofs[i].Version is derived from the runner's own fork
	// schedule (not the `version` constant used to build the fixtures), so this stays version-agnostic
	// instead of asserting a hardcoded fork.
	proofRoots := func(p *spec.VersionedAggregateAndProof) (aggregateRoot, wholeRoot [32]byte) {
		t.Helper()
		switch p.Version {
		case spec.DataVersionElectra:
			require.NotNil(t, p.Electra)
			aggregateRoot, err := p.Electra.Aggregate.HashTreeRoot()
			require.NoError(t, err)
			wholeRoot, err := p.Electra.HashTreeRoot()
			require.NoError(t, err)
			return aggregateRoot, wholeRoot
		case spec.DataVersionFulu:
			require.NotNil(t, p.Fulu)
			aggregateRoot, err := p.Fulu.Aggregate.HashTreeRoot()
			require.NoError(t, err)
			wholeRoot, err := p.Fulu.HashTreeRoot()
			require.NoError(t, err)
			return aggregateRoot, wholeRoot
		default:
			t.Fatalf("unexpected aggregate-and-proof version in test: %s", p.Version)
			return [32]byte{}, [32]byte{}
		}
	}
	aggregateRoot0, wholeRoot0 := proofRoots(proofs[0])
	aggregateRoot1, wholeRoot1 := proofRoots(proofs[1])
	require.Equal(t, aggregateRoot0, aggregateRoot1,
		"both aggregators' proofs must wrap the same aggregate attestation")
	require.NotEqual(t, wholeRoot0, wholeRoot1,
		"whole-proof roots must differ via per-validator AggregatorIndex/SelectionProof; identical roots would mean both entries collapsed into the same proof")
}
