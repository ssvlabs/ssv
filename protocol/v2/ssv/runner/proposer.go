package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/attestantio/go-eth2-client/api"
	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/bellatrix"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	spectypes "github.com/ssvlabs/ssv-spec/types"

	"github.com/ssvlabs/ssv/ssvsigner/ekm"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability"
	"github.com/ssvlabs/ssv/observability/log/fields"
	"github.com/ssvlabs/ssv/protocol/v2/blockchain/beacon"
	blindutil "github.com/ssvlabs/ssv/protocol/v2/blockchain/beacon/blind"
	protocolp2p "github.com/ssvlabs/ssv/protocol/v2/p2p"
	"github.com/ssvlabs/ssv/protocol/v2/qbft/controller"
	"github.com/ssvlabs/ssv/protocol/v2/ssv"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

type ProposerRunner struct {
	*BaseRunner

	beacon              beacon.BeaconNode
	network             protocolp2p.Network
	signer              ekm.BeaconSigner
	operatorSigner      ssvtypes.OperatorSigner
	doppelgangerHandler DoppelgangerProvider
	measurements        *dutyMeasurements
	graffiti            []byte

	// ValCheck is used to validate the qbft-value(s) proposed by other Operators.
	ValCheck ssv.ValueChecker

	// proposerDelay allows Operator to configure a delay to wait out before requesting Ethereum
	// block to propose if this Operator is proposer-duty Leader. This allows Operator to extract
	// higher MEV. proposerDelayEPBS is its post-Gloas counterpart (see proposerDelayForSlot).
	proposerDelay     time.Duration
	proposerDelayEPBS time.Duration

	// cachedFullBlock holds the initially fetched full (non-blinded) block
	// for this duty on this operator, if any. Used so that the leader of the
	// decided QBFT round can submit the full block + blobs after signatures are
	// collected, while still proposing a blinded value during QBFT.
	cachedFullBlock *api.VersionedProposal
	// cachedBlindedBlockSSZ is the blinded SSZ of the block this operator fetched, full or blinded.
	// Post-consensus compares the decided value with it to tell whether this operator's beacon node
	// produced the decided block.
	cachedBlindedBlockSSZ []byte

	// builders is the cluster's direct-builder config, resolved once at construction: the produceBlockV4
	// POST body is assembled from it plus the per-slot reconstructed auths. Not Configured() -> a neutral
	// local-build POST body.
	builders gloas.ResolvedBuilderConfig
	// requestAuthCache holds the per-slot reconstructed builder auths this operator attaches to the
	// produceBlockV4 POST. Shared with the §5 dispatcher that writes it; nil pre-Gloas / no overlay.
	requestAuthCache *ssv.RequestAuthCache
	// cutoffFeeRecipientProvider and feeRecipientProvider give the addresses a self-built payload may pay (see
	// expectedSelfBuildFeeRecipients).
	cutoffFeeRecipientProvider ssv.CutoffFeeRecipientProvider
	feeRecipientProvider       feeRecipientProvider
	// gloasDuty is the running duty's Gloas state, reset as a whole when a duty starts.
	gloasDuty gloasDutyState
}

// gloasDutyState is a proposer duty's Gloas (ePBS) state.
type gloasDutyState struct {
	// producedRoot, builderURL and producedEnvelope are this operator's own §4 produce output: the block
	// root, the winning builder's URL, and a self-build's reveal data. Eth-Builder-Url is echoed only when
	// the decided block is this operator's own (decidedBuilderURL), and only an operator whose envelope the
	// decided value commits to publishes the reveal (publishEnvelope). The reveal data (payload, blobs,
	// proofs) is released once it can no longer be published (releaseProducedEnvelope).
	producedRoot     [32]byte
	builderURL       string
	producedEnvelope *gloas.ProducedEnvelope
	// envelopeMatch caches matchProducedEnvelope's outcome, set once the value is decided.
	envelopeMatch envelopeMatch
	// decidedProposal, blockSigningRoot and envelopeSigningRoot are the decided value and its post-consensus
	// signing roots, resolved at the first post-consensus quorum and reused by later ones. The envelope root
	// is zero when none is expected (external bid); awaitingEnvelope reads it, having no context for the
	// domain lookup that deriving it takes.
	decidedProposal     *gloas.GloasProposalData
	blockSigningRoot    [32]byte
	envelopeSigningRoot [32]byte
	// blockSubmitAttempted is set once the block's signature reconstructs and the block is submitted,
	// whatever the beacon nodes answer. The reveal waits for it, as a beacon node ignores an envelope whose
	// block it hasn't seen (SIP #94 §6).
	blockSubmitAttempted bool
	// envelopeHandled is set once the reveal is settled: its signature reconstructed, or failed in a way no
	// later share can fix. The reveal runs at most once.
	envelopeHandled bool
	// revealWatch counts a reveal miss when the slot ends unless the envelope signature reconstructs first
	// (watchEnvelopeReveal). Only the builder operator starts it, as it submits the block.
	revealWatch *time.Timer
}

var _ PostConsensusAwaiter = (*ProposerRunner)(nil)

// ProposerRunnerOptions bundles all dependencies required by NewProposerRunner.
type ProposerRunnerOptions struct {
	BaseRunnerOptions

	QBFTController      *controller.Controller
	DoppelgangerHandler DoppelgangerProvider
	ValCheck            ssv.ValueChecker
	HighestDecidedSlot  phase0.Slot
	Graffiti            []byte
	// ProposerDelay allows Operator to configure a delay to wait out before requesting Ethereum
	// block to propose if this Operator is proposer-duty Leader. This allows Operator to extract
	// higher MEV. ProposerDelayEPBS is its post-Gloas counterpart, applied from the Gloas fork on.
	ProposerDelay     time.Duration
	ProposerDelayEPBS time.Duration

	// Builders / RequestAuthCache feed the produceBlockV4 POST body (beacon-APIs#630). Optional
	// (empty / nil pre-Gloas or when the direct-builder overlay is unconfigured).
	Builders         gloas.BuilderConfig
	RequestAuthCache *ssv.RequestAuthCache

	// CutoffFeeRecipientProvider / FeeRecipientProvider give the validator's fee recipient as of a cutoff and the
	// current one, the addresses a Gloas self-build may pay (see expectedSelfBuildFeeRecipients).
	CutoffFeeRecipientProvider ssv.CutoffFeeRecipientProvider
	FeeRecipientProvider       feeRecipientProvider
}

func NewProposerRunner(opts ProposerRunnerOptions) (Runner, error) {
	if len(opts.Share) != 1 {
		return nil, errors.New("must have one share")
	}

	// Resolve the builder config once per validator — the §4 produce path reads the pre-decoded form.
	// Startup already validated it.
	builders, err := gloas.ResolveBuilderConfig(opts.Builders)
	if err != nil {
		return nil, fmt.Errorf("resolve builder config: %w", err)
	}

	return &ProposerRunner{
		BaseRunner: &BaseRunner{
			RunnerRoleType:     spectypes.RoleProposer,
			NetworkConfig:      opts.NetworkConfig,
			Share:              opts.Share,
			QBFTController:     opts.QBFTController,
			highestDecidedSlot: opts.HighestDecidedSlot,
		},

		beacon:              opts.Beacon,
		network:             opts.Network,
		signer:              opts.Signer,
		operatorSigner:      opts.OperatorSigner,
		doppelgangerHandler: opts.DoppelgangerHandler,
		ValCheck:            opts.ValCheck,
		measurements:        newMeasurementsStore(),
		graffiti:            opts.Graffiti,

		proposerDelay:     opts.ProposerDelay,
		proposerDelayEPBS: opts.ProposerDelayEPBS,
		builders:          builders,
		requestAuthCache:  opts.RequestAuthCache,

		cutoffFeeRecipientProvider: opts.CutoffFeeRecipientProvider,
		feeRecipientProvider:       opts.FeeRecipientProvider,
	}, nil
}

func (r *ProposerRunner) StartNewDuty(ctx context.Context, logger *zap.Logger, duty spectypes.Duty, quorum uint64) error {
	validatorDuty, err := validatorDutyFromDuty(duty)
	if err != nil {
		return err
	}

	return r.baseStartNewDuty(ctx, logger, r, validatorDuty, quorum)
}

