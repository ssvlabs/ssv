package runner

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/altair"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"go.uber.org/zap"

	spectypes "github.com/ssvlabs/ssv-spec/types"

	"github.com/ssvlabs/ssv/ssvsigner/ekm"

	"github.com/ssvlabs/ssv/observability"
	"github.com/ssvlabs/ssv/observability/log/fields"
	"github.com/ssvlabs/ssv/protocol/v2/blockchain/beacon"
	protocolp2p "github.com/ssvlabs/ssv/protocol/v2/p2p"
	"github.com/ssvlabs/ssv/protocol/v2/qbft/controller"
	"github.com/ssvlabs/ssv/protocol/v2/ssv"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

type CommitteeDutyGuard interface {
	StartDuty(role spectypes.BeaconRole, validator spectypes.ValidatorPK, slot phase0.Slot) error
	ValidDuty(role spectypes.BeaconRole, validator spectypes.ValidatorPK, slot phase0.Slot) error
}

type CommitteeRunner struct {
	*BaseRunner

	// attestingValidators is a list of validator this committee-runner will be processing attestation duties for.
	attestingValidators []phase0.BLSPubKey

	network             protocolp2p.Network
	beacon              beacon.BeaconNode
	signer              ekm.BeaconSigner
	operatorSigner      ssvtypes.OperatorSigner
	DutyGuard           CommitteeDutyGuard
	doppelgangerHandler DoppelgangerProvider
	measurements        *dutyMeasurements

	// ValCheck is used to validate the qbft-value(s) proposed by other Operators.
	ValCheck ssv.ValueChecker

	submittedDuties map[spectypes.BeaconRole]map[phase0.ValidatorIndex]struct{}
}

// CommitteeRunnerOptions bundles all dependencies required by NewCommitteeRunner.
type CommitteeRunnerOptions struct {
	BaseRunnerOptions

	AttestingValidators []phase0.BLSPubKey
	QBFTController      *controller.Controller
	DutyGuard           CommitteeDutyGuard
	DoppelgangerHandler DoppelgangerProvider
}

func NewCommitteeRunner(opts CommitteeRunnerOptions) (Runner, error) {
	if len(opts.Share) == 0 {
		return nil, errors.New("no shares")
	}

	return &CommitteeRunner{
		BaseRunner: &BaseRunner{
			RunnerRoleType: spectypes.RoleCommittee,
			NetworkConfig:  opts.NetworkConfig,
			Share:          opts.Share,
			QBFTController: opts.QBFTController,
		},

		attestingValidators: opts.AttestingValidators,

		beacon:              opts.Beacon,
		network:             opts.Network,
		signer:              opts.Signer,
		operatorSigner:      opts.OperatorSigner,
		submittedDuties:     make(map[spectypes.BeaconRole]map[phase0.ValidatorIndex]struct{}),
		DutyGuard:           opts.DutyGuard,
		doppelgangerHandler: opts.DoppelgangerHandler,
		measurements:        newMeasurementsStore(),
	}, nil
}

func (r *CommitteeRunner) StartNewDuty(ctx context.Context, logger *zap.Logger, duty spectypes.Duty, quorum uint64) error {
	// Reuse the existing span instead of generating new one to keep tracing-data lightweight.
	span := trace.SpanFromContext(ctx)

	committeeDuty, err := committeeDutyFromDuty(duty)
	if err != nil {
		return fmt.Errorf("committee duty: %w", err)
	}

	span.SetAttributes(observability.DutyCountAttribute(len(committeeDuty.ValidatorDuties)))

	for _, validatorDuty := range committeeDuty.ValidatorDuties {
		err := r.DutyGuard.StartDuty(validatorDuty.Type, spectypes.ValidatorPK(validatorDuty.PubKey), committeeDuty.DutySlot())
		if err != nil {
			return fmt.Errorf(
				"could not start %s duty at slot %d for validator %x: %w",
				validatorDuty.Type, committeeDuty.DutySlot(), validatorDuty.PubKey, err,
			)
		}
	}
	err = r.baseStartNewDuty(ctx, logger, r, committeeDuty, quorum)
	if err != nil {
		return err
	}

	r.submittedDuties[spectypes.BNRoleAttester] = make(map[phase0.ValidatorIndex]struct{})
	r.submittedDuties[spectypes.BNRoleSyncCommittee] = make(map[phase0.ValidatorIndex]struct{})

	return nil
}

func (r *CommitteeRunner) Encode() ([]byte, error) {
	return json.Marshal(r)
}

func (r *CommitteeRunner) Decode(data []byte) error {
	return json.Unmarshal(data, r)
}

func (r *CommitteeRunner) GetRoot() ([32]byte, error) {
	marshaledRoot, err := r.Encode()
	if err != nil {
		return [32]byte{}, fmt.Errorf("could not encode CommitteeRunner: %w", err)
	}
	ret := sha256.Sum256(marshaledRoot)
	return ret, nil
}

func (r *CommitteeRunner) MarshalJSON() ([]byte, error) {
	type CommitteeRunnerAlias struct {
		BaseRunner     *BaseRunner
		beacon         beacon.BeaconNode
		network        protocolp2p.Network
		signer         ekm.BeaconSigner
		operatorSigner ssvtypes.OperatorSigner
		valCheck       ssv.ValueChecker
	}

	// Create object and marshal
	alias := &CommitteeRunnerAlias{
		BaseRunner:     r.BaseRunner,
		beacon:         r.beacon,
		network:        r.network,
		signer:         r.signer,
		operatorSigner: r.operatorSigner,
		valCheck:       r.ValCheck,
	}

	byts, err := json.Marshal(alias)

	return byts, err
}

func (r *CommitteeRunner) UnmarshalJSON(data []byte) error {
	type CommitteeRunnerAlias struct {
		BaseRunner     *BaseRunner
		beacon         beacon.BeaconNode
		network        protocolp2p.Network
		signer         ekm.BeaconSigner
		operatorSigner ssvtypes.OperatorSigner
		valCheck       ssv.ValueChecker
	}

	// Unmarshal the JSON data into the auxiliary struct
	aux := &CommitteeRunnerAlias{}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}

	if aux.BaseRunner == nil {
		return fmt.Errorf("missing BaseRunner")
	}

	// Assign fields
	r.BaseRunner = aux.BaseRunner
	r.beacon = aux.beacon
	r.network = aux.network
	r.signer = aux.signer
	r.operatorSigner = aux.operatorSigner
	r.ValCheck = aux.valCheck
	return nil
}

func (r *CommitteeRunner) GetBeaconNode() beacon.BeaconNode {
	return r.beacon
}

func (r *CommitteeRunner) GetNetwork() protocolp2p.Network {
	return r.network
}

func (r *CommitteeRunner) GetBeaconSigner() ekm.BeaconSigner {
	return r.signer
}

func (r *CommitteeRunner) ProcessPreConsensus(ctx context.Context, logger *zap.Logger, signedMsg *spectypes.PartialSignatureMessages) error {
	return errors.New("no pre consensus phase for committee runner")
}