func (r *ProposerRunner) ProcessPreConsensus(ctx context.Context, logger *zap.Logger, signedMsg *spectypes.PartialSignatureMessages) (err error) {
	// Reuse the existing span instead of generating new one to keep tracing-data lightweight.
	span := trace.SpanFromContext(ctx)

	hasQuorum, roots, err := r.basePreConsensusMsgProcessing(ctx, logger, r, signedMsg)
	if err != nil {
		return fmt.Errorf("failed processing randao message: %w", err)
	}
	// hasQuorum is set only when a root just reached quorum.
	if !hasQuorum {
		return nil
	}

	// We have quorum and are committed to completing this duty here, so a failure below fails it, and no
	// reveal can follow. The exception is a recoverable reconstruct failure (see reconstructQuorumSig): a later
	// share brings the root back to quorum and re-enters here.
	defer func() {
		if err != nil && !isRecoverableReconstructError(err) {
			r.markDutyFailed(err)
			r.releaseProducedEnvelope()
		}
	}()

	// only 1 root, verified in expectedPreConsensusRootsAndDomain
	root := roots[0]

	randao, err := r.reconstructQuorumSig(r.State.PreConsensusContainer, root, r.GetShare(), "pre-consensus")
	if err != nil {
		return err
	}
	fullSig := randao[:]

	r.measurements.EndPreConsensus()
	recordPreConsensusDuration(ctx, r.measurements.PreConsensusTime(), spectypes.RoleProposer)

	duty, err := r.currentValidatorDuty()
	if err != nil {
		return fmt.Errorf("current validator duty: %w", err)
	}

	// Sleep the remaining proposerDelay since slot start, ensuring on-time proposals even if duty began late.
	if timeLeft := r.remainingProposerDelay(duty.Slot, time.Now()); timeLeft > 0 {
		select {
		case <-time.After(timeLeft):
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	waitedOutProposerDelayEvent := fmt.Sprintf("waited out proposer delay of %dms", r.proposerDelayForSlot(duty.Slot).Milliseconds())
	logger.Debug(waitedOutProposerDelayEvent)
	span.AddEvent(waitedOutProposerDelayEvent)

	duty, err = r.currentValidatorDuty()
	if err != nil {
		return fmt.Errorf("current validator duty: %w", err)
	}

	// Fetch the block our operator will propose if it is a Leader (note, even if our operator
	// isn't leading the 1st QBFT round it might become a Leader in case of round change - hence
	// we are always fetching Ethereum block here just in case we need to propose it).
	var input *spectypes.ProposerConsensusData
	if r.NetworkConfig.IsGloasAtSlot(duty.Slot) {
		input, err = r.gloasProposalInput(ctx, logger, duty, fullSig, r.gloasBuilderConfig(ctx, duty.Slot))
		if err != nil {
			return err
		}
	} else {
		start := time.Now()
		vBlk, _, err := r.GetBeaconNode().GetBeaconBlock(ctx, duty.Slot, r.graffiti, fullSig)
		if err != nil {
			return fmt.Errorf("get beacon block: %w", err)
		}
		// Log essentials about the retrieved block.
		logFields, proposalTraceAttrs := proposalCommonFields(vBlk)
		logFields = append(
			logFields,
			zap.Duration("proposer_delay", r.proposerDelay),
			fields.Took(time.Since(start)),
		)

		feeRecipient, err := vBlk.FeeRecipient()
		if err != nil {
			logFields = append(logFields, zap.NamedError("feeRecipient_err", err))
		} else {
			logFields = append(logFields, fields.FeeRecipient(feeRecipient[:]))
		}
		const eventMsg = "🧊 got beacon block proposal"
		logger.Info(eventMsg, logFields...)
		span.AddEvent(eventMsg, trace.WithAttributes(proposalTraceAttrs...))

		// Ensure we propose a blinded block in QBFT. If the beacon returned a full
		// block, convert it to blinded form by swapping the execution payload with
		// its header (+ cache the original block so we can submit it later).
		// Consensus value carries the blinded block SSZ.
		blindedVBlk, blindedMarshaler, err := blindutil.EnsureBlinded(vBlk)
		if err != nil {
			return fmt.Errorf("failed to blind full block: %w", err)
		}

		byts, err := blindedMarshaler.MarshalSSZ()
		if err != nil {
			return fmt.Errorf("could not marshal blinded beacon block: %w", err)
		}

		// Keep the fetched block for post-consensus: its blinded SSZ to recognize it once decided,
		// and, if full, the block itself to submit with its payload.
		r.cachedBlindedBlockSSZ = byts
		if !vBlk.Blinded {
			r.cachedFullBlock = vBlk
		}

		input = &spectypes.ProposerConsensusData{
			Duty:    *duty,
			Version: blindedVBlk.Version,
			DataSSZ: byts,
		}
	}

	r.measurements.StartConsensus()
	err = r.decide(ctx, logger, duty.Slot, input, r.ValCheck)
	if errors.Is(err, ssv.ErrBidFeeRecipient) {
		// The block's external bid doesn't pay the proposer preferences' fee recipient, or this operator can't read
		// that one. Rather than start no instance, and so vote on no proposal for the slot, it proposes a self-build,
		// whose bid pays nothing and so passes the check.
		logger.Warn("gloas bid fails the fee recipient check, falling back to a self-build", zap.Error(err))
		if input, err = r.gloasProposalInput(ctx, logger, duty, fullSig, gloas.SelfBuildProduceConfig()); err != nil {
			return fmt.Errorf("self-build fallback: %w", err)
		}
		r.measurements.StartConsensus()
		err = r.decide(ctx, logger, duty.Slot, input, r.ValCheck)
	}
	if err != nil {
		return fmt.Errorf("qbft-decide: %w", err)
	}

	return nil
}

// gloasProposalInput fetches the Gloas (ePBS) block this operator would propose, sending builderConfig as the
// produceBlockV4 POST body, and wraps it as the QBFT consensus value: GloasProposalData, the block plus the
// self-build payload_root (SIP #94 §4). The block carries only the execution-payload bid, so unlike the pre-Gloas
// path there is no blinding; the payload_root — hash_tree_root(envelope.payload), the one envelope field the block
// does not commit to — lets every operator derive and sign the §6 envelope in the block's post-consensus round.
// Zero for an external bid.
func (r *ProposerRunner) gloasProposalInput(
	ctx context.Context,
	logger *zap.Logger,
	duty *spectypes.ValidatorDuty,
	randaoReveal []byte,
	builderConfig *gloas.ProduceBuilderConfig,
) (*spectypes.ProposerConsensusData, error) {
	// Name the address a self-build should pay: with no proposer preferences for the slot, the beacon node may use
	// its default. Only Lodestar honors it, so the payload is checked as well.
	expected, lookupErr := r.expectedSelfBuildFeeRecipients(duty.Slot)
	var requested *bellatrix.ExecutionAddress
	if len(expected) > 0 {
		requested = &expected[0]
	}

	start := time.Now()
	produced, err := r.GetBeaconNode().GetGloasBeaconBlock(ctx, duty.Slot, r.graffiti, randaoReveal, builderConfig, requested)
	if err != nil {
		return nil, fmt.Errorf("get gloas beacon block: %w", err)
	}
	if produced == nil || produced.Block == nil {
		return nil, fmt.Errorf("get gloas beacon block: empty produce result")
	}
	block := produced.Block
	if block.Body == nil || block.Body.SignedExecutionPayloadBid == nil || block.Body.SignedExecutionPayloadBid.Message == nil {
		return nil, fmt.Errorf("get gloas beacon block: produced block carries no execution payload bid")
	}
	proposalData := &gloas.GloasProposalData{Block: block}

	// Remember this operator's own produce output so the §4 publish echoes Eth-Builder-Url only when the
	// decided block is this operator's own (owner-match — see decidedBuilderURL). The root is also what we
	// would sign, so a block we can't hash is unusable.
	root, err := block.HashTreeRoot()
	if err != nil {
		return nil, fmt.Errorf("hash tree root of produced gloas block: %w", err)
	}
	r.gloasDuty.producedRoot, r.gloasDuty.builderURL, r.gloasDuty.producedEnvelope = root, produced.BuilderURL, nil

	feeRecipient := block.Body.SignedExecutionPayloadBid.Message.FeeRecipient
	if proposalData.SelfBuild() {
		if produced.Envelope == nil || produced.Envelope.Envelope == nil || produced.Envelope.Envelope.Payload == nil {
			// The beacon node self-built but did not honor include_payload=true. Without the payload there is
			// no payload_root to decide on, and the value check rejects a self-build value without one — so
			// the block is unproposable, and the cluster could not reveal it anyway (SIP #94 §4/§6).
			return nil, fmt.Errorf("beacon node returned a self-build block without its payload despite include_payload=true")
		}
		payloadRoot, err := produced.Envelope.Envelope.Payload.HashTreeRoot()
		if err != nil {
			return nil, fmt.Errorf("hash tree root of produced execution payload: %w", err)
		}
		proposalData.PayloadRoot = payloadRoot
		// The reveal data of this operator's own block, published only if that block is decided (see
		// publishEnvelope).
		r.gloasDuty.producedEnvelope = produced.Envelope

		// A self-build's fees go to its payload's fee recipient. The bid's means nothing: Lighthouse leaves it zero.
		feeRecipient = produced.Envelope.Envelope.Payload.FeeRecipient
		checkSelfBuildFeeRecipient(logger, duty.Slot, feeRecipient, expected, lookupErr)
	}

	byts, err := proposalData.Encode()
	if err != nil {
		return nil, fmt.Errorf("could not marshal gloas proposal data: %w", err)
	}

	logFields := []zap.Field{
		fields.Slot(duty.Slot),
		zap.Duration("proposer_delay", r.proposerDelayForSlot(duty.Slot)),
		fields.Took(time.Since(start)),
		fields.FeeRecipient(feeRecipient[:]),
		zap.Bool("self_build", proposalData.SelfBuild()),
	}
	const eventMsg = "🧊 got gloas beacon block proposal"
	logger.Info(eventMsg, logFields...)
	trace.SpanFromContext(ctx).AddEvent(eventMsg)

	return &spectypes.ProposerConsensusData{
		Duty:    *duty,
		Version: networkconfig.DataVersionGloas,
		DataSSZ: byts,
	}, nil
}

// checkSelfBuildFeeRecipient logs a self-built payload that doesn't pay the validator's fee recipient. The block
// request names that one, but only Lodestar honors it: with no proposer preferences for the slot, another beacon node
// may use its default, which is the operator's address or, if unset, the zero address. The proposed value carries only
// the payload's root (SIP #94 §4), so each operator checks the payload it built itself, leading the duty or not.
// expected and lookupErr come from expectedSelfBuildFeeRecipients.
//
// The block is proposed all the same: refusing it would also lose the consensus reward, and save no fees.
func checkSelfBuildFeeRecipient(logger *zap.Logger, slot phase0.Slot, feeRecipient bellatrix.ExecutionAddress, expected []bellatrix.ExecutionAddress, lookupErr error) {
	isExpected := slices.Contains(expected, feeRecipient)
	logFields := []zap.Field{
		fields.Slot(slot),
		fields.FeeRecipient(feeRecipient[:]),
		zap.String("expected_fee_recipients", fmt.Sprintf("%x", expected)),
		zap.Error(lookupErr),
	}
	switch {
	case feeRecipient.IsZero():
		logger.Error("gloas self-build proposal missing fee recipient - fees will be burned", logFields...)
	case !isExpected && lookupErr != nil:
		logger.Warn("could not check the fee recipient of a gloas self-build proposal", logFields...)
	case !isExpected:
		logger.Warn("gloas self-build proposal pays its fees to an address other than the validator's fee recipient", logFields...)
	}
}

// expectedSelfBuildFeeRecipients returns the addresses a self-built payload for slot may pay: the validator's fee
// recipient as of the slot's cutoff, which the proposer preferences carry (SIP #94 §5), and its current one, which the
// proposal preparations carry and some beacon nodes fall back to. They differ for up to two epochs after the owner
// changes it. One that can't be read is left out, and the error says why. The block request names the first.
func (r *ProposerRunner) expectedSelfBuildFeeRecipients(slot phase0.Slot) ([]bellatrix.ExecutionAddress, error) {
	if r.cutoffFeeRecipientProvider == nil || r.feeRecipientProvider == nil {
		return nil, errors.New("no fee recipient provider")
	}
	var expected []bellatrix.ExecutionAddress
	cutoff := r.NetworkConfig.ProposerPreferencesFeeRecipientCutoff(r.NetworkConfig.EstimatedEpochAtSlot(slot))
	atCutoff, cutoffErr := r.cutoffFeeRecipientProvider.GetFeeRecipientAt(cutoff)
	if cutoffErr == nil {
		expected = append(expected, atCutoff)
	}
	current, currentErr := r.feeRecipientProvider.GetFeeRecipient(r.GetShare().ValidatorPubKey)
	if currentErr == nil && !slices.Contains(expected, current) {
		expected = append(expected, current)
	}
	return expected, errors.Join(cutoffErr, currentErr)
}

// gloasBuilderConfig assembles the produceBlockV4 POST body from the cluster's direct-builder config and
// the per-slot reconstructed auths (beacon-APIs#630), or nil when nothing is configured (the goclient then
// POSTs a neutral local-build config). Builders whose auth missed quorum this slot are omitted and counted
// by the auth-unavailable metric; the top-level p2p knobs are always carried.
func (r *ProposerRunner) gloasBuilderConfig(ctx context.Context, slot phase0.Slot) *gloas.ProduceBuilderConfig {
	if !r.builders.Configured() {
		return nil
	}
	var auths map[string]*gloas.SignedBuilderRequestAuth
	if r.requestAuthCache != nil {
		auths = r.requestAuthCache.Get(slot)
	}
	cfg, authUnavailable := gloas.BuildProduceConfig(r.builders, auths)
	if authUnavailable > 0 {
		recordProposalAuthUnavailable(ctx, authUnavailable)
	}
	return &cfg
}

func (r *ProposerRunner) ProcessConsensus(ctx context.Context, logger *zap.Logger, signedMsg *spectypes.SignedSSVMessage) (err error) {
	// Reuse the existing span instead of generating new one to keep tracing-data lightweight.
	span := trace.SpanFromContext(ctx)

	span.AddEvent("processing QBFT consensus msg")
	decided, decidedValue, err := r.baseConsensusMsgProcessing(ctx, logger, r.ValCheck.CheckValue, signedMsg, &spectypes.ProposerConsensusData{})
	if err != nil {
		// Of the two ways decided comes with an error (see baseConsensusMsgProcessing), only a decided value this
		// runner can't take up leaves no taken-up value to validate post-consensus packets against, so only it rules
		// the reveal out.
		if decided && len(r.State.DecidedValue) == 0 {
			r.releaseProducedEnvelope()
		}
		return fmt.Errorf("failed processing consensus message: %w", err)
	}

	// Decided returns true only once so if it is true it must be for the current running instance
	if !decided {
		return nil
	}

	// An error from here on doesn't end the duty: the other operators' partials can still reach quorum on the
	// decided value, and this operator then completes the duty anyway. Note it for the watcher, which reports
	// it as the failure if nothing concludes the duty by its deadline.
	defer func() {
		if err != nil {
			r.noteDutyFailure(err)
		}
	}()

	r.measurements.EndConsensus()
	recordConsensusDuration(ctx, r.measurements.ConsensusTime(), spectypes.RoleProposer)

	cd := decidedValue.(*spectypes.ProposerConsensusData)
	span.SetAttributes(
		observability.BeaconSlotAttribute(cd.Duty.Slot),
		observability.ValidatorPublicKeyAttribute(cd.Duty.PubKey),
	)

	duty, err := r.currentValidatorDuty()
	if err != nil {
		return fmt.Errorf("current validator duty: %w", err)
	}

	var (
		blkRootToSign spectypes.HashRoot
		// proposalData is the decided Gloas value; its self-build payload_root adds the §6 envelope entry.
		proposalData *gloas.GloasProposalData
	)
	if r.NetworkConfig.IsGloasAtSlot(cd.Duty.Slot) {
		// Gloas blocks have no spectypes block version; decode the §4 wrapper, whose block is the value to sign.
		var decErr error
		proposalData, decErr = gloas.DecodeGloasProposalData(cd.DataSSZ)
		if decErr != nil {
			return fmt.Errorf("could not decode gloas proposal data from consensus data: %w", decErr)
		}
		blkRootToSign = proposalData.Block
		span.AddEvent("decided has a gloas block")

		// Only the builder operator can publish the reveal: unless the decided value commits to this
		// operator's own produced envelope, the payload and blobs go now rather than at the next proposal.
		r.matchProducedEnvelope(logger, proposalData)
	} else {
		versionedBlock, signingRoot, err := ssvtypes.PreGloasBlockData(cd)
		if err != nil {
			return fmt.Errorf("could not get block data from consensus data: %w", err)
		}
		blkRootToSign = signingRoot
		if versionedBlock.Blinded {
			span.AddEvent("decided has a blinded block")
		} else {
			span.AddEvent("decided has a vanilla block")
		}
	}

	if !r.doppelgangerHandler.CanSign(duty.ValidatorIndex) {
		// The duty stays open: from the other operators' partials this operator can still submit the block
		// and, on Gloas, publish the reveal if it built it.
		logger.Warn("Signing not permitted due to Doppelganger protection", fields.ValidatorIndex(duty.ValidatorIndex))
		return nil
	}

	span.AddEvent("signing beacon object")
	msg, err := signBeaconObject(
		ctx,
		r,
		r.NetworkConfig,
		duty,
		blkRootToSign,
		cd.Duty.Slot,
		spectypes.DomainProposer,
	)
	if err != nil {
		return fmt.Errorf("failed signing block: %w", err)
	}
	entries := []*spectypes.PartialSignatureMessage{msg}

	var envelopeSignErr error
	if proposalData != nil && proposalData.SelfBuild() {
		// The §6 blinded envelope derives from the decided value alone, so every operator signs its root
		// under DomainBeaconBuilder as a second entry of the block's packet — the reveal needs no round of
		// its own (SIP #94 §4/§6).
		envelope, err := proposalData.DeriveBlindedEnvelope()
		if err != nil {
			return fmt.Errorf("could not derive blinded envelope: %w", err)
		}
		envelopeMsg, err := signBeaconObject(
			ctx,
			r,
			r.NetworkConfig,
			duty,
			envelope,
			cd.Duty.Slot,
			phase0.DomainType(spectypes.DomainBeaconBuilder),
		)
		if err != nil {
			// The envelope entry is optional, so a signing failure mustn't cost the block entry: send the block
			// alone, leave the envelope to the other operators, and return the failure once the block is sent, as
			// ssv-spec does. A remote signer refuses the envelope on every self-built proposal, so its refusal
			// is logged at debug rather than warn.
			if errors.Is(err, ekm.ErrEnvelopeSigningUnsupported) {
				logger.Debug("remote signer can't sign the blinded envelope, sending the block partial alone",
					fields.Slot(cd.Duty.Slot))
			} else {
				logger.Warn("could not sign the blinded envelope, sending the block partial alone",
					fields.Slot(cd.Duty.Slot), zap.Error(err))
			}
			span.AddEvent("blinded envelope not signed")
			envelopeSignErr = withCode(spectypes.ProposerEnvelopeSignFailedErrorCode,
				fmt.Errorf("could not sign the blinded envelope: %w", err))
		} else {
			entries = append(entries, envelopeMsg)
		}
	}

	postConsensusMsg := &spectypes.PartialSignatureMessages{
		Type:     spectypes.PostConsensusPartialSig,
		Slot:     cd.Duty.Slot,
		Messages: entries,
	}

	r.measurements.StartPostConsensus()
	span.AddEvent("broadcasting post consensus partial signature message")
	if err := r.signAndBroadcastPostConsensusMsg(r.GetNetwork(), r.operatorSigner, r.GetShare().ValidatorPubKey, postConsensusMsg); err != nil {
		return fmt.Errorf("can't broadcast partial post consensus sig: %w", err)
	}
	const broadcastedPostConsensusMsgEvent = "broadcasted post-consensus partial signature message"
	logger.Debug(broadcastedPostConsensusMsgEvent)
	span.AddEvent(broadcastedPostConsensusMsgEvent)

	return envelopeSignErr
}

func (r *ProposerRunner) ProcessPostConsensus(ctx context.Context, logger *zap.Logger, signedMsg *spectypes.PartialSignatureMessages) (err error) {
	// Reuse the existing span instead of generating new one to keep tracing-data lightweight.
	span := trace.SpanFromContext(ctx)

	hasQuorum, roots, err := r.basePostConsensusMsgProcessing(ctx, logger, r, signedMsg)
	if err != nil {
		return fmt.Errorf("failed processing post consensus message: %w", err)
	}
	if !hasQuorum {
		return nil
	}

	validatorConsensusData := &spectypes.ProposerConsensusData{}
	if err := validatorConsensusData.Decode(r.State.DecidedValue); err != nil {
		return fmt.Errorf("could not decode decided validator consensus data: %w", err)
	}
	if r.NetworkConfig.IsGloasAtSlot(validatorConsensusData.Duty.Slot) {
		// At a Gloas slot the packet's two roots reach quorum independently, so the duty's outcome is
		// settled per root there.
		return r.processGloasPostConsensusQuorum(ctx, logger, span, validatorConsensusData, roots)
	}

	// We have quorum and are committed to completing this duty here, so a failure below fails it, except a
	// recoverable reconstruct failure (see reconstructQuorumSig).
	defer func() {
		if err != nil && !isRecoverableReconstructError(err) {
			r.markDutyFailed(err)
		}
	}()

	// only 1 root, verified by expectedPostConsensusRootsAndDomains
	specSig, err := r.reconstructPostConsensusSig(roots[0])
	if err != nil {
		return err
	}
	r.measurements.EndPostConsensus()
	recordPostConsensusDuration(ctx, r.measurements.PostConsensusTime(), spectypes.RoleProposer)

	r.doppelgangerHandler.ReportQuorum(r.GetShare().ValidatorIndex)

	const submittingBlockProposalEvent = "submitting block proposal"
	span.AddEvent(submittingBlockProposalEvent)
	logger.Info(submittingBlockProposalEvent)

	// The leader of the decided round submits its cached full block (with blobs) if the decided block
	// is the one it fetched; every other submit uses the decided blinded block. All operators submit, as
	// in ssv-spec's submitDecidedBlock, which keeps a builder block publishable if the leader's fails.
	// A beacon node lacking the payload (no builder, another relay, or another operator's local block)
	// can't publish it, so a failed submit of a block this operator's beacon node didn't produce is
	// expected: it concludes the duty not_published rather than failed.
	vBlk, _, err := ssvtypes.PreGloasBlockData(validatorConsensusData)
	if err != nil {
		return fmt.Errorf("could not get block data from consensus data: %w", err)
	}
	ownBlock := bytes.Equal(validatorConsensusData.DataSSZ, r.cachedBlindedBlockSSZ)
	leaderID := r.State.RunningInstance.Proposer()
	if r.cachedFullBlock != nil && leaderID == r.operatorSigner.GetOperatorID() {
		if ownBlock {
			logger.Debug("leader will use the original full block for proposal submission")
			vBlk = r.cachedFullBlock
		} else if ce := logger.Check(zap.DebugLevel,
			"leader will use the decided block for proposal submission because decided block root hash doesn't match cached block root hash",
		); ce != nil {
			// Hashing both blocks for their roots delays the submit, so it's done only when this is logged.
			ce.Write(blockRootField("decided_block_root", vBlk), blockRootField("cached_block_root", r.cachedFullBlock))
		}
	}

	loggerFields, proposalTraceAttrs := proposalCommonFields(vBlk)
	logger = logger.With(loggerFields...)

	start := time.Now()
	if err := r.GetBeaconNode().SubmitBeaconBlock(ctx, vBlk, specSig); err != nil {
		if !ownBlock {
			const notPublishedEvent = "could not submit another operator's beacon block"
			span.AddEvent(notPublishedEvent)
			logger.Info(notPublishedEvent, fields.Slot(validatorConsensusData.Duty.Slot), zap.Error(err))
			r.markDutyNotPublished(err)
			return nil
		}
		recordFailedSubmission(ctx, spectypes.BNRoleProposer)
		const errMsg = "could not submit beacon block"
		logger.Error(errMsg, fields.Slot(validatorConsensusData.Duty.Slot), zap.Error(err))
		return fmt.Errorf("%s: %w", errMsg, err)
	}
	return r.finishSubmittedProposal(ctx, logger, span, start, proposalTraceAttrs)
}

// finishSubmittedProposal records metrics, marks the duty succeeded, and logs after a proposal block
// has been submitted to the beacon node. submittedAt is when the submission started (for the Took
// metric); proposalTraceAttrs are block-specific span attributes (nil for Gloas).
func (r *ProposerRunner) finishSubmittedProposal(ctx context.Context, logger *zap.Logger, span trace.Span, submittedAt time.Time, proposalTraceAttrs []attribute.KeyValue) error {
	currentDutySlot, err := r.currentDutySlot()
	if err != nil {
		return fmt.Errorf("current duty slot: %w", err)
	}
	recordSuccessfulSubmission(ctx, 1, r.NetworkConfig.EstimatedEpochAtSlot(currentDutySlot), spectypes.BNRoleProposer)
	const submittedBlockProposalEvent = "✅ successfully submitted block proposal"
	submittedAttrs := append([]attribute.KeyValue{
		observability.BeaconSlotAttribute(currentDutySlot),
		observability.DutyRoundAttribute(r.State.RunningInstance.State.Round),
	}, proposalTraceAttrs...)
	span.AddEvent(submittedBlockProposalEvent, trace.WithAttributes(submittedAttrs...))
	logger.Info(submittedBlockProposalEvent, fields.Took(time.Since(submittedAt)))

	r.markDutySucceeded()
	r.measurements.EndDutyFlow()
	recordTotalDutyDuration(ctx, r.measurements.TotalDutyTime(), spectypes.RoleProposer, r.State.RunningInstance.State.Round)
	const dutyFinishedEvent = "✔️successfully finished duty processing"
	logger.Info(dutyFinishedEvent,
		fields.PreConsensusTime(r.measurements.PreConsensusTime()),
		fields.ConsensusTime(r.measurements.ConsensusTime()),
		fields.ConsensusRounds(uint64(r.State.RunningInstance.State.Round)),
		fields.PostConsensusTime(r.measurements.PostConsensusTime()),
		fields.TotalConsensusTime(r.measurements.TotalConsensusTime()),
		fields.TotalDutyTime(r.measurements.TotalDutyTime()),
	)
	span.AddEvent(dutyFinishedEvent)

	return nil
}

// reconstructPostConsensusSig reconstructs the validator's signature over root from the post-consensus
// quorum (see reconstructQuorumSig).
func (r *ProposerRunner) reconstructPostConsensusSig(root [32]byte) (phase0.BLSSignature, error) {
	return r.reconstructQuorumSig(r.State.PostConsensusContainer, root, r.GetShare(), "post-consensus")
}

// processGloasPostConsensusQuorum handles the roots that just reached post-consensus quorum at a Gloas
// slot: the block root and, on the self-build path, the §6 blinded-envelope root, which reach quorum
// independently (SIP #94 §4/§6). The block's quorum submits the block and finishes the duty. The reveal
// waits for both the envelope root's quorum and this operator's block submit, in either order, since a
// beacon node ignores an envelope whose block it hasn't seen. A failed submit doesn't hold it back, as other
// operators submit the block too; ssv-spec does the same.
func (r *ProposerRunner) processGloasPostConsensusQuorum(ctx context.Context, logger *zap.Logger, span trace.Span, cd *spectypes.ProposerConsensusData, roots [][32]byte) error {
	if r.gloasDuty.decidedProposal == nil {
		proposalData, err := gloas.DecodeGloasProposalData(cd.DataSSZ)
		if err != nil {
			return r.loseGloasQuorum(fmt.Errorf("could not decode decided gloas proposal data: %w", err))
		}
		blockSigningRoot, envelopeSigningRoot, err := r.gloasPostConsensusSigningRoots(ctx, proposalData)
		if err != nil {
			return r.loseGloasQuorum(err)
		}
		// Recorded before the block's quorum can finish the duty, so awaitingEnvelope holds from then on.
		r.gloasDuty.decidedProposal = proposalData
		r.gloasDuty.blockSigningRoot, r.gloasDuty.envelopeSigningRoot = blockSigningRoot, envelopeSigningRoot
	}
	proposalData := r.gloasDuty.decidedProposal
	blockSigningRoot, envelopeSigningRoot := r.gloasDuty.blockSigningRoot, r.gloasDuty.envelopeSigningRoot

	var blockErr error
	if slices.Contains(roots, blockSigningRoot) {
		blockErr = r.submitGloasBlock(ctx, logger, span, cd, proposalData, blockSigningRoot)
	}
	if envelopeSigningRoot == [32]byte{} || !r.gloasDuty.blockSubmitAttempted || r.gloasDuty.envelopeHandled {
		return blockErr
	}
	// The envelope may have reached quorum in an earlier packet, before the block was submitted, so ask the
	// container.
	if hasQuorum, _ := r.State.PostConsensusContainer.HasQuorum(r.GetShare().ValidatorIndex, envelopeSigningRoot); !hasQuorum {
		return blockErr
	}
	if err := r.publishEnvelope(ctx, logger, cd, proposalData, envelopeSigningRoot); err != nil {
		return errors.Join(blockErr, err)
	}
	return blockErr
}

// loseGloasQuorum records a post-consensus quorum whose roots could not be resolved. Every packet carries the
// block root, so the first quorum includes the block's, and a quorum fires once: this operator can no longer
// submit the block, which fails the duty, nor publish the reveal, which waits for that submit, so the reveal
// data is released.
func (r *ProposerRunner) loseGloasQuorum(err error) error {
	r.markDutyFailed(err)
	r.releaseProducedEnvelope()
	return err
}

// gloasPostConsensusSigningRoots resolves the decided value's expected block and §6 envelope signing roots,
// so the roots that reached quorum can be told apart. The envelope root is zero when the value expects none
// (external bid).
func (r *ProposerRunner) gloasPostConsensusSigningRoots(ctx context.Context, proposalData *gloas.GloasProposalData) (block, envelope [32]byte, err error) {
	expected, err := gloasPostConsensusRoots(proposalData)
	if err != nil {
		return block, envelope, err
	}
	resolved, err := r.resolvePostConsensusSigningRoots(ctx, r, expected)
	if err != nil {
		return block, envelope, err
	}
	for _, e := range resolved {
		switch e.Domain {
		case spectypes.DomainProposer:
			block = e.SigningRoot
		case spectypes.DomainBeaconBuilder:
			envelope = e.SigningRoot
		}
	}
	return block, envelope, nil
}

// submitGloasBlock reconstructs the block signature from the quorum over signingRoot and publishes the
// decided Gloas (ePBS) block, finishing the duty. Every operator submits it — the ePBS block is bid-only so
// all hold it, keeping the pre-Gloas all-submit redundancy — and beacon nodes dedupe the repeats by root. A
// failure here fails the duty, except a recoverable reconstruct failure (see reconstructQuorumSig).
func (r *ProposerRunner) submitGloasBlock(ctx context.Context, logger *zap.Logger, span trace.Span, cd *spectypes.ProposerConsensusData, proposalData *gloas.GloasProposalData, signingRoot [32]byte) (err error) {
	defer func() {
		if err != nil && !isRecoverableReconstructError(err) {
			r.markDutyFailed(err)
		}
	}()

	sig, err := r.reconstructPostConsensusSig(signingRoot)
	if err != nil {
		if !isRecoverableReconstructError(err) {
			// The block's quorum won't fire again, so this operator never submits the block, and the reveal
			// waits for that submit.
			r.releaseProducedEnvelope()
		}
		return err
	}
	r.measurements.EndPostConsensus()
	recordPostConsensusDuration(ctx, r.measurements.PostConsensusTime(), spectypes.RoleProposer)
	r.doppelgangerHandler.ReportQuorum(r.GetShare().ValidatorIndex)
	r.gloasDuty.blockSubmitAttempted = true
	if r.gloasDuty.envelopeSigningRoot != [32]byte{} && r.matchProducedEnvelope(logger, proposalData) == envelopeMatchBuilder {
		r.watchEnvelopeReveal(ctx, logger, cd.Duty.Slot, r.NetworkConfig.SlotStartTime(cd.Duty.Slot+1))
	}

	const submittingBlockProposalEvent = "submitting block proposal"
	span.AddEvent(submittingBlockProposalEvent)
	logger.Info(submittingBlockProposalEvent)

	block := proposalData.Block
	logger.Debug("decided gloas block build source",
		fields.Slot(cd.Duty.Slot),
		zap.Bool("self_build", proposalData.SelfBuild()))

	start := time.Now()
	signedBlock := &gloas.SignedBeaconBlock{Message: block, Signature: sig}
	if err := r.GetBeaconNode().SubmitGloasBeaconBlock(ctx, signedBlock, r.decidedBuilderURL(block)); err != nil {
		recordFailedSubmission(ctx, spectypes.BNRoleProposer)
		const errMsg = "could not submit gloas beacon block"
		logger.Error(errMsg, fields.Slot(cd.Duty.Slot), zap.Error(err))
		return fmt.Errorf("%s: %w", errMsg, err)
	}
	recordProposalBuildSource(ctx, gloasBuildSource(proposalData))
	return r.finishSubmittedProposal(ctx, logger, span, start, nil)
}

// publishEnvelope reconstructs the §6 envelope signature from the quorum over signingRoot and publishes
// the reveal — but only on the builder operator, the one whose own produceBlockV4 response holds the
// decided block, so that its produced envelope is the one the decided value commits to. Every other
// operator reconstructs and publishes nothing (SIP #94 §6). Operators sharing a beacon node may get the same
// block from it: each is then a builder operator and publishes the identical reveal. The duty's outcome is
// the block's, already recorded; a failure here is logged and counted (recordEnvelopePublish, or
// watchEnvelopeReveal for a lost reconstruct) but does not re-conclude the duty.
func (r *ProposerRunner) publishEnvelope(ctx context.Context, logger *zap.Logger, cd *spectypes.ProposerConsensusData, proposalData *gloas.GloasProposalData, signingRoot [32]byte) error {
	sig, err := r.reconstructPostConsensusSig(signingRoot)
	if err != nil {
		if !isRecoverableReconstructError(err) {
			// No bad share to drop, so no later share can fix it: the reveal is lost, and the reveal watch
			// counts the miss when the slot ends.
			r.gloasDuty.envelopeHandled = true
			r.releaseProducedEnvelope()
		}
		return err
	}
	r.gloasDuty.envelopeHandled = true
	r.stopRevealWatch()

	switch r.matchProducedEnvelope(logger, proposalData) {
	case envelopeMatchBuilder:
		recordEnvelopeBuildMatch(ctx, true)
	case envelopeMatchFailed:
		return nil // warned when decided; neither a self nor an other build, so not counted as one
	default:
		recordEnvelopeBuildMatch(ctx, false)
		logger.Debug("envelope signature reconstructed; this operator did not build the envelope, not publishing", fields.Slot(cd.Duty.Slot))
		return nil
	}

	if r.gloasDuty.producedEnvelope == nil {
		// The cached match makes this operator the builder, so its reveal data can only be missing if something
		// released it too early: a bug, which should cost this reveal rather than the node.
		const errMsg = "reveal data released before the builder operator's envelope publish"
		recordEnvelopePublish(ctx, false)
		logger.Error(errMsg, fields.Slot(cd.Duty.Slot))
		return errors.New(errMsg)
	}

	// The quorum fires once, so this is the reveal data's last use either way. A refused envelope is retried until
	// the payload is due, as the PTC votes a later one absent. That can hold the message loop for seconds, which
	// is fine: it has nothing else left to do for this duty.
	retryUntil := r.NetworkConfig.PayloadDueCutoff(cd.Duty.Slot)
	submitErr := r.GetBeaconNode().SubmitExecutionPayloadEnvelope(ctx, r.gloasDuty.producedEnvelope.Signed(sig), retryUntil)
	r.releaseProducedEnvelope()
	if submitErr != nil {
		recordEnvelopePublish(ctx, false)
		const errMsg = "could not submit execution payload envelope"
		logger.Error(errMsg, fields.Slot(cd.Duty.Slot), zap.Error(submitErr))
		return fmt.Errorf("%s: %w", errMsg, submitErr)
	}
	recordEnvelopePublish(ctx, true)
	logger.Info("✅ published execution payload envelope", fields.Slot(cd.Duty.Slot))
	return nil
}

// watchEnvelopeReveal warns and counts a reveal miss if the envelope signature hasn't reconstructed by
// deadline, the end of the reveal window (see awaitingEnvelope): the self-built block then lands without its
// payload, unless another operator on the same beacon node revealed it. The signature may have reached no
// quorum (as when more than f operators sign remotely or are offline), failed to reconstruct for good, or
// still been waiting on the block submit. Only the builder operator, the one that would publish the reveal,
// starts it, just before submitting the block.
func (r *ProposerRunner) watchEnvelopeReveal(ctx context.Context, logger *zap.Logger, slot phase0.Slot, deadline time.Time) {
	r.gloasDuty.revealWatch = time.AfterFunc(time.Until(deadline), func() {
		if ctx.Err() != nil {
			return // shutting down
		}
		recordEnvelopeRevealMiss(ctx)
		logger.Warn("self-built payload not revealed before the slot ended", fields.Slot(slot))
	})
}

// stopRevealWatch stops the reveal watch, if running: the envelope signature has reconstructed.
func (r *ProposerRunner) stopRevealWatch() {
	if r.gloasDuty.revealWatch != nil {
		r.gloasDuty.revealWatch.Stop()
	}
}

// envelopeMatch is the outcome of matching this operator's produced envelope to the decided value.
type envelopeMatch uint8

const (
	envelopeMatchPending envelopeMatch = iota // not evaluated yet
	envelopeMatchBuilder                      // the produced envelope is the decided one: this operator publishes the reveal
	envelopeMatchOther                        // another operator's block or an external bid decided, or nothing was produced
	envelopeMatchFailed                       // the match could not be established; nothing is published
)

// matchProducedEnvelope establishes, once per duty, whether this operator's produced envelope is the one
// the decided value commits to — which makes it the builder operator, holding the payload to reveal —
// and releases the reveal data when it is not, or cannot be shown to be. Evaluated when the value is
// decided; publishEnvelope reads the cached outcome.
func (r *ProposerRunner) matchProducedEnvelope(logger *zap.Logger, proposalData *gloas.GloasProposalData) envelopeMatch {
	if r.gloasDuty.envelopeMatch != envelopeMatchPending {
		return r.gloasDuty.envelopeMatch
	}
	built, err := r.builtDecidedEnvelope(proposalData)
	switch {
	case err != nil:
		logger.Warn("could not match the produced envelope to the decided value, not publishing it", zap.Error(err))
		r.gloasDuty.envelopeMatch = envelopeMatchFailed
	case built:
		r.gloasDuty.envelopeMatch = envelopeMatchBuilder
	default:
		r.gloasDuty.envelopeMatch = envelopeMatchOther
		r.warnOwnBlockWithoutReveal(logger, proposalData)
	}
	if r.gloasDuty.envelopeMatch != envelopeMatchBuilder {
		r.releaseProducedEnvelope()
	}
	return r.gloasDuty.envelopeMatch
}

// warnOwnBlockWithoutReveal warns when the decided block is this operator's own self-built produce but its
// produced envelope doesn't match the decided value (another envelope field, or a payload root it didn't
// produce). No operator publishes the reveal then, and this is the only operator that can tell.
func (r *ProposerRunner) warnOwnBlockWithoutReveal(logger *zap.Logger, proposalData *gloas.GloasProposalData) {
	if r.gloasDuty.producedEnvelope == nil {
		return
	}
	root, err := proposalData.Block.HashTreeRoot()
	if err != nil || root != r.gloasDuty.producedRoot {
		return
	}
	payloadRoot, err := r.gloasDuty.producedEnvelope.Envelope.Payload.HashTreeRoot()
	logger.Warn("own block decided but the produced envelope doesn't match the decided value, not publishing",
		fields.Slot(proposalData.Block.Slot),
		zap.Bool("payload_root_matches", err == nil && phase0.Root(payloadRoot) == proposalData.PayloadRoot))
}

// releaseProducedEnvelope drops the reveal data — the payload, blobs and proofs behind a self-build
// produce — once this operator can no longer publish it: the decided value is not its own, the reveal has
// been attempted, or the duty failed with no reveal to follow. A duty that never concludes keeps it until
// the next proposal resets the runner.
func (r *ProposerRunner) releaseProducedEnvelope() {
	r.gloasDuty.producedEnvelope = nil
}

// builtDecidedEnvelope reports whether this operator's own produced envelope is the one the decided value
// commits to — its blinded form hashes to the envelope derived from the decided value — which makes this
// operator the builder operator, holding the payload behind the reconstructed signature.
func (r *ProposerRunner) builtDecidedEnvelope(proposalData *gloas.GloasProposalData) (bool, error) {
	if r.gloasDuty.producedEnvelope == nil {
		return false, nil
	}
	derived, err := proposalData.DeriveBlindedEnvelope()
	if err != nil {
		return false, fmt.Errorf("could not derive blinded envelope: %w", err)
	}
	derivedRoot, err := derived.HashTreeRoot()
	if err != nil {
		return false, fmt.Errorf("hash tree root of derived blinded envelope: %w", err)
	}
	produced, err := gloas.Blinded(r.gloasDuty.producedEnvelope.Envelope)
	if err != nil {
		return false, fmt.Errorf("blind produced execution payload envelope: %w", err)
	}
	producedRoot, err := produced.HashTreeRoot()
	if err != nil {
		return false, fmt.Errorf("hash tree root of produced blinded envelope: %w", err)
	}
	return producedRoot == derivedRoot, nil
}

// awaitingEnvelope reports whether the block reached quorum — so the duty is finished — while the decided
// value's §6 envelope root has not: the window in which the proposer keeps accepting post-consensus
// packets, so an envelope quorum completing after the block's still publishes the reveal (SIP #94 §4).
// The window closes with the duty's slot, a reveal after it being useless. False pre-Gloas, on an external
// bid (no envelope root), and once the envelope reconstructs.
func (r *ProposerRunner) awaitingEnvelope() bool {
	if !r.hasDutySucceeded() || r.gloasDuty.envelopeSigningRoot == [32]byte{} {
		return false
	}
	slot, err := r.currentDutySlot()
	if err != nil || r.NetworkConfig.EstimatedCurrentSlot() > slot {
		return false
	}
	hasQuorum, _ := r.State.PostConsensusContainer.HasQuorum(r.GetShare().ValidatorIndex, r.gloasDuty.envelopeSigningRoot)
	return !hasQuorum
}

// RunningDutySlot is runningDutySlot, and 0 on a nil runner.
func (r *ProposerRunner) RunningDutySlot() phase0.Slot {
	if r == nil {
		return 0
	}
	return r.runningDutySlot()
}

// AwaitingPostConsensus implements PostConsensusAwaiter: the finished duty's slot while awaitingEnvelope
// holds, so the queue consumer keeps delivering that slot's post-consensus packets.
func (r *ProposerRunner) AwaitingPostConsensus() (phase0.Slot, bool) {
	if !r.awaitingEnvelope() {
		return 0, false
	}
	slot, err := r.currentDutySlot()
	return slot, err == nil
}

// decidedBuilderURL returns the Eth-Builder-Url to echo on publish: this operator's own produce
// Eth-Builder-Url, but only when the decided block is the one this operator produced (owner-match). A
// follower publishing another operator's decided block echoes nothing — its beacon node did not solicit
// that bid and holds no forwarding target for it.
func (r *ProposerRunner) decidedBuilderURL(block *gloas.BeaconBlock) string {
	if r.gloasDuty.builderURL == "" {
		return ""
	}
	root, err := block.HashTreeRoot()
	if err != nil || root != r.gloasDuty.producedRoot {
		return ""
	}
	return r.gloasDuty.builderURL
}

// gloasBuildSource classifies a decided Gloas value for the build-source metric.
func gloasBuildSource(proposalData *gloas.GloasProposalData) proposalBuildSource {
	if proposalData.SelfBuild() {
		return buildSourceLocal
	}
	return buildSourceBuilder
}

func (r *ProposerRunner) expectedPreConsensusRootsAndDomain() ([]spectypes.HashRoot, phase0.DomainType, error) {
	currentDutySlot, err := r.currentDutySlot()
	if err != nil {
		return nil, phase0.DomainType{}, fmt.Errorf("current duty slot: %w", err)
	}
	epoch := r.NetworkConfig.EstimatedEpochAtSlot(currentDutySlot)
	return []spectypes.HashRoot{spectypes.SSZUint64(epoch)}, spectypes.DomainRandao, nil
}

// expectedPostConsensusRootsAndDomains an INTERNAL function, returns the expected post-consensus roots to
// sign, each with its domain: the block root under DomainProposer and, at a Gloas self-build slot, the §6
// blinded-envelope root under DomainBeaconBuilder — optional, since a peer may sign the block alone (SIP
// #94 §4/§6).
func (r *ProposerRunner) expectedPostConsensusRootsAndDomains(context.Context) ([]PostConsensusRoot, error) {
	validatorConsensusData := &spectypes.ProposerConsensusData{}
	err := validatorConsensusData.Decode(r.State.DecidedValue)
	if err != nil {
		return nil, fmt.Errorf("could not decode consensus data: %w", err)
	}

	if r.NetworkConfig.IsGloasAtSlot(validatorConsensusData.Duty.Slot) {
		proposalData, err := gloas.DecodeGloasProposalData(validatorConsensusData.DataSSZ)
		if err != nil {
			return nil, fmt.Errorf("could not decode gloas proposal data: %w", err)
		}
		return gloasPostConsensusRoots(proposalData)
	}

	_, root, err := ssvtypes.PreGloasBlockData(validatorConsensusData)
	if err != nil {
		return nil, fmt.Errorf("could not get block data: %w", err)
	}
	return singleDomainPostConsensusRoots(spectypes.DomainProposer, root), nil
}

// gloasPostConsensusRoots is a decided Gloas value's expected post-consensus roots: the block under
// DomainProposer, required, and on a self-build value the derived §6 envelope under DomainBeaconBuilder,
// optional (SIP #94 §4).
func gloasPostConsensusRoots(proposalData *gloas.GloasProposalData) ([]PostConsensusRoot, error) {
	roots := []PostConsensusRoot{{Root: proposalData.Block, Domain: spectypes.DomainProposer}}
	if proposalData.SelfBuild() {
		envelope, err := proposalData.DeriveBlindedEnvelope()
		if err != nil {
			return nil, fmt.Errorf("could not derive blinded envelope: %w", err)
		}
		roots = append(roots, PostConsensusRoot{Root: envelope, Domain: phase0.DomainType(spectypes.DomainBeaconBuilder), Optional: true})
	}
	return roots, nil
}

// executeDuty steps:
// 1) sign a partial randao sig and wait for 2f+1 partial sigs from peers
// 2) reconstruct randao and send GetBeaconBlock to BN
// 3) start consensus on duty + block data
// 4) Once consensus decides, sign partial block and broadcast
// 5) collect 2f+1 partial sigs, reconstruct and broadcast valid block sig to the BN
func (r *ProposerRunner) executeDuty(ctx context.Context, logger *zap.Logger, duty spectypes.Duty) error {
	// Drop the previous duty's state first, even if this duty can't sign: a stale owner-match must not echo an
	// old Eth-Builder-Url, a stale envelope root must not hold the new duty open (awaitingEnvelope), and the
	// old reveal data shouldn't wait for the next duty that signs.
	r.cachedFullBlock = nil
	r.cachedBlindedBlockSSZ = nil
	r.gloasDuty = gloasDutyState{}

	// Reuse the existing span instead of generating new one to keep tracing-data lightweight.
	span := trace.SpanFromContext(ctx)

	r.measurements.StartDutyFlow()

	proposerDuty, err := validatorDutyFromDuty(duty)
	if err != nil {
		return err
	}
	if !r.doppelgangerHandler.CanSign(proposerDuty.ValidatorIndex) {
		logger.Warn("Signing not permitted due to Doppelganger protection", fields.ValidatorIndex(proposerDuty.ValidatorIndex))
		return nil
	}

	// sign partial randao
	span.AddEvent("signing beacon object")
	epoch := r.NetworkConfig.EstimatedEpochAtSlot(duty.DutySlot())
	msg, err := signBeaconObject(
		ctx,
		r,
		r.NetworkConfig,
		proposerDuty,
		spectypes.SSZUint64(epoch),
		proposerDuty.DutySlot(),
		spectypes.DomainRandao,
	)
	if err != nil {
		return fmt.Errorf("could not sign randao: %w", err)
	}

	msgs := &spectypes.PartialSignatureMessages{
		Type:     spectypes.RandaoPartialSig,
		Slot:     proposerDuty.DutySlot(),
		Messages: []*spectypes.PartialSignatureMessage{msg},
	}

	logger.Debug("signing and broadcasting randao partial sig", fields.Slot(proposerDuty.DutySlot()))

	r.measurements.StartPreConsensus()
	if err := r.signAndBroadcastPartialSigMsgs(ctx, r.network, r.operatorSigner, r.GetShare().ValidatorPubKey, msgs); err != nil {
		return fmt.Errorf("could not sign/broadcast randao partial sig: %w", err)
	}

	return nil
}

// proposerDelayForSlot returns the fork-appropriate proposer delay: proposerDelayEPBS from the Gloas
// fork on, proposerDelay before it. They are separate knobs because ePBS retimes the proposal deadline
// (slot quarters), so their safe ranges differ.
func (r *ProposerRunner) proposerDelayForSlot(slot phase0.Slot) time.Duration {
	if r.NetworkConfig.IsGloasAtSlot(slot) {
		return r.proposerDelayEPBS
	}
	return r.proposerDelay
}

func (r *ProposerRunner) remainingProposerDelay(slot phase0.Slot, now time.Time) time.Duration {
	slotTime := r.NetworkConfig.SlotStartTime(slot)
	proposeTime := slotTime.Add(r.proposerDelayForSlot(slot))
	if wait := proposeTime.Sub(now); wait > 0 {
		return wait
	}
	return 0
}

func (r *ProposerRunner) GetNetwork() protocolp2p.Network {
	return r.network
}

func (r *ProposerRunner) GetBeaconNode() beacon.BeaconNode {
	return r.beacon
}

func (r *ProposerRunner) GetSigner() ekm.BeaconSigner {
	return r.signer
}

func (r *ProposerRunner) GetOperatorSigner() ssvtypes.OperatorSigner {
	return r.operatorSigner
}

func (r *ProposerRunner) MarshalJSON() ([]byte, error) {
	return marshalRunnerStateJSON(r.BaseRunner)
}

func (r *ProposerRunner) UnmarshalJSON(data []byte) error {
	br, err := unmarshalRunnerStateJSON(data)
	if err != nil {
		return err
	}
	r.BaseRunner = br
	r.ValCheck = nil
	return nil
}

// Encode returns the encoded struct in bytes or error
func (r *ProposerRunner) Encode() ([]byte, error) {
	return json.Marshal(r)
}

// Decode returns error if decoding failed
func (r *ProposerRunner) Decode(data []byte) error {
	return json.Unmarshal(data, r)
}

// GetRoot returns the root used for signing and verification
func (r *ProposerRunner) GetRoot() ([32]byte, error) {
	marshaledRoot, err := r.Encode()
	if err != nil {
		return [32]byte{}, fmt.Errorf("could not encode ProposerRunner: %w", err)
	}
	ret := sha256.Sum256(marshaledRoot)
	return ret, nil
}

type executionInfo struct {
	BlockHash   phase0.Hash32
	ParentHash  phase0.Hash32
	BlockNumber uint64
}

// extractExecutionInfo extracts execution-layer info (hashes and block number) from a VersionedProposal.
// It handles both regular and blinded blocks across all supported versions.
func extractExecutionInfo(vBlk *api.VersionedProposal) (executionInfo, error) {
	if vBlk == nil {
		return executionInfo{}, fmt.Errorf("block is nil")
	}

	switch vBlk.Version {
	case spec.DataVersionCapella:
		if vBlk.Blinded {
			if vBlk.CapellaBlinded == nil || vBlk.CapellaBlinded.Body == nil ||
				vBlk.CapellaBlinded.Body.ExecutionPayloadHeader == nil {
				return executionInfo{}, fmt.Errorf("capella blinded block data missing")
			}
			h := vBlk.CapellaBlinded.Body.ExecutionPayloadHeader
			return executionInfo{BlockHash: h.BlockHash, ParentHash: h.ParentHash, BlockNumber: h.BlockNumber}, nil
		}
		if vBlk.Capella == nil || vBlk.Capella.Body == nil ||
			vBlk.Capella.Body.ExecutionPayload == nil {
			return executionInfo{}, fmt.Errorf("capella block data missing")
		}
		p := vBlk.Capella.Body.ExecutionPayload
		return executionInfo{BlockHash: p.BlockHash, ParentHash: p.ParentHash, BlockNumber: p.BlockNumber}, nil

	case spec.DataVersionDeneb:
		if vBlk.Blinded {
			if vBlk.DenebBlinded == nil || vBlk.DenebBlinded.Body == nil ||
				vBlk.DenebBlinded.Body.ExecutionPayloadHeader == nil {
				return executionInfo{}, fmt.Errorf("deneb blinded block data missing")
			}
			h := vBlk.DenebBlinded.Body.ExecutionPayloadHeader
			return executionInfo{BlockHash: h.BlockHash, ParentHash: h.ParentHash, BlockNumber: h.BlockNumber}, nil
		}
		if vBlk.Deneb == nil || vBlk.Deneb.Block == nil || vBlk.Deneb.Block.Body == nil ||
			vBlk.Deneb.Block.Body.ExecutionPayload == nil {
			return executionInfo{}, fmt.Errorf("deneb block data missing")
		}
		p := vBlk.Deneb.Block.Body.ExecutionPayload
		return executionInfo{BlockHash: p.BlockHash, ParentHash: p.ParentHash, BlockNumber: p.BlockNumber}, nil

	case spec.DataVersionElectra:
		if vBlk.Blinded {
			if vBlk.ElectraBlinded == nil || vBlk.ElectraBlinded.Body == nil ||
				vBlk.ElectraBlinded.Body.ExecutionPayloadHeader == nil {
				return executionInfo{}, fmt.Errorf("electra blinded block data missing")
			}
			h := vBlk.ElectraBlinded.Body.ExecutionPayloadHeader
			return executionInfo{BlockHash: h.BlockHash, ParentHash: h.ParentHash, BlockNumber: h.BlockNumber}, nil
		}
		if vBlk.Electra == nil || vBlk.Electra.Block == nil || vBlk.Electra.Block.Body == nil ||
			vBlk.Electra.Block.Body.ExecutionPayload == nil {
			return executionInfo{}, fmt.Errorf("electra block data missing")
		}
		p := vBlk.Electra.Block.Body.ExecutionPayload
		return executionInfo{BlockHash: p.BlockHash, ParentHash: p.ParentHash, BlockNumber: p.BlockNumber}, nil

	case spec.DataVersionFulu:
		if vBlk.Blinded {
			if vBlk.FuluBlinded == nil || vBlk.FuluBlinded.Body == nil ||
				vBlk.FuluBlinded.Body.ExecutionPayloadHeader == nil {
				return executionInfo{}, fmt.Errorf("fulu blinded block data missing")
			}
			h := vBlk.FuluBlinded.Body.ExecutionPayloadHeader
			return executionInfo{BlockHash: h.BlockHash, ParentHash: h.ParentHash, BlockNumber: h.BlockNumber}, nil
		}
		if vBlk.Fulu == nil || vBlk.Fulu.Block == nil || vBlk.Fulu.Block.Body == nil ||
			vBlk.Fulu.Block.Body.ExecutionPayload == nil {
			return executionInfo{}, fmt.Errorf("fulu block data missing")
		}
		p := vBlk.Fulu.Block.Body.ExecutionPayload
		return executionInfo{BlockHash: p.BlockHash, ParentHash: p.ParentHash, BlockNumber: p.BlockNumber}, nil

	default:
		return executionInfo{}, fmt.Errorf("unsupported block version %d", vBlk.Version)
	}
}

// blockRootField logs vBlk's root under key (a blinded block shares its full block's root), or the error
// computing it.
func blockRootField(key string, vBlk *api.VersionedProposal) zap.Field {
	root, err := vBlk.Root()
	if err != nil {
		return zap.NamedError(key+"_err", err)
	}
	return zap.String(key, hex.EncodeToString(root[:]))
}

func proposalCommonFields(vBlk *api.VersionedProposal) ([]zap.Field, []attribute.KeyValue) {
	if vBlk == nil {
		err := fmt.Errorf("proposal is nil")
		return []zap.Field{zap.NamedError("proposal_err", err)}, []attribute.KeyValue{observability.BeaconBlockIsBlindedAttribute(false)}
	}

	logFields := []zap.Field{
		zap.String("version", vBlk.Version.String()),
		zap.Bool("blinded", vBlk.Blinded),
	}
	traceAttrs := []attribute.KeyValue{
		observability.BeaconBlockIsBlindedAttribute(vBlk.Blinded),
	}

	blockRoot, err := vBlk.Root()
	if err != nil {
		logFields = append(logFields, zap.NamedError("blockRoot_err", err))
	} else {
		logFields = append(logFields, fields.BlockRoot(blockRoot))
		traceAttrs = append(traceAttrs, observability.BeaconBlockRootAttribute(blockRoot))
	}

	parentRoot, err := vBlk.ParentRoot()
	if err != nil {
		logFields = append(logFields, zap.NamedError("parentRoot_err", err))
	} else {
		logFields = append(logFields, zap.String("parent_root", hex.EncodeToString(parentRoot[:])))
		traceAttrs = append(traceAttrs, observability.BeaconBlockParentRootAttribute(parentRoot))
	}

	execInfo, err := extractExecutionInfo(vBlk)
	if err != nil {
		logFields = append(logFields, zap.NamedError("execution_err", err))
	} else {
		logFields = append(
			logFields,
			fields.BlockHash(execInfo.BlockHash),
			zap.String("execution_parent_hash", hex.EncodeToString(execInfo.ParentHash[:])),
			zap.Uint64("execution_block_number", execInfo.BlockNumber),
		)
		traceAttrs = append(traceAttrs, observability.BeaconBlockHashAttribute(execInfo.BlockHash))
	}

	return logFields, traceAttrs
}