func (r *CommitteeRunner) ProcessConsensus(ctx context.Context, logger *zap.Logger, msg *spectypes.SignedSSVMessage) (err error) {
	// Reuse the existing span instead of generating new one to keep tracing-data lightweight.
	span := trace.SpanFromContext(ctx)

	// Fetch the running duty once: it fixes both the decode prototype's fork and, post-decide, the
	// committee slot. A consensus message with no running duty can't decide, so the fetch error only
	// matters once we know we decided.
	committeeDuty, dutyErr := r.currentCommitteeDuty()

	// The decided value is a GloasBeaconVote (which carries the attestation index) on Gloas slots, a
	// PreGloasBeaconVote before; decode into the matching prototype.
	decidedPrototype := spectypes.Encoder(&ssvtypes.PreGloasBeaconVote{})
	if dutyErr == nil && r.NetworkConfig.IsGloasAtSlot(committeeDuty.DutySlot()) {
		decidedPrototype = &gloas.GloasBeaconVote{}
	}

	span.AddEvent("processing QBFT consensus msg")
	decided, decidedValue, err := r.baseConsensusMsgProcessing(ctx, logger, r.ValCheck.CheckValue, msg, decidedPrototype)
	if err != nil {
		return fmt.Errorf("failed processing consensus message: %w", err)
	}

	// Decided returns true only once so if it is true it must be for the current running instance
	if !decided {
		return nil
	}

	// An error from here on doesn't end the duty: the other operators' partials can still reach quorum on the
	// decided value, and this operator then completes the duty anyway. Note it for the watcher, which reports
	// it as the failure if nothing concludes the duty by its deadline. The no-valid-duties sentinel below is
	// concluded not_required first, which the watcher reports instead.
	defer func() {
		if err != nil {
			r.noteDutyFailure(err)
		}
	}()

	if dutyErr != nil {
		return fmt.Errorf("current committee duty: %w", dutyErr)
	}

	r.measurements.EndConsensus()
	recordConsensusDuration(ctx, r.measurements.ConsensusTime(), spectypes.RoleCommittee)

	committeeDutySlot := committeeDuty.DutySlot()
	postConsensusMsg := &spectypes.PartialSignatureMessages{
		Type:     spectypes.PostConsensusPartialSig,
		Slot:     committeeDutySlot,
		Messages: []*spectypes.PartialSignatureMessage{},
	}

	epoch := r.NetworkConfig.EstimatedEpochAtSlot(committeeDutySlot)
	version, _ := r.NetworkConfig.ForkAtEpoch(epoch)

	span.SetAttributes(
		observability.BeaconSlotAttribute(committeeDutySlot),
		observability.BeaconEpochAttribute(epoch),
		observability.BeaconVersionAttribute(version),
		observability.DutyCountAttribute(len(committeeDuty.ValidatorDuties)),
	)

	span.AddEvent("signing validator duties")

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg sync.WaitGroup
		// Every channel has room for all the validator duties, so no send blocks: the workers' results are
		// read only once they have all returned.
		dutyCount    = len(committeeDuty.ValidatorDuties)
		errCh        = make(chan error, dutyCount)
		signaturesCh = make(chan *spectypes.PartialSignatureMessage, dutyCount)
		dutiesCh     = make(chan *spectypes.ValidatorDuty, dutyCount)

		totalAttesterDuties,
		totalSyncCommitteeDuties,
		blockedAttesterDuties atomic.Uint32
	)

	// fail records a worker's error, then cancels the other workers. In that order, errCh leads with the error
	// rather than with the cancellations that follow from it.
	fail := func(err error) {
		errCh <- err
		cancel()
	}

	beaconVote, gloasAttestationIndex, err := decidedAttestationVote(decidedValue)
	if err != nil {
		return fmt.Errorf("beacon vote: %w", err)
	}

	// The worker pool bounds how many validator duties are signed at once: with a remote signer, each signature
	// is an HTTP call.
	const workerCount = 30

	for _, duty := range committeeDuty.ValidatorDuties {
		dutiesCh <- duty
	}
	close(dutiesCh)

	for range min(workerCount, dutyCount) {
		wg.Add(1)

		go func() {
			defer wg.Done()

			for validatorDuty := range dutiesCh {
				if ctx.Err() != nil {
					return
				}
				if err := r.DutyGuard.ValidDuty(validatorDuty.Type, spectypes.ValidatorPK(validatorDuty.PubKey), validatorDuty.DutySlot()); err != nil {
					const eventMsg = "duty is no longer valid"
					span.AddEvent(eventMsg, trace.WithAttributes(
						observability.ValidatorIndexAttribute(validatorDuty.ValidatorIndex),
						observability.ValidatorPublicKeyAttribute(validatorDuty.PubKey),
						observability.BeaconRoleAttribute(validatorDuty.Type),
					))
					logger.Warn(eventMsg, fields.Validator(validatorDuty.PubKey[:]), fields.BeaconRole(validatorDuty.Type), zap.Error(err))
					continue
				}

				switch validatorDuty.Type {
				case spectypes.BNRoleAttester:
					totalAttesterDuties.Add(1)
					isAttesterDutyBlocked, partialSigMsg, err := r.signAttesterDuty(ctx, logger, validatorDuty, beaconVote, version, gloasAttestationIndex)
					if err != nil {
						fail(err)
						return
					}
					if isAttesterDutyBlocked {
						blockedAttesterDuties.Add(1)
						continue
					}

					signaturesCh <- partialSigMsg
				case spectypes.BNRoleSyncCommittee:
					totalSyncCommitteeDuties.Add(1)

					partialSigMsg, err := signBeaconObject(
						ctx,
						r,
						r.NetworkConfig,
						validatorDuty,
						spectypes.SSZBytes(beaconVote.BlockRoot[:]),
						validatorDuty.DutySlot(),
						spectypes.DomainSyncCommittee,
					)
					if err != nil {
						fail(fmt.Errorf("failed signing sync committee message: %w", err))
						return
					}

					signaturesCh <- partialSigMsg
				default:
					fail(fmt.Errorf("invalid duty type: %s", validatorDuty.Type))
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	close(signaturesCh)

	// A closed errCh yields nil unless a worker has failed.
	if err := <-errCh; err != nil {
		return err
	}
	for signature := range signaturesCh {
		postConsensusMsg.Messages = append(postConsensusMsg.Messages, signature)
	}

	var (
		totalAttestations   = totalAttesterDuties.Load()
		totalSyncCommittee  = totalSyncCommitteeDuties.Load()
		blockedAttestations = blockedAttesterDuties.Load()
	)

	if totalAttestations == 0 && totalSyncCommittee == 0 {
		// A done context also lands here with zero counts: the workers bail out on ctx.Err() before
		// incrementing any counter. The duty was abandoned, not left with nothing to do, so return the
		// context's error rather than conclude not_required: the defer above drops a cancellation
		// (shutdown is never an outcome) and notes an expired duty deadline as the failure.
		if err := ctx.Err(); err != nil {
			return err
		}
		// Benign terminal: the committee decided but this operator ended up with zero valid duties to
		// sign. Conclude as not_required so the watcher doesn't report a false "stuck"; the sentinel
		// still tells committee_queue to drop the message and terminate the runner.
		r.markDutyNotRequired()
		const dutyFinishedNoValidDutiesEvent = "✔️successfully finished duty processing (no valid duties to sign)"
		r.concludeDutyFlow(ctx, logger, dutyFinishedNoValidDutiesEvent)
		span.AddEvent(dutyFinishedNoValidDutiesEvent)
		return ErrNoValidDutiesToExecute
	}

	// Avoid sending an empty message if all attester duties were blocked due to Doppelganger protection
	// and no sync committee duties exist.
	//
	// We do not mark the state as finished here because post-consensus messages must still be processed,
	// allowing validators to be marked as safe once sufficient consensus is reached.
	if totalAttestations == blockedAttestations && totalSyncCommittee == 0 {
		const eventMsg = "Skipping message broadcast: all attester duties blocked by Doppelganger protection, no sync committee duties."
		span.AddEvent(eventMsg)
		logger.Debug(eventMsg,
			zap.Uint32("attester_duties", totalAttestations),
			zap.Uint32("blocked_attesters", blockedAttestations))

		return nil
	}

	ssvMsg := &spectypes.SSVMessage{
		MsgType: spectypes.SSVPartialSignatureMsgType,
		MsgID: spectypes.NewCommitteeMsgID(
			r.NetworkConfig.DomainTypeAtSlot(r.State.CurrentDuty.DutySlot()),
			r.QBFTController.CommitteeMember.CommitteeID,
			r.RunnerRoleType,
		),
	}
	ssvMsg.Data, err = postConsensusMsg.Encode()
	if err != nil {
		return fmt.Errorf("failed to encode post consensus signature msg: %w", err)
	}

	span.AddEvent("signing post consensus partial signature message")
	sig, err := r.operatorSigner.SignSSVMessage(ssvMsg)
	if err != nil {
		return fmt.Errorf("could not sign SSVMessage: %w", err)
	}

	msgToBroadcast := &spectypes.SignedSSVMessage{
		Signatures:  [][]byte{sig},
		OperatorIDs: []spectypes.OperatorID{r.QBFTController.CommitteeMember.OperatorID},
		SSVMessage:  ssvMsg,
	}

	r.measurements.StartPostConsensus()
	if err := r.GetNetwork().BroadcastAtSlot(msgToBroadcast, postConsensusMsg.Slot); err != nil {
		return fmt.Errorf("can't broadcast partial post consensus sig: %w", err)
	}
	const broadcastedPostConsensusMsgEvent = "broadcasted post-consensus partial signature message"
	logger.Debug(broadcastedPostConsensusMsgEvent)
	span.AddEvent(broadcastedPostConsensusMsgEvent)

	return nil
}

func (r *CommitteeRunner) signAttesterDuty(
	ctx context.Context,
	logger *zap.Logger,
	validatorDuty *spectypes.ValidatorDuty,
	beaconVote *ssvtypes.PreGloasBeaconVote,
	version spec.DataVersion,
	gloasAttestationIndex *phase0.CommitteeIndex,
) (isBlocked bool, partialSig *spectypes.PartialSignatureMessage, err error) {
	// Reuse the existing span instead of generating new one to keep tracing-data lightweight.
	span := trace.SpanFromContext(ctx)

	span.AddEvent("doppelganger: checking if signing is allowed")
	// Doppelganger protection applies only to attester duties since they are slashable.
	// Sync committee duties are not slashable, so they are always allowed.
	if !r.doppelgangerHandler.CanSign(validatorDuty.ValidatorIndex) {
		const eventMsg = "signing not permitted due to Doppelganger protection"
		span.AddEvent(eventMsg)
		logger.Warn(eventMsg, fields.ValidatorIndex(validatorDuty.ValidatorIndex))

		return true, nil, nil
	}

	attestationData := constructAttestationData(beaconVote, validatorDuty, version, gloasAttestationIndex)

	span.AddEvent("signing beacon object")
	partialMsg, err := signBeaconObject(
		ctx,
		r,
		r.NetworkConfig,
		validatorDuty,
		attestationData,
		validatorDuty.DutySlot(),
		spectypes.DomainAttester,
	)
	if err != nil {
		return false, partialMsg, fmt.Errorf("failed signing attestation data: %w", err)
	}

	attDataRoot, err := attestationData.HashTreeRoot()
	if err != nil {
		return false, partialMsg, fmt.Errorf("failed to hash attestation data: %w", err)
	}

	const eventMsg = "signed attestation data"
	span.AddEvent(eventMsg, trace.WithAttributes(observability.BeaconBlockRootAttribute(attDataRoot)))
	logger.Debug(eventMsg,
		zap.Uint64("validator_index", uint64(validatorDuty.ValidatorIndex)),
		zap.String("pub_key", hex.EncodeToString(validatorDuty.PubKey[:])),
		zap.Any("attestation_data", attestationData),
		zap.String("attestation_data_root", hex.EncodeToString(attDataRoot[:])),
		zap.String("signing_root", hex.EncodeToString(partialMsg.SigningRoot[:])),
		zap.String("signature", hex.EncodeToString(partialMsg.PartialSignature[:])),
	)

	return false, partialMsg, nil
}

func (r *CommitteeRunner) ProcessPostConsensus(ctx context.Context, logger *zap.Logger, signedMsg *spectypes.PartialSignatureMessages) (err error) {
	// Reuse the existing span instead of generating new one to keep tracing-data lightweight.
	span := trace.SpanFromContext(ctx)

	span.AddEvent("base post consensus message processing")
	hasQuorum, roots, err := r.basePostConsensusMsgProcessing(ctx, logger, r, signedMsg)
	if err != nil {
		return fmt.Errorf("failed processing post consensus message: %w", err)
	}

	if !hasQuorum {
		return nil
	}

	// We have quorum and are committed to submitting. Pre-quorum waiting, full success
	// (markDutySucceeded) and partial progress all return nil, so this only fires on a terminal
	// post-quorum error — report it as failed instead of letting it fall through to a false "stuck".
	// A failure here is final: submission is the duty's last step.
	// The one exception is a recoverable BLS-reconstruction failure: the offending partial sig has
	// already been dropped by the fallback, so a later message can re-cross quorum and retry — those
	// are tagged recoverableReconstructError and must not be recorded as failed.
	// Shutdown (context cancellation) needs no special-casing — markDutyFailed drops a context.Canceled
	// reason, so a submission aborted by shutdown isn't recorded as a failure.
	// The benign no-beacon-objects sentinel (ErrNoValidDutiesToExecute) pre-concludes the duty as
	// not_required before returning, which makes this deferred markDutyFailed a no-op (concludeDuty
	// is idempotent) — it must not be recorded as failed either.
	defer func() {
		if err != nil && !isRecoverableReconstructError(err) {
			r.markDutyFailed(err)
		}
	}()

	r.measurements.EndPostConsensus()
	recordPostConsensusDuration(ctx, r.measurements.PostConsensusTime(), spectypes.RoleCommittee)

	// Get validator-root maps for attestations and sync committees, and the root-beacon object map
	attestationMap, committeeMap, beaconObjects, err := r.expectedPostConsensusRootsAndBeaconObjects(ctx, logger)
	if err != nil {
		return fmt.Errorf("could not get expected post consensus roots and beacon objects: %w", err)
	}
	if len(beaconObjects) == 0 {
		// Benign terminal: the committee reached consensus but this operator has no beacon objects to
		// submit (divergent validator sets across the committee's operators — every duty was skipped
		// as guard-invalid). An empty map here is guaranteed benign: an all-construction-failure empty
		// result is surfaced as an error by expectedPostConsensusRootsAndBeaconObjects above and
		// classified failed by the defer. Conclude as not_required before returning the sentinel;
		// concludeDuty is idempotent, so the deferred markDutyFailed becomes a no-op. The sentinel
		// still tells committee_queue to drop the message and terminate the runner.
		r.markDutyNotRequired()
		const dutyFinishedNoBeaconObjectsEvent = "✔️successfully finished duty processing (no beacon objects to submit)"
		r.concludeDutyFlow(ctx, logger, dutyFinishedNoBeaconObjectsEvent,
			fields.PostConsensusTime(r.measurements.PostConsensusTime()),
		)
		span.AddEvent(dutyFinishedNoBeaconObjectsEvent)
		return ErrNoValidDutiesToExecute
	}

	attestationsToSubmit := make(map[phase0.ValidatorIndex]*spec.VersionedAttestation)
	syncCommitteeMessagesToSubmit := make(map[phase0.ValidatorIndex]*altair.SyncCommitteeMessage)

	// The listener and the post-listener drain both add errCh's reconstruct failures to errs, which tells
	// recoverable ones apart by their recoverableReconstructError tag (see batchErrs).
	var errs batchErrs

	span.SetAttributes(observability.BeaconBlockRootCountAttribute(len(roots)))
	// For each root that got at least one quorum, find the duties associated to it and try to submit
	for i, root := range roots {
		// Get validators related to the given root
		role, validators, found := findValidators(root, attestationMap, committeeMap)
		if !found {
			// Edge case: since operators may have divergent sets of validators,
			// it's possible that an operator doesn't have the validator associated to a root.
			// In this case, we simply continue.
			continue
		}

		const eventMsg = "found validators for root"
		span.AddEvent(eventMsg, trace.WithAttributes(
			observability.BeaconRoleAttribute(role),
			observability.BeaconBlockRootAttribute(root),
			observability.ValidatorCountAttribute(len(validators)),
		))
		logger.Debug(eventMsg,
			fields.BeaconRole(role),
			zap.String("root", hex.EncodeToString(root[:])),
			zap.Any("validators", validators),
		)

		type signatureResult struct {
			signature      phase0.BLSSignature
			validatorIndex phase0.ValidatorIndex
		}
		var (
			wg          sync.WaitGroup
			errCh       = make(chan error, len(validators))
			signatureCh = make(chan signatureResult, len(validators))
		)

		span.AddEvent("constructing sync-committee and attestations signature messages", trace.WithAttributes(observability.BeaconBlockRootAttribute(root)))
		for _, validator := range validators {
			// Re-check the quorum: the drops after a failed reconstruction (below) may have taken this root+validator
			// pair below quorum since basePostConsensusMsgProcessing reported it.
			gotQuorum, quorumSigners := r.State.PostConsensusContainer.HasQuorum(validator, root)
			if !gotQuorum {
				continue
			}
			// Skip if already submitted
			if r.HasSubmitted(role, validator) {
				continue
			}

			wg.Add(1)
			go func(validatorIndex phase0.ValidatorIndex, root [32]byte) {
				defer wg.Done()

				share := r.Share[validatorIndex]
				// Operators might have diverging views on which validators they have in a committee
				// (e.g., an operator might have not yet seen an ValidatorAdded event,
				// or failed to process it and moved on). Hence, we need to check for this explicitly every time.
				if share == nil {
					return
				}
				pubKey := share.ValidatorPubKey

				vLogger := logger.With(
					zap.Uint64("validator_index", uint64(validatorIndex)),
					zap.String("pubkey", hex.EncodeToString(pubKey[:])),
					fields.BlockRoot(root),
					zap.Uint64s("quorum_signers", quorumSigners),
				)

				// On failure the root's partial signatures have been verified and the invalid ones dropped; the
				// error is recoverable only if that left the root below quorum (see reconstructQuorumSig).
				sig, err := r.reconstructQuorumSig(r.State.PostConsensusContainer, root, share, "post-consensus")
				if err != nil {
					// Verify the validator's partial signatures for the roots still ahead too, dropping a bad
					// signer's shares before they cost a failed reconstruction each. No pair is verified by two
					// goroutines at once: the work is split by validator, and the roots are taken in turn.
					for _, root := range roots[i+1:] {
						r.FallBackAndVerifyEachSignature(r.State.PostConsensusContainer, root, share.Committee, validatorIndex)
					}
					const eventMsg = "got post-consensus quorum but it has invalid signatures"
					span.AddEvent(eventMsg)
					vLogger.Error(eventMsg, zap.Bool("recoverable", isRecoverableReconstructError(err)), zap.Error(err))

					errCh <- err
					return
				}

				vLogger.Debug("🧩 reconstructed partial signature")

				signatureCh <- signatureResult{
					validatorIndex: validatorIndex,
					signature:      sig,
				}
			}(validator, root)
		}

		go func() {
			wg.Wait()
			close(signatureCh)
		}()

	listener:
		for {
			select {
			case <-ctx.Done():
				// markDutyFailed (via the defer) drops context.Canceled internally, so shutdown
				// isn't recorded as a failure.
				return ctx.Err()
			case err := <-errCh:
				errs.add(err)
			case signatureResult, ok := <-signatureCh:
				if !ok {
					break listener
				}

				validatorObjects, exists := beaconObjects[signatureResult.validatorIndex]
				if !exists {
					errs.terminal = fmt.Errorf("could not find beacon object for validator index: %d", signatureResult.validatorIndex)
					continue
				}
				sszObject, exists := validatorObjects[root]
				if !exists {
					errs.terminal = fmt.Errorf("could not find ssz object for root: %s", root)
					continue
				}

				// Store objects for multiple submission
				if role == spectypes.BNRoleSyncCommittee {
					syncMsg := sszObject.(*altair.SyncCommitteeMessage)
					syncMsg.Signature = signatureResult.signature

					syncCommitteeMessagesToSubmit[signatureResult.validatorIndex] = syncMsg
				} else if role == spectypes.BNRoleAttester {
					// Only mark as safe if this is an attester role
					// We want to mark the validator as safe as soon as possible to minimize unnecessary delays in enabling signing.
					// The doppelganger check is not performed for sync committee duties, so we rely on attester duties for safety confirmation.
					r.doppelgangerHandler.ReportQuorum(signatureResult.validatorIndex)

					att := sszObject.(*spec.VersionedAttestation)
					att, err = ssvtypes.VersionedAttestationWithSignature(att, signatureResult.signature)
					if err != nil {
						errs.terminal = fmt.Errorf("could not insert signature in versioned attestation")
						continue
					}

					attestationsToSubmit[signatureResult.validatorIndex] = att
				}
			}
		}

		// Drain any error still buffered on errCh: when signatureCh closes in the same iteration the select
		// may take the close branch and skip it. All workers have finished (signatureCh closes only after
		// wg.Wait), so this non-blocking drain is complete. errCh carries the reconstruct errors, recoverable
		// or terminal, and a skipped terminal one would leave the failed duty unrecorded.
	drainErrCh:
		for {
			select {
			case err := <-errCh:
				errs.add(err)
			default:
				break drainErrCh
			}
		}

		logger.Debug("🧩 reconstructed partial signatures for root", fields.BlockRoot(root))
	}

	attestations := make([]*spec.VersionedAttestation, 0, len(attestationsToSubmit))
	for _, att := range attestationsToSubmit {
		if att != nil && att.ValidatorIndex != nil {
			attestations = append(attestations, att)
		}
	}
	if len(attestations) > 0 {
		validators := make([]phase0.ValidatorIndex, 0, len(attestations))
		for _, att := range attestations {
			validators = append(validators, *att.ValidatorIndex)
		}
		aLogger := logger.With(zap.Any("validators", validators))

		const submittingAttestationsEvent = "submitting attestations"
		aLogger.Debug(submittingAttestationsEvent)
		span.AddEvent(submittingAttestationsEvent)

		submissionStart := time.Now()

		// Submit multiple attestations
		if err := r.beacon.SubmitAttestations(ctx, attestations); err != nil {
			recordFailedSubmission(ctx, spectypes.BNRoleAttester)
			const errMsg = "could not submit attestations"
			aLogger.Error(errMsg, zap.Error(err))
			return fmt.Errorf("%s: %w", errMsg, err)
		}

		currentDutySlot, err := r.currentDutySlot()
		if err != nil {
			return fmt.Errorf("current duty slot: %w", err)
		}
		recordSuccessfulSubmission(ctx, int64(len(attestations)), r.NetworkConfig.EstimatedEpochAtSlot(currentDutySlot), spectypes.BNRoleAttester)
		attData, err := attestations[0].Data()
		if err != nil {
			return fmt.Errorf("could not get attestation data: %w", err)
		}
		const eventMsg = "✅ successfully submitted attestations"
		span.AddEvent(eventMsg, trace.WithAttributes(
			observability.BeaconBlockRootAttribute(attData.BeaconBlockRoot),
			observability.DutyRoundAttribute(r.State.RunningInstance.State.Round),
			observability.ValidatorCountAttribute(len(attestations)),
		))
		aLogger.Info(eventMsg,
			fields.BlockRoot(attData.BeaconBlockRoot),
			fields.Took(time.Since(submissionStart)),
			fields.Count(len(attestations)),
		)

		// Record successful submissions
		for validator := range attestationsToSubmit {
			r.RecordSubmission(spectypes.BNRoleAttester, validator)
		}
		submitted, expected, missing, truncated := r.submissionProgress(attestationMap, committeeMap)
		r.noteDutyProgress(submitted, expected, missing, truncated)
	}

	// Submit multiple sync committee.
	syncCommitteeMessages := make([]*altair.SyncCommitteeMessage, 0, len(syncCommitteeMessagesToSubmit))
	for _, syncMsg := range syncCommitteeMessagesToSubmit {
		syncCommitteeMessages = append(syncCommitteeMessages, syncMsg)
	}
	if len(syncCommitteeMessages) > 0 {
		validators := make([]phase0.ValidatorIndex, 0, len(syncCommitteeMessages))
		for _, sc := range syncCommitteeMessages {
			validators = append(validators, sc.ValidatorIndex)
		}
		scLogger := logger.With(zap.Any("validators", validators))

		const submittingSyncCommitteeEvent = "submitting sync committee"
		scLogger.Debug(submittingSyncCommitteeEvent)
		span.AddEvent(submittingSyncCommitteeEvent)

		submissionStart := time.Now()
		if err := r.beacon.SubmitSyncMessages(ctx, syncCommitteeMessages); err != nil {
			recordFailedSubmission(ctx, spectypes.BNRoleSyncCommittee)
			const errMsg = "could not submit sync committee messages"
			scLogger.Error(errMsg, zap.Error(err))
			return fmt.Errorf("%s: %w", errMsg, err)
		}

		syncMsgsCount := len(syncCommitteeMessages)
		if syncMsgsCount <= math.MaxUint32 {
			currentDutySlot, err := r.currentDutySlot()
			if err != nil {
				return fmt.Errorf("current duty slot: %w", err)
			}
			recordSuccessfulSubmission(
				ctx,
				int64(syncMsgsCount),
				r.NetworkConfig.EstimatedEpochAtSlot(currentDutySlot),
				spectypes.BNRoleSyncCommittee,
			)
		}

		currentDutySlot, err := r.currentDutySlot()
		if err != nil {
			return fmt.Errorf("current duty slot: %w", err)
		}
		const eventMsg = "✅ successfully submitted sync committee"
		span.AddEvent(eventMsg, trace.WithAttributes(
			observability.BeaconSlotAttribute(currentDutySlot),
			observability.DutyRoundAttribute(r.State.RunningInstance.State.Round),
			observability.BeaconBlockRootAttribute(syncCommitteeMessages[0].BeaconBlockRoot),
			observability.ValidatorCountAttribute(len(syncCommitteeMessages)),
			attribute.Float64("ssv.validator.duty.submission_time", time.Since(submissionStart).Seconds()),
			attribute.Float64("ssv.validator.duty.consensus_time_total", time.Since(r.measurements.consensusStart).Seconds()),
		))
		scLogger.Info(eventMsg,
			fields.BlockRoot(syncCommitteeMessages[0].BeaconBlockRoot),
			fields.Took(time.Since(submissionStart)),
			fields.Count(syncMsgsCount),
		)

		// Record successful submissions
		for validator := range syncCommitteeMessagesToSubmit {
			r.RecordSubmission(spectypes.BNRoleSyncCommittee, validator)
		}
		submitted, expected, missing, truncated := r.submissionProgress(attestationMap, committeeMap)
		r.noteDutyProgress(submitted, expected, missing, truncated)
	}

	// Snapshot progress for partial-outcome classification before checking errs.err(), so both
	// partial-success and recoverable-reconstruct-error paths record current counts and missing duties.
	submitted, expected, missing, truncated := r.submissionProgress(attestationMap, committeeMap)
	r.noteDutyProgress(submitted, expected, missing, truncated)

	// A terminal error on any root wins over a recoverable one, and the defer records it as failed. A
	// recoverable reconstruct failure keeps its recoverableReconstructError tag so the defer leaves the
	// duty open: FallBackAndVerifyEachSignature can drop the root below quorum, so a later partial-sig
	// message re-crosses quorum and re-enters this loop to retry pending roots (already-submitted roots
	// are skipped via HasSubmitted).
	// Attestations and sync-committee messages are independent duties, so a failed submit of one must not hold the
	// other back. Either failure is terminal, and joining them makes the duty's outcome report both.
	errs.terminal = errors.Join(
		errs.terminal,
		r.submitAttestations(ctx, logger, attestationsToSubmit),
		r.submitSyncCommitteeMessages(ctx, logger, syncCommitteeMessagesToSubmit),
	)

	// A terminal error on any root or submit wins over a recoverable one, and the defer records the duty as failed.
	// A recoverable one keeps its tag, so the defer leaves the duty open: its root fell below quorum, and is
	// submitted once a later partial-signature message brings it back.
	if err := errs.err(); err != nil {
		return err
	}

	if r.HasSubmittedAllValidatorDuties(attestationMap, committeeMap) {
		r.markDutySucceeded()
		const dutyFinishedEvent = "✔️finished duty processing (100% success)"
		r.concludeDutyFlow(ctx, logger, dutyFinishedEvent,
			fields.PostConsensusTime(r.measurements.PostConsensusTime()),
			fields.TotalConsensusTime(r.measurements.TotalConsensusTime()),
		)
		span.AddEvent(dutyFinishedEvent)
		span.SetStatus(codes.Ok, "")
		return nil
	}
	const dutyFinishedEvent = "✔️finished duty processing (partial success)"
	logger.Info(dutyFinishedEvent,
		fields.ConsensusTime(r.measurements.ConsensusTime()),
		fields.ConsensusRounds(uint64(r.State.RunningInstance.State.Round)),
		fields.PostConsensusTime(r.measurements.PostConsensusTime()),
		fields.TotalConsensusTime(r.measurements.TotalConsensusTime()),
		fields.TotalDutyTime(r.measurements.TotalDutyTime()),
	)
	span.AddEvent(dutyFinishedEvent)

	return nil
}

// submitAttestations submits the attestations, if any, to the beacon node in one request, and records them as
// submitted.
func (r *CommitteeRunner) submitAttestations(
	ctx context.Context,
	logger *zap.Logger,
	attestationsToSubmit map[phase0.ValidatorIndex]*spec.VersionedAttestation,
) error {
	if len(attestationsToSubmit) == 0 {
		return nil
	}

	span := trace.SpanFromContext(ctx)

	validators := slices.Collect(maps.Keys(attestationsToSubmit))
	attestations := slices.Collect(maps.Values(attestationsToSubmit))
	aLogger := logger.With(zap.Any("validators", validators))

	const submittingAttestationsEvent = "submitting attestations"
	aLogger.Debug(submittingAttestationsEvent)
	span.AddEvent(submittingAttestationsEvent)

	submissionStart := time.Now()
	if err := r.beacon.SubmitAttestations(ctx, attestations); err != nil {
		recordFailedSubmission(ctx, spectypes.BNRoleAttester)
		const errMsg = "could not submit attestations"
		aLogger.Error(errMsg, zap.Error(err))
		return fmt.Errorf("%s: %w", errMsg, err)
	}

	// The beacon node has accepted them, so record that before anything below can fail.
	for _, validator := range validators {
		r.RecordSubmission(spectypes.BNRoleAttester, validator)
	}

	currentDutySlot, err := r.currentDutySlot()
	if err != nil {
		return fmt.Errorf("current duty slot: %w", err)
	}
	recordSuccessfulSubmission(ctx, int64(len(attestations)), r.NetworkConfig.EstimatedEpochAtSlot(currentDutySlot), spectypes.BNRoleAttester)
	attData, err := attestations[0].Data()
	if err != nil {
		return fmt.Errorf("could not get attestation data: %w", err)
	}
	const eventMsg = "✅ successfully submitted attestations"
	span.AddEvent(eventMsg, trace.WithAttributes(
		observability.BeaconBlockRootAttribute(attData.BeaconBlockRoot),
		observability.DutyRoundAttribute(r.State.RunningInstance.State.Round),
		observability.ValidatorCountAttribute(len(attestations)),
	))
	aLogger.Info(eventMsg,
		fields.BlockRoot(attData.BeaconBlockRoot),
		fields.Took(time.Since(submissionStart)),
		fields.Count(len(attestations)),
	)

	return nil
}

// submitSyncCommitteeMessages submits the sync-committee messages, if any, to the beacon node in one request, and
// records them as submitted.
func (r *CommitteeRunner) submitSyncCommitteeMessages(
	ctx context.Context,
	logger *zap.Logger,
	syncCommitteeMessagesToSubmit map[phase0.ValidatorIndex]*altair.SyncCommitteeMessage,
) error {
	if len(syncCommitteeMessagesToSubmit) == 0 {
		return nil
	}

	span := trace.SpanFromContext(ctx)

	validators := slices.Collect(maps.Keys(syncCommitteeMessagesToSubmit))
	syncCommitteeMessages := slices.Collect(maps.Values(syncCommitteeMessagesToSubmit))
	scLogger := logger.With(zap.Any("validators", validators))

	const submittingSyncCommitteeEvent = "submitting sync committee"
	scLogger.Debug(submittingSyncCommitteeEvent)
	span.AddEvent(submittingSyncCommitteeEvent)

	submissionStart := time.Now()
	if err := r.beacon.SubmitSyncMessages(ctx, syncCommitteeMessages); err != nil {
		recordFailedSubmission(ctx, spectypes.BNRoleSyncCommittee)
		const errMsg = "could not submit sync committee messages"
		scLogger.Error(errMsg, zap.Error(err))
		return fmt.Errorf("%s: %w", errMsg, err)
	}

	// The beacon node has accepted them, so record that before anything below can fail.
	for _, validator := range validators {
		r.RecordSubmission(spectypes.BNRoleSyncCommittee, validator)
	}

	currentDutySlot, err := r.currentDutySlot()
	if err != nil {
		return fmt.Errorf("current duty slot: %w", err)
	}
	recordSuccessfulSubmission(ctx, int64(len(syncCommitteeMessages)), r.NetworkConfig.EstimatedEpochAtSlot(currentDutySlot), spectypes.BNRoleSyncCommittee)
	const eventMsg = "✅ successfully submitted sync committee"
	span.AddEvent(eventMsg, trace.WithAttributes(
		observability.BeaconSlotAttribute(currentDutySlot),
		observability.DutyRoundAttribute(r.State.RunningInstance.State.Round),
		observability.BeaconBlockRootAttribute(syncCommitteeMessages[0].BeaconBlockRoot),
		observability.ValidatorCountAttribute(len(syncCommitteeMessages)),
		attribute.Float64("ssv.validator.duty.submission_time", time.Since(submissionStart).Seconds()),
		attribute.Float64("ssv.validator.duty.consensus_time_total", time.Since(r.measurements.consensusStart).Seconds()),
	))
	scLogger.Info(eventMsg,
		fields.BlockRoot(syncCommitteeMessages[0].BeaconBlockRoot),
		fields.Took(time.Since(submissionStart)),
		fields.Count(len(syncCommitteeMessages)),
	)

	return nil
}

// concludeDutyFlow closes out a finished duty flow: it stops the duty-flow measurement, records the
// total-duty-duration sample and logs the operator-visible completion line. Only the terminals that
// conclude the duty correctly — the success one and both not_required ones — route through here;
// failed and stuck duties are counted in duty.outcome but deliberately record no duration, so the
// duration histogram covers correct completions only. The caller marks the outcome and adds the span
// event; extraFields carries the per-terminal timings (post-consensus, total-consensus) that sit
// between the always-present consensus fields and the total duty time.
func (r *CommitteeRunner) concludeDutyFlow(ctx context.Context, logger *zap.Logger, event string, extraFields ...zap.Field) {
	r.measurements.EndDutyFlow()
	recordTotalDutyDuration(ctx, r.measurements.TotalDutyTime(), spectypes.RoleCommittee, r.State.RunningInstance.State.Round)

	logFields := make([]zap.Field, 0, len(extraFields)+3)
	logFields = append(logFields,
		fields.ConsensusTime(r.measurements.ConsensusTime()),
		fields.ConsensusRounds(uint64(r.State.RunningInstance.State.Round)),
	)
	logFields = append(logFields, extraFields...)
	logFields = append(logFields, fields.TotalDutyTime(r.measurements.TotalDutyTime()))

	logger.Info(event, logFields...)
}

const maxLoggedMissingValidators = 20

// HasSubmittedAllValidatorDuties -- Returns true if the runner has done submissions for all validators for the given slot
func (r *CommitteeRunner) HasSubmittedAllValidatorDuties(attestationMap map[phase0.ValidatorIndex][32]byte, syncCommitteeMap map[phase0.ValidatorIndex][32]byte) bool {
	submitted, expected, _, _ := r.submissionProgress(attestationMap, syncCommitteeMap)
	return submitted >= expected
}

func (r *CommitteeRunner) isOwnValidator(valIdx phase0.ValidatorIndex) bool {
	return r.BaseRunner != nil && r.Share[valIdx] != nil
}

func (r *CommitteeRunner) submissionProgress(attestationMap, syncCommitteeMap map[phase0.ValidatorIndex][32]byte) (submitted, expected uint64, missing []missingValidator, truncated bool) {
	expected = uint64(len(attestationMap) + len(syncCommitteeMap))
	for valIdx := range attestationMap {
		if r.HasSubmitted(spectypes.BNRoleAttester, valIdx) {
			submitted++
		} else {
			missing = append(missing, missingValidator{
				Role:           spectypes.BNRoleAttester.String(),
				ValidatorIndex: valIdx,
				OwnValidator:   r.isOwnValidator(valIdx),
			})
		}
	}
	for valIdx := range syncCommitteeMap {
		if r.HasSubmitted(spectypes.BNRoleSyncCommittee, valIdx) {
			submitted++
		} else {
			missing = append(missing, missingValidator{
				Role:           spectypes.BNRoleSyncCommittee.String(),
				ValidatorIndex: valIdx,
				OwnValidator:   r.isOwnValidator(valIdx),
			})
		}
	}
	if len(missing) > 0 {
		slices.SortFunc(missing, func(a, b missingValidator) int {
			if c := cmp.Compare(a.Role, b.Role); c != 0 {
				return c
			}
			return cmp.Compare(a.ValidatorIndex, b.ValidatorIndex)
		})
		if len(missing) > maxLoggedMissingValidators {
			missing = missing[:maxLoggedMissingValidators]
			truncated = true
		}
	}
	return submitted, expected, missing, truncated
}

// RecordSubmission -- Records a submission for the (role, validator index, slot) tuple
func (r *CommitteeRunner) RecordSubmission(role spectypes.BeaconRole, valIdx phase0.ValidatorIndex) {
	if _, ok := r.submittedDuties[role]; !ok {
		r.submittedDuties[role] = make(map[phase0.ValidatorIndex]struct{})
	}
	r.submittedDuties[role][valIdx] = struct{}{}
}

// HasSubmitted -- Returns true if there is a record of submission for the (role, validator index, slot) tuple
func (r *CommitteeRunner) HasSubmitted(role spectypes.BeaconRole, valIdx phase0.ValidatorIndex) bool {
	if _, ok := r.submittedDuties[role]; !ok {
		return false
	}
	_, ok := r.submittedDuties[role][valIdx]
	return ok
}

func findValidators(
	expectedRoot [32]byte,
	attestationMap map[phase0.ValidatorIndex][32]byte,
	committeeMap map[phase0.ValidatorIndex][32]byte) (spectypes.BeaconRole, []phase0.ValidatorIndex, bool) {
	var validators []phase0.ValidatorIndex

	// look for the expectedRoot in the attestationMap
	for validator, root := range attestationMap {
		if root == expectedRoot {
			validators = append(validators, validator)
		}
	}
	if len(validators) > 0 {
		return spectypes.BNRoleAttester, validators, true
	}
	// look for the expectedRoot in the committeeMap
	for validator, root := range committeeMap {
		if root == expectedRoot {
			validators = append(validators, validator)
		}
	}
	if len(validators) > 0 {
		return spectypes.BNRoleSyncCommittee, validators, true
	}
	return spectypes.BNRoleUnknown, nil, false
}

// expectedPreConsensusRootsAndDomain is not needed because there is no pre-consensus phase.
func (r *CommitteeRunner) expectedPreConsensusRootsAndDomain() ([]spectypes.HashRoot, phase0.DomainType, error) {
	return nil, spectypes.DomainError, errors.New("no pre consensus roots for committee runner")
}

// expectedPostConsensusRootsAndDomains is unused: the committee runner validates its mixed-domain roots itself
// instead we rely on expectedPostConsensusRootsAndBeaconObjects that is called later
func (r *CommitteeRunner) expectedPostConsensusRootsAndDomains(context.Context) ([]PostConsensusRoot, error) {
	return nil, errors.New("unexpected expectedPostConsensusRootsAndDomains func call")
}

func (r *CommitteeRunner) expectedPostConsensusRootsAndBeaconObjects(ctx context.Context, logger *zap.Logger) (
	attestationMap map[phase0.ValidatorIndex][32]byte,
	syncCommitteeMap map[phase0.ValidatorIndex][32]byte,
	beaconObjects map[phase0.ValidatorIndex]map[[32]byte]any, err error,
) {
	attestationMap = make(map[phase0.ValidatorIndex][32]byte)
	syncCommitteeMap = make(map[phase0.ValidatorIndex][32]byte)
	beaconObjects = make(map[phase0.ValidatorIndex]map[[32]byte]any)
	committeeDuty, err := r.currentCommitteeDuty()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("current committee duty: %w", err)
	}
	slot := committeeDuty.DutySlot()
	epoch := r.NetworkConfig.EstimatedEpochAtSlot(slot)
	dataVersion, _ := r.NetworkConfig.ForkAtEpoch(epoch)

	// Decode into the slot's fork prototype (GloasBeaconVote carries the attestation index on Gloas).
	decidedVote := spectypes.Encoder(&ssvtypes.PreGloasBeaconVote{})
	if r.NetworkConfig.IsGloas(epoch) {
		decidedVote = &gloas.GloasBeaconVote{}
	}
	if err := decidedVote.Decode(r.State.DecidedValue); err != nil {
		return nil, nil, nil, fmt.Errorf("could not decode beacon vote: %w", err)
	}
	beaconVote, gloasAttestationIndex, err := decidedAttestationVote(decidedVote)
	if err != nil {
		return nil, nil, nil, err
	}

	// Skips fall into two classes: guard invalidations are benign (the #2903 divergent-validator-sets
	// case — the duty is genuinely not this operator's to submit), while construction / domain-data /
	// signing-root failures mean a submission was missed. The distinction only matters when NOTHING
	// could be built: partial failures keep the per-validator debug-and-continue behavior so one
	// validator's failure never blocks the others' submissions, but an all-failure empty result must
	// surface as an error — otherwise the caller's len(beaconObjects)==0 branch would conclude the
	// duty not_required, masking the miss (the sibling AggregatorCommitteeRunner surfaces these
	// errors for the same reason).
	var constructionErr error

	for _, validatorDuty := range committeeDuty.ValidatorDuties {
		if validatorDuty == nil {
			continue
		}
		if err := r.DutyGuard.ValidDuty(validatorDuty.Type, spectypes.ValidatorPK(validatorDuty.PubKey), validatorDuty.DutySlot()); err != nil {
			logger.Warn("duty is no longer valid", fields.Validator(validatorDuty.PubKey[:]), fields.BeaconRole(validatorDuty.Type), zap.Error(err))
			continue
		}
		logger := logger.With(fields.Validator(validatorDuty.PubKey[:]))
		slot := validatorDuty.DutySlot()
		epoch := r.NetworkConfig.EstimatedEpochAtSlot(slot)
		switch validatorDuty.Type {
		case spectypes.BNRoleAttester:
			// Attestation object
			attestationData := constructAttestationData(beaconVote, validatorDuty, dataVersion, gloasAttestationIndex)
			attestationResponse, err := ssvtypes.ConstructVersionedAttestationWithoutSignature(attestationData, dataVersion, validatorDuty)
			if err != nil {
				logger.Debug("failed to construct attestation", zap.Error(err))
				constructionErr = errors.Join(constructionErr, fmt.Errorf("construct attestation (validator %d): %w", validatorDuty.ValidatorIndex, err))
				continue
			}

			// Root
			domain, err := r.GetBeaconNode().DomainData(ctx, epoch, spectypes.DomainAttester)
			if err != nil {
				logger.Debug("failed to get attester domain", zap.Error(err))
				constructionErr = errors.Join(constructionErr, fmt.Errorf("get attester domain (validator %d): %w", validatorDuty.ValidatorIndex, err))
				continue
			}

			root, err := spectypes.ComputeETHSigningRoot(attestationData, domain)
			if err != nil {
				logger.Debug("failed to compute attester root", zap.Error(err))
				constructionErr = errors.Join(constructionErr, fmt.Errorf("compute attester root (validator %d): %w", validatorDuty.ValidatorIndex, err))
				continue
			}

			// Add to map
			attestationMap[validatorDuty.ValidatorIndex] = root
			if _, ok := beaconObjects[validatorDuty.ValidatorIndex]; !ok {
				beaconObjects[validatorDuty.ValidatorIndex] = make(map[[32]byte]any)
			}
			beaconObjects[validatorDuty.ValidatorIndex][root] = attestationResponse
		case spectypes.BNRoleSyncCommittee:
			// Sync committee beacon object
			syncMsg := &altair.SyncCommitteeMessage{
				Slot:            slot,
				BeaconBlockRoot: beaconVote.BlockRoot,
				ValidatorIndex:  validatorDuty.ValidatorIndex,
			}

			// Root
			domain, err := r.GetBeaconNode().DomainData(ctx, epoch, spectypes.DomainSyncCommittee)
			if err != nil {
				logger.Debug("failed to get sync committee domain", zap.Error(err))
				constructionErr = errors.Join(constructionErr, fmt.Errorf("get sync committee domain (validator %d): %w", validatorDuty.ValidatorIndex, err))
				continue
			}
			// Eth root
			blockRoot := spectypes.SSZBytes(beaconVote.BlockRoot[:])
			root, err := spectypes.ComputeETHSigningRoot(blockRoot, domain)
			if err != nil {
				logger.Debug("failed to compute sync committee root", zap.Error(err))
				constructionErr = errors.Join(constructionErr, fmt.Errorf("compute sync committee root (validator %d): %w", validatorDuty.ValidatorIndex, err))
				continue
			}

			// Set root and beacon object
			syncCommitteeMap[validatorDuty.ValidatorIndex] = root
			if _, ok := beaconObjects[validatorDuty.ValidatorIndex]; !ok {
				beaconObjects[validatorDuty.ValidatorIndex] = make(map[[32]byte]any)
			}
			beaconObjects[validatorDuty.ValidatorIndex][root] = syncMsg
		default:
			return nil, nil, nil, fmt.Errorf("invalid duty type: %s", validatorDuty.Type)
		}
	}
	if len(beaconObjects) == 0 && constructionErr != nil {
		return nil, nil, nil, fmt.Errorf("no beacon objects could be built: %w", constructionErr)
	}
	return attestationMap, syncCommitteeMap, beaconObjects, nil
}

func (r *CommitteeRunner) executeDuty(ctx context.Context, logger *zap.Logger, duty spectypes.Duty) error {
	span := trace.SpanFromContext(ctx)

	r.measurements.StartDutyFlow()

	start := time.Now()
	slot := duty.DutySlot()

	attData, _, err := r.GetBeaconNode().GetAttestationData(ctx, slot)
	if err != nil {
		return fmt.Errorf("failed to get attestation data: %w", err)
	}

	const attestationDataFetchedEvent = "fetched attestation data from CL"
	logger.Debug(attestationDataFetchedEvent, fields.Took(time.Since(start)))
	span.AddEvent(attestationDataFetchedEvent)

	// On Gloas slots the consensus value is a GloasBeaconVote carrying the BN-supplied attestation
	// index (SIP #94 §2); before Gloas it is a PreGloasBeaconVote. Both implement spectypes.Encoder, so
	// the QBFT plumbing is identical — only the value type and its checker differ.
	var input spectypes.Encoder
	if r.NetworkConfig.IsGloasAtSlot(slot) {
		gloasVote := &gloas.GloasBeaconVote{
			BlockRoot:            attData.BeaconBlockRoot,
			Source:               attData.Source,
			Target:               attData.Target,
			AttestationDataIndex: attData.Index,
		}
		input = gloasVote
		// The operator's own view for the §2 same-slot check, fixed here at instance start: the block its
		// beacon node's head events named for this slot, if it has arrived.
		var sameSlotBlockRoot *phase0.Root
		if root, ok := r.GetBeaconNode().HeadRootAtSlot(slot); ok {
			sameSlotBlockRoot = &root
		}
		r.ValCheck = ssv.NewGloasVoteChecker(r.signer, slot, r.attestingValidators, gloasVote, sameSlotBlockRoot)
		logger.Debug("built gloas attestation vote",
			fields.Slot(slot),
			zap.Uint64("payload_status_index", uint64(attData.Index)))
	} else {
		vote := &ssvtypes.PreGloasBeaconVote{
			BlockRoot: attData.BeaconBlockRoot,
			Source:    attData.Source,
			Target:    attData.Target,
		}
		input = vote
		r.ValCheck = ssv.NewVoteChecker(r.signer, slot, r.attestingValidators, vote)
	}

	r.measurements.StartConsensus()
	if err := r.decide(ctx, logger, duty.DutySlot(), input, r.ValCheck); err != nil {
		return fmt.Errorf("qbft-decide: %w", err)
	}

	return nil
}

func (r *CommitteeRunner) GetSigner() ekm.BeaconSigner {
	return r.signer
}

func (r *CommitteeRunner) GetOperatorSigner() ssvtypes.OperatorSigner {
	return r.operatorSigner
}

func (r *CommitteeRunner) GetDoppelgangerHandler() DoppelgangerProvider {
	return r.doppelgangerHandler
}

func constructAttestationData(vote *ssvtypes.PreGloasBeaconVote, duty *spectypes.ValidatorDuty, version spec.DataVersion, gloasIndex *phase0.CommitteeIndex) *phase0.AttestationData {
	attData := &phase0.AttestationData{
		Slot:            duty.Slot,
		Index:           duty.CommitteeIndex,
		BeaconBlockRoot: vote.BlockRoot,
		Source:          vote.Source,
		Target:          vote.Target,
	}
	switch {
	case gloasIndex != nil:
		// SIP #94 §2: under Gloas the index is the decided payload-status value (0/1), not a committee index.
		attData.Index = *gloasIndex
	case version >= spec.DataVersionElectra:
		attData.Index = 0 // EIP-7549: Index should be set to 0
	}
	return attData
}
