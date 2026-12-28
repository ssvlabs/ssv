package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/attestantio/go-eth2-client/spec/deneb"
	"github.com/attestantio/go-eth2-client/spec/electra"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/herumi/bls-eth-go-binary/bls"
	specqbft "github.com/ssvlabs/ssv-spec/qbft"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	spectestingutils "github.com/ssvlabs/ssv-spec/types/testingutils"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/protocol/v2/blockchain/beacon"
	"github.com/ssvlabs/ssv/protocol/v2/qbft/roundtimer"
	"github.com/ssvlabs/ssv/protocol/v2/ssv"
	protocoltesting "github.com/ssvlabs/ssv/protocol/v2/testing"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
	"github.com/ssvlabs/ssv/protocol/v2/types/ssvtestingutils"
	"github.com/ssvlabs/ssv/ssvsigner/ekm"
)

// These tests run the §6 envelope flow (SIP #94) across a whole 4-operator cluster in which operators may each
// have their own beacon node, as in production. Each beacon node then produces a different self-build block,
// so only the operator whose block is decided (the builder operator) holds the payload and may publish the
// envelope; every other operator still signs the decided envelope root and contributes its share. The
// runners sign their own partials and exchange them; nothing is recombined by hand (ssvlabs/ssv#3084).

const clusterSlot = phase0.Slot(8)

// clusterDoppelganger lets every operator sign.
type clusterDoppelganger struct{}

func (clusterDoppelganger) CanSign(phase0.ValidatorIndex) bool { return true }
func (clusterDoppelganger) ReportQuorum(phase0.ValidatorIndex) {}

// clusterBeacon is one beacon node of the cluster: it answers the Gloas produce with its own block and
// envelope, and records what is submitted to it. A beacon node may be shared by several operators.
type clusterBeacon struct {
	beacon.BeaconNode

	block    *gloas.BeaconBlock
	envelope *gloas.ProducedEnvelope // nil: the produce is an external bid

	mu          sync.Mutex
	blocks      []*gloas.SignedBeaconBlock
	envelopes   []*gloas.SignedExecutionPayloadEnvelopeContents // accepted ones only
	refusals    []time.Time                                     // when it refused an envelope
	blockErr    error
	blockDelay  time.Duration // how long the block's import takes, on the bubble's clock
	importedAt  time.Time     // when that import ends
	envelopeErr error
}

func (b *clusterBeacon) GetGloasBeaconBlock(_ context.Context, _ phase0.Slot, _, _ []byte, _ *gloas.ProduceBuilderConfig) (*gloas.ProducedBlock, error) {
	return &gloas.ProducedBlock{Block: b.block, Envelope: b.envelope}, nil
}

// SubmitGloasBeaconBlock imports the block on the first submit, and returns once that is done. A repeat returns
// at once, even during the import, as on Prysm (ssvlabs/ssv#3264).
func (b *clusterBeacon) SubmitGloasBeaconBlock(_ context.Context, block *gloas.SignedBeaconBlock, _ string) error {
	b.mu.Lock()
	b.blocks = append(b.blocks, block)
	first := len(b.blocks) == 1
	if first {
		b.importedAt = time.Now().Add(b.blockDelay)
	}
	b.mu.Unlock()
	if first {
		time.Sleep(b.blockDelay)
	}
	return b.blockErr
}

// SubmitExecutionPayloadEnvelope refuses the envelope while its block is being imported, or if envelopeErr is
// set.
func (b *clusterBeacon) SubmitExecutionPayloadEnvelope(_ context.Context, contents *gloas.SignedExecutionPayloadEnvelopeContents) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	err := b.envelopeErr
	if time.Now().Before(b.importedAt) {
		err = errors.New("envelope beacon block root is unknown")
	}
	if err != nil {
		b.refusals = append(b.refusals, time.Now())
		return err
	}
	b.envelopes = append(b.envelopes, contents)
	return nil
}

// newClusterBeacon is a beacon node whose self-build produce differs from every other seed's: the block's
// graffiti and the payload's block number both carry seed, so block roots and envelope roots differ.
func newClusterBeacon(t *testing.T, seed byte) *clusterBeacon {
	t.Helper()
	block := gloas.TestingBeaconBlock(clusterSlot)
	block.Body.Graffiti[0] = seed
	blockRoot, err := block.HashTreeRoot()
	require.NoError(t, err)
	return &clusterBeacon{
		BeaconNode: protocoltesting.NewTestingBeaconNodeWrapped(),
		block:      block,
		envelope: &gloas.ProducedEnvelope{
			Envelope: &gloas.ExecutionPayloadEnvelope{
				Payload:               &gloas.ExecutionPayload{BlockNumber: 100 + uint64(seed)},
				ExecutionRequests:     &gloas.ExecutionRequests{},
				BuilderIndex:          gloas.BuilderIndexSelfBuild,
				BeaconBlockRoot:       blockRoot,
				ParentBeaconBlockRoot: block.ParentRoot,
			},
			KZGProofs: []deneb.KZGProof{{seed}},
			Blobs:     []deneb.Blob{{seed}},
		},
	}
}

// newClusterExternalBidBeacon is a beacon node whose produce is an external builder's bid: no envelope. The bid
// pays the zero address, the fee recipient newProposerCluster's value check expects.
func newClusterExternalBidBeacon(seed byte) *clusterBeacon {
	block := gloas.TestingBeaconBlock(clusterSlot)
	block.Body.Graffiti[0] = seed
	block.Body.SignedExecutionPayloadBid.Message.BuilderIndex = 5
	return &clusterBeacon{BeaconNode: protocoltesting.NewTestingBeaconNodeWrapped(), block: block}
}

// clusterRemoteSigner signs as an operator on a remote signer does: it refuses the envelope, as
// RemoteKeyManager does, and signs everything else.
type clusterRemoteSigner struct{ ekm.BeaconSigner }

func (s clusterRemoteSigner) SignBeaconObject(ctx context.Context, obj spectypes.HashRoot, domain phase0.Domain, pk phase0.BLSPubKey, slot phase0.Slot, domainType phase0.DomainType) (spectypes.Signature, phase0.Root, error) {
	if domainType == phase0.DomainType(spectypes.DomainBeaconBuilder) {
		return nil, phase0.Root{}, ekm.ErrEnvelopeSigningUnsupported
	}
	return s.BeaconSigner.SignBeaconObject(ctx, obj, domain, pk, slot, domainType)
}

// clusterOperator is one operator: its runner, its own network (to read what it broadcast) and its logs.
type clusterOperator struct {
	id      spectypes.OperatorID
	runner  *ProposerRunner
	network *protocoltesting.TestingNetwork
	beacon  *clusterBeacon
	logs    *observer.ObservedLogs
	logger  *zap.Logger
	remote  bool // signs on a remote signer, which refuses the envelope

	// produced is the value this operator's own produce returned, before consensus.
	produced *gloas.GloasProposalData
	// deliveries are the post-consensus packets delivered to this operator, in order.
	deliveries []clusterDelivery
}

// clusterDelivery is one post-consensus packet's outcome on its receiver.
type clusterDelivery struct {
	err error
	// doneBefore: before this packet, the receiver's duty had succeeded and no envelope was left to wait for.
	doneBefore bool
}

type proposerCluster struct {
	cfg       *networkconfig.Network
	keySet    *spectestingutils.TestKeySet
	operators []*clusterOperator // index i is operator i+1
}

// clusterGloasConfig schedules Gloas from genesis and puts the clock inside clusterSlot, so the duty runs on
// the Gloas path with its awaiting-envelope window open. Every test runs in a synctest bubble, whose clock
// moves only when every goroutine in it is blocked, so the window cannot close while packets are delivered;
// requireLogsAfterSlot then moves it past the slot's end.
func clusterGloasConfig() *networkconfig.Network {
	cfg := networkconfig.TestNetworkWithGloas(0)
	cfg.GenesisTime = time.Now().Add(-time.Duration(clusterSlot)*cfg.SlotDuration - time.Second)
	return cfg
}

// newProposerCluster builds one proposer runner per operator of the 4-operator test committee, operator i
// using beacons[i-1]. Each runner signs with its own share and its own operator key; the remote operators
// sign on a remote signer.
func newProposerCluster(t *testing.T, beacons []*clusterBeacon, remote ...spectypes.OperatorID) *proposerCluster {
	t.Helper()
	keySet := spectestingutils.Testing4SharesSet()
	require.Len(t, beacons, len(keySet.Shares))
	cfg := clusterGloasConfig()

	cluster := &proposerCluster{cfg: cfg, keySet: keySet}
	for i, bn := range beacons {
		opID := spectypes.OperatorID(i + 1)
		core, logs := observer.New(zapcore.DebugLevel)
		logger := zap.New(core)

		share := spectestingutils.TestingShare(keySet, spectestingutils.TestingValidatorIndex)
		share.SharePubKey = keySet.Shares[opID].GetPublicKey().Serialize()
		member := spectestingutils.TestingCommitteeMember(keySet)
		member.OperatorID = opID

		network := protocoltesting.NewTestingNetwork(opID, keySet.OperatorKeys[opID])
		identifier := ssvtestingutils.NewMsgID(spectypes.JatoTestnet, spectestingutils.TestingValidatorPubKey[:], spectypes.RoleProposer)
		qbftConfig := protocoltesting.TestingConfig(logger, keySet)
		qbftConfig.ProposerF = func(*specqbft.State, specqbft.Round) spectypes.OperatorID { return 1 }
		qbftConfig.Network = network
		km := ekm.NewTestingKeyManagerAdapter(spectestingutils.NewTestingKeyManager())
		controller := protocoltesting.NewTestingQBFTController(keySet, identifier[:], member, qbftConfig, false)
		controller.OperatorSigner = spectestingutils.NewOperatorSigner(keySet, opID) // the helper signs as operator 1
		isRemote := slices.Contains(remote, opID)
		var signer ekm.BeaconSigner = km
		if isRemote {
			signer = clusterRemoteSigner{km}
		}

		runnerIface, err := NewProposerRunner(ProposerRunnerOptions{
			BaseRunnerOptions: BaseRunnerOptions{
				NetworkConfig:  cfg,
				Share:          map[phase0.ValidatorIndex]*spectypes.Share{share.ValidatorIndex: share},
				Beacon:         bn,
				Network:        network,
				Signer:         signer,
				OperatorSigner: spectestingutils.NewOperatorSigner(keySet, opID),
			},
			QBFTController:      controller,
			DoppelgangerHandler: clusterDoppelganger{},
			ValCheck: ssv.NewProposerChecker(km, cfg.Beacon, spectypes.ValidatorPK(spectestingutils.TestingValidatorPubKey),
				spectestingutils.TestingValidatorIndex, phase0.BLSPubKey(share.SharePubKey), nil, fixedFeeRecipientProvider{}),
			Graffiti: []byte("graffiti"),
		})
		require.NoError(t, err)
		r := runnerIface.(*ProposerRunner)
		r.SetQBFTRoundTimerF(func(context.Context, *zap.Logger, phase0.Slot) ssv.QBFTRoundTimer {
			return roundtimer.NewTestingTimer()
		})
		cluster.operators = append(cluster.operators, &clusterOperator{id: opID, runner: r, network: network, beacon: bn, logs: logs, logger: logger, remote: isRemote})
	}
	return cluster
}

// op is operator id's entry (1-based).
func (c *proposerCluster) op(id spectypes.OperatorID) *clusterOperator { return c.operators[id-1] }

// startAndProduce starts the duty on every operator and has each fetch its own block from its own beacon
// node, as it does once its RANDAO reconstructs.
func (c *proposerCluster) startAndProduce(t *testing.T) {
	t.Helper()
	duty := clusterDuty()
	for _, o := range c.operators {
		require.NoError(t, o.runner.StartNewDuty(t.Context(), o.logger, duty, c.keySet.Threshold))
		input, err := o.runner.gloasProposalInput(t.Context(), o.logger, duty, []byte("randao"), nil)
		require.NoError(t, err)
		o.produced, err = gloas.DecodeGloasProposalData(input.DataSSZ)
		require.NoError(t, err)
	}
}

// decide has every operator decide the block builder produced and returns that value. See decideValue.
func (c *proposerCluster) decide(t *testing.T, builder spectypes.OperatorID) *gloas.GloasProposalData {
	t.Helper()
	value := c.op(builder).produced
	c.decideValue(t, value)
	return value
}

// decideValue has every operator decide value. Each operator starts its QBFT instance with its own produced
// value, through its runner's value check, as it does in production; the same deciding messages then
// decide value on every operator. Which round and leader decide it is injected, not run: the proposal comes
// from operator 1 in round 1. Each runner then signs its post-consensus packet and broadcasts it. A remote
// operator can't sign the envelope of a self-built block: it broadcasts the block entry alone and reports the
// refusal, which is the only error allowed here.
func (c *proposerCluster) decideValue(t *testing.T, value *gloas.GloasProposalData) {
	t.Helper()
	decided := clusterConsensusData(t, value)
	for _, o := range c.operators {
		o.runner.measurements.StartConsensus()
		own := clusterConsensusData(t, o.produced)
		require.NoError(t, o.runner.decide(t.Context(), o.logger, clusterSlot, own, o.runner.ValCheck))
		msgs := spectestingutils.SSVDecidingMsgsForHeight(decided, o.runner.QBFTController.GetIdentifier(), specqbft.Height(clusterSlot), c.keySet)
		var errs []error
		for _, msg := range msgs {
			if err := o.runner.ProcessConsensus(t.Context(), o.logger, msg); err != nil {
				errs = append(errs, err)
			}
		}
		if !o.remote || !value.SelfBuild() {
			require.Empty(t, errs, "operator %d", o.id)
			continue
		}
		require.Len(t, errs, 1, "operator %d", o.id)
		require.ErrorIs(t, errs[0], ekm.ErrEnvelopeSigningUnsupported, "operator %d", o.id)
	}
}

func clusterConsensusData(t *testing.T, value *gloas.GloasProposalData) *spectypes.ProposerConsensusData {
	t.Helper()
	dataSSZ, err := value.Encode()
	require.NoError(t, err)
	return &spectypes.ProposerConsensusData{Duty: *clusterDuty(), Version: networkconfig.DataVersionGloas, DataSSZ: dataSSZ}
}

// postConsensusPacket is the post-consensus packet operator o broadcast.
func (o *clusterOperator) postConsensusPacket(t *testing.T) *spectypes.PartialSignatureMessages {
	t.Helper()
	var packet *spectypes.PartialSignatureMessages
	for _, msg := range o.network.BroadcastedMsgs {
		if msg.SSVMessage == nil || msg.SSVMessage.MsgType != spectypes.SSVPartialSignatureMsgType {
			continue
		}
		decoded := &spectypes.PartialSignatureMessages{}
		require.NoError(t, decoded.Decode(msg.SSVMessage.Data))
		if decoded.Type == spectypes.PostConsensusPartialSig {
			require.Nil(t, packet, "operator %d broadcast more than one post-consensus packet", o.id)
			packet = decoded
		}
	}
	require.NotNil(t, packet, "operator %d broadcast no post-consensus packet", o.id)
	return packet
}

// deliver hands receiver the post-consensus packets of the senders, in order, as its message queue would.
func (c *proposerCluster) deliver(t *testing.T, receiver spectypes.OperatorID, senders ...spectypes.OperatorID) {
	t.Helper()
	to := c.op(receiver)
	for _, s := range senders {
		to.process(t, c.op(s).postConsensusPacket(t))
	}
}

// process delivers one packet to o and records its outcome.
func (o *clusterOperator) process(t *testing.T, packet *spectypes.PartialSignatureMessages) {
	t.Helper()
	doneBefore := o.runner.State.Succeeded && !o.runner.awaitingEnvelope()
	err := o.runner.ProcessPostConsensus(t.Context(), o.logger, packet)
	o.deliveries = append(o.deliveries, clusterDelivery{err: err, doneBefore: doneBefore})
}

// deliverAll hands every operator every packet, its own included, starting from its own.
func (c *proposerCluster) deliverAll(t *testing.T) {
	t.Helper()
	for _, o := range c.operators {
		order := []spectypes.OperatorID{o.id}
		for _, other := range c.operators {
			if other.id != o.id {
				order = append(order, other.id)
			}
		}
		c.deliver(t, o.id, order...)
	}
}

func clusterDuty() *spectypes.ValidatorDuty {
	return &spectypes.ValidatorDuty{
		Type:                    spectypes.BNRoleProposer,
		PubKey:                  spectestingutils.TestingValidatorPubKey,
		Slot:                    clusterSlot,
		ValidatorIndex:          spectestingutils.TestingValidatorIndex,
		CommitteeIndex:          3,
		CommitteesAtSlot:        36,
		CommitteeLength:         128,
		ValidatorCommitteeIndex: 11,
	}
}

// clusterSigningRoot is obj's signing root under domainType, computed apart from the runner: the testing
// beacon node's domain is epoch-invariant.
func clusterSigningRoot(t *testing.T, obj spectypes.HashRoot, domainType phase0.DomainType) phase0.Root {
	t.Helper()
	domain, err := spectestingutils.NewTestingBeaconNode().DomainData(1, domainType)
	require.NoError(t, err)
	root, err := spectypes.ComputeETHSigningRoot(obj, domain)
	require.NoError(t, err)
	return root
}

// decidedRoots are the decided value's block signing root and, on a self-build value, its envelope's.
func decidedRoots(t *testing.T, value *gloas.GloasProposalData) []phase0.Root {
	t.Helper()
	roots := []phase0.Root{clusterSigningRoot(t, value.Block, spectypes.DomainProposer)}
	if value.PayloadRoot != (phase0.Root{}) {
		envelope, err := value.DeriveBlindedEnvelope()
		require.NoError(t, err)
		roots = append(roots, clusterSigningRoot(t, envelope, phase0.DomainType(spectypes.DomainBeaconBuilder)))
	}
	return roots
}

// requireSignsDecidedRoots checks that every operator's packet signs the decided roots, never the roots of
// the block its own beacon node produced (when that block was not decided).
func (c *proposerCluster) requireSignsDecidedRoots(t *testing.T, value *gloas.GloasProposalData) {
	t.Helper()
	want := decidedRoots(t, value)
	for _, o := range c.operators {
		packet := o.postConsensusPacket(t)
		require.Equal(t, clusterSlot, packet.Slot)
		got := make([]phase0.Root, 0, len(packet.Messages))
		for _, m := range packet.Messages {
			require.Equal(t, o.id, m.Signer)
			got = append(got, m.SigningRoot)
		}
		require.Equal(t, want, got, "operator %d must sign the decided roots", o.id)
	}
}

// verifyEnvelopeSignature checks the published envelope against the decided value: the message as published
// blinds to the decided envelope, and its signature is the full one reconstructed from the operators' shares
// over that root, verified against the validator's public key.
func (c *proposerCluster) verifyEnvelopeSignature(t *testing.T, published *gloas.SignedExecutionPayloadEnvelopeContents, value *gloas.GloasProposalData) {
	t.Helper()
	envelope, err := value.DeriveBlindedEnvelope()
	require.NoError(t, err)
	blinded, err := gloas.Blinded(published.SignedExecutionPayloadEnvelope.Message)
	require.NoError(t, err)
	requireClusterSameRoot(t, envelope, blinded)
	c.verifySignature(t, published.SignedExecutionPayloadEnvelope.Signature, clusterSigningRoot(t, envelope, phase0.DomainType(spectypes.DomainBeaconBuilder)))
}

// verifyBlockSignature checks the submitted block's signature against the validator's public key over the
// decided block root.
func (c *proposerCluster) verifyBlockSignature(t *testing.T, submitted *gloas.SignedBeaconBlock, value *gloas.GloasProposalData) {
	t.Helper()
	c.verifySignature(t, submitted.Signature, clusterSigningRoot(t, value.Block, spectypes.DomainProposer))
}

func (c *proposerCluster) verifySignature(t *testing.T, signature phase0.BLSSignature, root phase0.Root) {
	t.Helper()
	sig := &bls.Sign{}
	// Copies: cgo refuses a slice into a larger Go struct.
	sigBytes := append([]byte(nil), signature[:]...)
	msg := append([]byte(nil), root[:]...)
	require.NoError(t, sig.Deserialize(sigBytes))
	require.True(t, sig.VerifyByte(c.keySet.ValidatorPK, msg), "the signature must verify against the validator key")
}

// beacons lists the cluster's beacon nodes, each shared node once.
func (c *proposerCluster) beacons() []*clusterBeacon {
	var out []*clusterBeacon
	seen := map[*clusterBeacon]bool{}
	for _, o := range c.operators {
		if !seen[o.beacon] {
			seen[o.beacon] = true
			out = append(out, o.beacon)
		}
	}
	return out
}

func (c *proposerCluster) totalEnvelopes() int {
	n := 0
	for _, bn := range c.beacons() {
		n += len(bn.envelopes)
	}
	return n
}

// requireLogsAfterSlot moves the bubble's clock past the slot's end, so the time-driven paths fire (the
// builder's reveal watch, each duty's outcome watcher), then checks what each given operator logged at Warn
// or above: exactly the entries in want for it (level and message, see atWarn and atError), each once, and
// nothing else. Call it after the assertions that need the slot still running (awaitingEnvelope).
func (c *proposerCluster) requireLogsAfterSlot(t *testing.T, want map[spectypes.OperatorID][]string, ids ...spectypes.OperatorID) {
	t.Helper()
	time.Sleep(time.Until(c.cfg.SlotStartTime(clusterSlot+1)) + time.Second)
	synctest.Wait()
	for _, id := range ids {
		entries := c.op(id).logs.Filter(func(e observer.LoggedEntry) bool { return e.Level >= zapcore.WarnLevel }).All()
		got := make([]string, 0, len(entries))
		for _, entry := range entries {
			got = append(got, entry.Level.String()+" "+entry.Message)
		}
		require.ElementsMatch(t, want[id], got, "operator %d's logs at Warn or above", id)
	}
}

// requireOwnBlockWarning checks o's one own-block warning and whether it reports the payload root as matching.
func (o *clusterOperator) requireOwnBlockWarning(t *testing.T, payloadRootMatches bool) {
	t.Helper()
	entries := o.logs.FilterLevelExact(zapcore.WarnLevel).FilterMessage(clusterOwnBlockLog).All()
	require.Len(t, entries, 1, "operator %d", o.id)
	require.Equal(t, payloadRootMatches, entries[0].ContextMap()["payload_root_matches"], "operator %d", o.id)
}

func atWarn(msg string) string  { return zapcore.WarnLevel.String() + " " + msg }
func atError(msg string) string { return zapcore.ErrorLevel.String() + " " + msg }

// notBuilderLogs counts o's debug-level "did not build the envelope" lines.
func (o *clusterOperator) notBuilderLogs() int {
	return o.logs.FilterLevelExact(zapcore.DebugLevel).FilterMessage(clusterNotBuilderLog).Len()
}

// requireNoPostErrors checks that every packet delivered to o was processed. A surplus packet that arrives
// once the duty is done (block submitted, no envelope left to wait for) is refused as
// ErrRunningDutySucceeded, as it is in production; that refusal is allowed only for such a packet.
func (o *clusterOperator) requireNoPostErrors(t *testing.T) {
	t.Helper()
	for _, err := range o.postFailures(t) {
		require.NoError(t, err, "operator %d", o.id)
	}
}

// postFailures are o's post-consensus errors other than surplus packets refused after the duty finished.
func (o *clusterOperator) postFailures(t *testing.T) []error {
	t.Helper()
	var failures []error
	for i, d := range o.deliveries {
		if d.doneBefore {
			require.ErrorIs(t, d.err, ErrRunningDutySucceeded, "operator %d, packet %d arrived after the duty was done", o.id, i)
			continue
		}
		if d.err != nil {
			require.NotErrorIs(t, d.err, ErrRunningDutySucceeded, "operator %d, packet %d refused before the duty was done", o.id, i)
			failures = append(failures, d.err)
		}
	}
	return failures
}

const (
	clusterPublishedLog   = "✅ published execution payload envelope"
	clusterNotBuilderLog  = "envelope signature reconstructed; this operator did not build the envelope, not publishing"
	clusterRevealMissLog  = "self-built payload not revealed before the slot ended"
	clusterDutyStuckLog   = "⚠️ duty did not complete before slot end (likely stuck)"
	clusterPublishFailLog = "could not submit execution payload envelope"
	clusterBlockFailLog   = "could not submit gloas beacon block"
	clusterDutyFailedLog  = "⚠️ duty failed"
	clusterOwnBlockLog    = "own block decided but the produced envelope doesn't match the decided value, not publishing"
)

func ownBeacons(t *testing.T) []*clusterBeacon {
	t.Helper()
	return []*clusterBeacon{newClusterBeacon(t, 1), newClusterBeacon(t, 2), newClusterBeacon(t, 3), newClusterBeacon(t, 4)}
}

// inBubble runs f in parallel with the other tests, inside a synctest bubble: the clock stands still while
// packets are delivered, and synctest.Wait lets the duty-outcome watchers report before logs are read.
func inBubble(t *testing.T, f func(t *testing.T)) {
	t.Parallel()
	synctest.Test(t, f)
}

// With one beacon node per operator, whichever operator's block is decided, exactly that operator publishes
// the envelope, once, to its own beacon node; the other three submit the block, skip the envelope and finish
// the duty without a warning or an error. The published envelope is the builder's own, and its signature
// verifies against the validator key.
func TestProposerClusterGloasEnvelopeOneBeaconNodePerOperator(t *testing.T) {
	t.Parallel()

	for builder := spectypes.OperatorID(1); builder <= 4; builder++ {
		t.Run(fmt.Sprintf("operator %d's block decided", builder), func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				cluster := newProposerCluster(t, ownBeacons(t))
				cluster.startAndProduce(t)
				value := cluster.decide(t, builder)
				cluster.requireSignsDecidedRoots(t, value)
				for _, o := range cluster.operators {
					if o.id == builder {
						require.NotNil(t, o.runner.gloasDuty.producedEnvelope, "the builder keeps its payload until it publishes")
					} else {
						require.Nil(t, o.runner.gloasDuty.producedEnvelope, "operator %d releases its payload at the decision", o.id)
					}
				}
				cluster.deliverAll(t)

				require.Equal(t, 1, cluster.totalEnvelopes(), "exactly one envelope published across the cluster")
				for _, o := range cluster.operators {
					o.requireNoPostErrors(t)
					require.True(t, o.runner.State.Succeeded, "operator %d's duty", o.id)
					require.False(t, o.runner.awaitingEnvelope(), "operator %d stops waiting once the envelope reconstructs", o.id)
					require.Len(t, o.beacon.blocks, 1, "operator %d submits the decided block once", o.id)
					requireClusterSameRoot(t, value.Block, o.beacon.blocks[0].Message)
					cluster.verifyBlockSignature(t, o.beacon.blocks[0], value)
					if o.id == builder {
						require.Len(t, o.beacon.envelopes, 1)
						published := o.beacon.envelopes[0]
						// A fresh copy of what the builder's beacon node produced, sharing no memory with it.
						want := newClusterBeacon(t, byte(o.id)).envelope
						require.Equal(t, want.Envelope, published.SignedExecutionPayloadEnvelope.Message)
						require.Equal(t, want.Blobs, published.Blobs)
						require.Equal(t, want.KZGProofs, published.KZGProofs)
						cluster.verifyEnvelopeSignature(t, published, value)
						require.Equal(t, 1, o.logs.FilterMessage(clusterPublishedLog).Len())
						continue
					}
					require.Empty(t, o.beacon.envelopes, "operator %d did not build the decided block", o.id)
					require.Equal(t, 1, o.notBuilderLogs(), "operator %d", o.id)
					require.Zero(t, o.logs.FilterMessage(clusterPublishedLog).Len(), "operator %d", o.id)
					require.Nil(t, o.runner.gloasDuty.producedEnvelope, "operator %d releases its own payload", o.id)
				}
				cluster.requireLogsAfterSlot(t, nil, 1, 2, 3, 4)
			})
		})
	}
}

// The builder reconstructs the envelope signature from whichever quorum reaches it first: three non-builders'
// shares without its own, or its own plus two non-builders'. The fourth packet, withheld here, is not needed.
func TestProposerClusterGloasEnvelopeQuorumSubsets(t *testing.T) {
	t.Parallel()

	const builder = spectypes.OperatorID(2)
	tests := []struct {
		name  string
		order []spectypes.OperatorID // packets delivered to the builder, in order
	}{
		{name: "three non-builders, builder's own withheld", order: []spectypes.OperatorID{1, 3, 4}},
		{name: "builder's own first, then two non-builders", order: []spectypes.OperatorID{2, 1, 4}},
		{name: "builder's own last", order: []spectypes.OperatorID{3, 4, 2}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				cluster := newProposerCluster(t, ownBeacons(t))
				cluster.startAndProduce(t)
				value := cluster.decide(t, builder)
				cluster.deliver(t, builder, tt.order...)

				b := cluster.op(builder)
				b.requireNoPostErrors(t)
				require.True(t, b.runner.State.Succeeded)
				require.Len(t, b.beacon.blocks, 1)
				cluster.verifyBlockSignature(t, b.beacon.blocks[0], value)
				require.Len(t, b.beacon.envelopes, 1)
				cluster.verifyEnvelopeSignature(t, b.beacon.envelopes[0], value)
				require.Equal(t, 1, cluster.totalEnvelopes())
				cluster.requireLogsAfterSlot(t, nil, builder)
			})
		})
	}
}

// blockOnly is from's post-consensus packet without its envelope entry. The signatures are still from's own.
// An honest operator sends one packet per slot (see TestProposerClusterGloasEnvelopeMixedSigners for the
// remote signer that sends this shape); cutting it by hand lets one operator send both shapes to different
// receivers, as a byzantine one can.
func (c *proposerCluster) blockOnly(t *testing.T, from spectypes.OperatorID) *spectypes.PartialSignatureMessages {
	t.Helper()
	packet := *c.op(from).postConsensusPacket(t)
	packet.Messages = packet.Messages[:1]
	return &packet
}

// The envelope root is optional in a packet and reaches quorum on its own. Operator 4 signs remotely, so its
// packet carries the block entry alone: when the builder gets 4, 1 and 2 first, the block root reaches
// quorum and the envelope root doesn't. It finishes the duty, keeps waiting, and publishes once its own
// packet brings the envelope root's quorum.
func TestProposerClusterGloasEnvelopeQuorumAfterBlock(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		const builder = spectypes.OperatorID(3)
		cluster := newProposerCluster(t, ownBeacons(t), 4)
		cluster.startAndProduce(t)
		value := cluster.decide(t, builder)

		b := cluster.op(builder)
		cluster.deliver(t, builder, 4, 1, 2)
		require.True(t, b.runner.State.Succeeded)
		require.True(t, b.runner.awaitingEnvelope())
		require.Len(t, b.beacon.blocks, 1)
		cluster.verifyBlockSignature(t, b.beacon.blocks[0], value)
		require.Empty(t, b.beacon.envelopes, "no envelope quorum yet")

		cluster.deliver(t, builder, 3)
		b.requireNoPostErrors(t)
		require.Len(t, b.beacon.blocks, 1, "the block is not submitted twice")
		require.Len(t, b.beacon.envelopes, 1)
		cluster.verifyEnvelopeSignature(t, b.beacon.envelopes[0], value)
		cluster.requireLogsAfterSlot(t, nil, builder)
	})
}

// A builder that gets the block quorum but not the envelope quorum submits the block and finishes the duty,
// and publishes nothing; no other operator publishes in its place. When the slot ends, the builder alone
// warns that its payload went unrevealed.
func TestProposerClusterGloasEnvelopeBuilderWithoutEnvelopeQuorum(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		const builder = spectypes.OperatorID(1)
		cluster := newProposerCluster(t, ownBeacons(t))
		cluster.startAndProduce(t)
		cluster.decide(t, builder)

		// The builder gets two full packets and a third that signs the block only, everyone else all four: a
		// byzantine operator 3 (at most f) sending different shapes to different receivers.
		b := cluster.op(builder)
		cluster.deliver(t, builder, 1, 2)
		b.process(t, cluster.blockOnly(t, 3))
		for id := spectypes.OperatorID(2); id <= 4; id++ {
			cluster.deliver(t, id, 1, 2, 3, 4)
		}

		require.Zero(t, cluster.totalEnvelopes())
		for _, o := range cluster.operators {
			o.requireNoPostErrors(t)
			require.True(t, o.runner.State.Succeeded, "operator %d", o.id)
			require.Len(t, o.beacon.blocks, 1, "operator %d", o.id)
		}
		require.True(t, b.runner.awaitingEnvelope(), "the builder still waits for the envelope quorum")
		require.NotNil(t, b.runner.gloasDuty.producedEnvelope, "the builder keeps its payload while it may still publish")
		cluster.requireLogsAfterSlot(t, map[spectypes.OperatorID][]string{builder: {atWarn(clusterRevealMissLog)}}, 1, 2, 3, 4)
	})
}

// A builder that gets no quorum at all submits and publishes nothing, and no other operator publishes in
// its place. Everyone else still submits the block and finishes the duty. When the slot ends, the builder
// reports its duty as stuck; its reveal watch never started, since that starts at the block submit.
func TestProposerClusterGloasEnvelopeBuilderWithoutQuorum(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		const builder = spectypes.OperatorID(1)
		cluster := newProposerCluster(t, ownBeacons(t))
		cluster.startAndProduce(t)
		cluster.decide(t, builder)

		// The builder gets only two packets; everyone else gets all four.
		cluster.deliver(t, builder, 1, 2)
		for id := spectypes.OperatorID(2); id <= 4; id++ {
			cluster.deliver(t, id, 1, 2, 3, 4)
		}

		require.Zero(t, cluster.totalEnvelopes())
		b := cluster.op(builder)
		b.requireNoPostErrors(t)
		require.False(t, b.runner.State.Succeeded, "the builder has no quorum")
		require.Empty(t, b.beacon.blocks)
		require.NotNil(t, b.runner.gloasDuty.producedEnvelope, "the builder keeps its payload while it may still publish")
		for id := spectypes.OperatorID(2); id <= 4; id++ {
			o := cluster.op(id)
			o.requireNoPostErrors(t)
			require.True(t, o.runner.State.Succeeded)
			require.Len(t, o.beacon.blocks, 1)
		}
		cluster.requireLogsAfterSlot(t, map[spectypes.OperatorID][]string{builder: {atWarn(clusterDutyStuckLog)}}, 1, 2, 3, 4)
	})
}

// When the builder's beacon node keeps refusing the envelope, the builder retries until the payload is due, 50%
// into the slot, then reports the failure once and releases its payload. An attempt refused later than that isn't
// retried. No other operator publishes in the builder's place: they hold no payload. The block is submitted by
// all, and the duty's outcome is the block's.
func TestProposerClusterGloasEnvelopeBuilderPublishFails(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		blockDelay time.Duration // the clock starts 1 s into the 12 s slot, so 5 s puts the first attempt at 50%
		retried    bool
	}{
		{name: "refused until the payload is due", retried: true},
		{name: "refused once the payload is due", blockDelay: 5 * time.Second, retried: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				const builder = spectypes.OperatorID(4)
				beacons := ownBeacons(t)
				beacons[builder-1].blockDelay = tt.blockDelay
				beacons[builder-1].envelopeErr = errors.New("beacon node refused the envelope")
				cluster := newProposerCluster(t, beacons)
				cluster.startAndProduce(t)
				cluster.decide(t, builder)
				cluster.deliverAll(t)

				b := cluster.op(builder)
				require.Zero(t, cluster.totalEnvelopes())
				refusals := b.beacon.refusals
				if tt.retried {
					due := cluster.cfg.SlotStartTime(clusterSlot).Add(cluster.cfg.SlotDuration / 2)
					last := len(refusals) - 1
					require.Greater(t, last, 1)
					require.Equal(t, envelopeRetryDelay, refusals[1].Sub(refusals[0]))
					require.Equal(t, envelopeMaxRetryDelay, refusals[last].Sub(refusals[last-1]), "the delay grows to its maximum")
					require.True(t, refusals[last].Before(due), "no attempt once the payload is due")
					require.LessOrEqual(t, due.Sub(refusals[last]), envelopeMaxRetryDelay, "retried for as long as the payload can be in time")
				} else {
					require.Len(t, refusals, 1)
				}
				require.Nil(t, b.runner.gloasDuty.producedEnvelope, "the reveal data is released after the last attempt")
				require.True(t, b.runner.State.Succeeded, "the duty's outcome is the block's")
				require.Len(t, b.beacon.blocks, 1)
				failures := b.postFailures(t)
				require.Len(t, failures, 1, "the refused publish is reported once")
				require.ErrorContains(t, failures[0], clusterPublishFailLog)

				for id := spectypes.OperatorID(1); id < builder; id++ {
					o := cluster.op(id)
					o.requireNoPostErrors(t)
					require.Empty(t, o.beacon.refusals, "operator %d does not publish in the builder's place", id)
					require.True(t, o.runner.State.Succeeded)
					require.Len(t, o.beacon.blocks, 1)
				}
				cluster.requireLogsAfterSlot(t, map[spectypes.OperatorID][]string{builder: {atError(clusterPublishFailLog)}}, 1, 2, 3, 4)
			})
		})
	}
}

// A builder shutting down stops retrying its envelope.
func TestProposerClusterGloasEnvelopeRetryStopsOnShutdown(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		const builder = spectypes.OperatorID(1)
		beacons := ownBeacons(t)
		beacons[builder-1].envelopeErr = errors.New("beacon node refused the envelope")
		cluster := newProposerCluster(t, beacons)
		cluster.startAndProduce(t)
		cluster.decide(t, builder)
		cluster.deliver(t, builder, 1, 2)

		ctx, shutdown := context.WithCancel(t.Context())
		defer shutdown()
		const upFor = envelopeRetryDelay / 2
		time.AfterFunc(upFor, shutdown)
		start := time.Now()
		b := cluster.op(builder)
		err := b.runner.ProcessPostConsensus(ctx, b.logger, cluster.op(3).postConsensusPacket(t))
		require.ErrorIs(t, err, b.beacon.envelopeErr)
		require.Len(t, b.beacon.refusals, 1)
		require.Equal(t, upFor, time.Since(start), "it doesn't wait out the retry delay")
	})
}

// The decided value pairs operator 2's block with a payload root that is not the one operator 2 produced (a
// value the value check accepts: it requires a payload root, not this operator's). No operator's produced
// envelope blinds to the decided envelope root, so every operator signs the decided roots and submits the
// block, and nobody publishes an envelope. Operator 2, whose block was decided, is the only one that can tell
// the payload won't be revealed, so it alone warns; the others log at debug.
func TestProposerClusterGloasEnvelopeDecidedPayloadRootNotProduced(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		cluster := newProposerCluster(t, ownBeacons(t))
		cluster.startAndProduce(t)
		value := *cluster.op(2).produced
		value.PayloadRoot = cluster.op(3).produced.PayloadRoot
		require.NotEqual(t, cluster.op(2).produced.PayloadRoot, value.PayloadRoot)
		cluster.decideValue(t, &value)
		cluster.requireSignsDecidedRoots(t, &value)
		cluster.deliverAll(t)

		require.Zero(t, cluster.totalEnvelopes())
		for _, o := range cluster.operators {
			o.requireNoPostErrors(t)
			require.True(t, o.runner.State.Succeeded, "operator %d", o.id)
			require.Len(t, o.beacon.blocks, 1, "operator %d", o.id)
			require.Equal(t, 1, o.notBuilderLogs(), "operator %d", o.id)
		}
		cluster.requireLogsAfterSlot(t, map[spectypes.OperatorID][]string{2: {atWarn(clusterOwnBlockLog)}}, 1, 2, 3, 4)
		cluster.op(2).requireOwnBlockWarning(t, false)
	})
}

// The decided operator's beacon node returned an envelope that keeps its block's payload but disagrees with
// the block on another field. The decided envelope is derived from the block, so the produced one doesn't
// blind to it, and nobody publishes: the whole envelope must match, not only the block and payload roots.
// Operator 2 alone warns, as in TestProposerClusterGloasEnvelopeDecidedPayloadRootNotProduced.
func TestProposerClusterGloasEnvelopeProducedEnvelopeDisagreesWithBlock(t *testing.T) {
	for name, edit := range map[string]func(*gloas.ExecutionPayloadEnvelope){
		"builder index":            func(e *gloas.ExecutionPayloadEnvelope) { e.BuilderIndex = 7 },
		"parent beacon block root": func(e *gloas.ExecutionPayloadEnvelope) { e.ParentBeaconBlockRoot = phase0.Root{0xff} },
		"beacon block root":        func(e *gloas.ExecutionPayloadEnvelope) { e.BeaconBlockRoot = phase0.Root{0xee} },
		"execution requests": func(e *gloas.ExecutionPayloadEnvelope) {
			e.ExecutionRequests = &gloas.ExecutionRequests{Consolidations: []*electra.ConsolidationRequest{{}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				const builder = spectypes.OperatorID(2)
				beacons := ownBeacons(t)
				edit(beacons[builder-1].envelope.Envelope)
				cluster := newProposerCluster(t, beacons)
				cluster.startAndProduce(t)
				value := cluster.decide(t, builder)
				cluster.requireSignsDecidedRoots(t, value)
				cluster.deliverAll(t)

				require.Zero(t, cluster.totalEnvelopes())
				for _, o := range cluster.operators {
					o.requireNoPostErrors(t)
					require.True(t, o.runner.State.Succeeded, "operator %d", o.id)
					require.Len(t, o.beacon.blocks, 1, "operator %d", o.id)
					require.Equal(t, 1, o.notBuilderLogs(), "operator %d", o.id)
				}
				cluster.requireLogsAfterSlot(t, map[spectypes.OperatorID][]string{builder: {atWarn(clusterOwnBlockLog)}}, 1, 2, 3, 4)
				cluster.op(builder).requireOwnBlockWarning(t, true)
			})
		})
	}
}

// Mixed topology: operators 1 and 2 share a beacon node, 3 and 4 have their own. When the shared node's
// block is decided, both operators on it hold the payload and both publish it to that node, which receives
// it twice (the beacon client counts an already-known answer as success, see
// TestSubmitExecutionPayloadEnvelopeRejections in beacon/goclient). Neither duty fails. When an operator with
// its own node is decided, only that operator publishes.
func TestProposerClusterGloasEnvelopeSharedBeaconNode(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T) (*proposerCluster, []*clusterBeacon) {
		nodes := []*clusterBeacon{newClusterBeacon(t, 1), newClusterBeacon(t, 3), newClusterBeacon(t, 4)}
		cluster := newProposerCluster(t, []*clusterBeacon{nodes[0], nodes[0], nodes[1], nodes[2]})
		cluster.startAndProduce(t)
		return cluster, nodes
	}
	counts := func(nodes []*clusterBeacon) (blocks, envelopes []int) {
		for _, n := range nodes {
			blocks = append(blocks, len(n.blocks))
			envelopes = append(envelopes, len(n.envelopes))
		}
		return blocks, envelopes
	}

	t.Run("shared node's block decided", func(t *testing.T) {
		inBubble(t, func(t *testing.T) {
			cluster, nodes := setup(t)
			value := cluster.decide(t, 2)
			cluster.deliverAll(t)

			blocks, envelopes := counts(nodes)
			require.Equal(t, []int{2, 1, 1}, blocks)
			require.Equal(t, []int{2, 0, 0}, envelopes, "both operators on the shared node publish")
			for _, published := range nodes[0].envelopes {
				cluster.verifyEnvelopeSignature(t, published, value)
			}
			for _, id := range []spectypes.OperatorID{1, 2} {
				require.Equal(t, 1, cluster.op(id).logs.FilterMessage(clusterPublishedLog).Len(), "operator %d publishes", id)
			}
			for _, o := range cluster.operators {
				o.requireNoPostErrors(t)
				require.True(t, o.runner.State.Succeeded, "operator %d", o.id)
			}
			cluster.requireLogsAfterSlot(t, nil, 1, 2, 3, 4)
		})
	})

	// The shared node answers operator 1's block submit while it is still importing the block from operator 2's,
	// so it refuses operator 1's envelope. Operator 1 retries until the import is over, and its reveal lands
	// with no warning or error. That holds even if operator 2, whose submit waited for the import, gets no
	// envelope quorum: it then warns, as it can't tell that operator 1 revealed the payload.
	for _, tt := range []struct {
		name              string
		op2EnvelopeQuorum bool
		envelopes         int
		want              map[spectypes.OperatorID][]string
	}{
		{name: "shared node still importing the block", op2EnvelopeQuorum: true, envelopes: 2},
		{name: "shared node still importing the block, one publisher", op2EnvelopeQuorum: false, envelopes: 1,
			want: map[spectypes.OperatorID][]string{2: {atWarn(clusterRevealMissLog)}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				cluster, nodes := setup(t)
				nodes[0].blockDelay = 240 * time.Millisecond
				value := cluster.decide(t, 2)

				packets := []*spectypes.PartialSignatureMessages{cluster.op(2).postConsensusPacket(t), cluster.op(1).postConsensusPacket(t)}
				if tt.op2EnvelopeQuorum {
					packets = append(packets, cluster.op(3).postConsensusPacket(t))
				} else {
					packets = append(packets, cluster.blockOnly(t, 3))
				}
				var op2 sync.WaitGroup
				op2.Go(func() {
					for _, packet := range packets {
						cluster.op(2).process(t, packet)
					}
				})
				synctest.Wait() // operator 2's block submit is waiting for the import
				cluster.deliver(t, 1, 1, 2, 3)
				op2.Wait()

				require.Len(t, nodes[0].blocks, 2)
				require.NotEmpty(t, nodes[0].refusals, "operator 1's first attempt comes before the import is over")
				require.Len(t, nodes[0].envelopes, tt.envelopes)
				for _, published := range nodes[0].envelopes {
					cluster.verifyEnvelopeSignature(t, published, value)
				}
				require.Equal(t, 1, cluster.op(1).logs.FilterMessage(clusterPublishedLog).Len(), "operator 1 publishes")
				for _, id := range []spectypes.OperatorID{1, 2} {
					cluster.op(id).requireNoPostErrors(t)
					require.True(t, cluster.op(id).runner.State.Succeeded, "operator %d", id)
				}
				cluster.requireLogsAfterSlot(t, tt.want, 1, 2)
			})
		})
	}

	t.Run("own node's block decided", func(t *testing.T) {
		inBubble(t, func(t *testing.T) {
			cluster, nodes := setup(t)
			cluster.decide(t, 3)
			cluster.deliverAll(t)

			blocks, envelopes := counts(nodes)
			require.Equal(t, []int{2, 1, 1}, blocks)
			require.Equal(t, []int{0, 1, 0}, envelopes)
			require.Equal(t, 1, cluster.op(3).logs.FilterMessage(clusterPublishedLog).Len())
			for _, o := range cluster.operators {
				o.requireNoPostErrors(t)
				require.True(t, o.runner.State.Succeeded, "operator %d", o.id)
			}
			cluster.requireLogsAfterSlot(t, nil, 1, 2, 3, 4)
		})
	})
}

// An external builder's bid carries no envelope for the cluster to sign or publish: no operator signs an
// envelope root and no beacon node receives an envelope.
func TestProposerClusterGloasExternalBid(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		cluster := newProposerCluster(t, []*clusterBeacon{
			newClusterExternalBidBeacon(1), newClusterExternalBidBeacon(2), newClusterExternalBidBeacon(3), newClusterExternalBidBeacon(4),
		})
		cluster.startAndProduce(t)
		value := cluster.decide(t, 1)
		cluster.requireSignsDecidedRoots(t, value)
		cluster.deliverAll(t)

		for _, o := range cluster.operators {
			o.requireNoPostErrors(t)
			require.True(t, o.runner.State.Succeeded, "operator %d", o.id)
			require.False(t, o.runner.awaitingEnvelope(), "operator %d: no envelope to wait for on an external bid", o.id)
			require.Len(t, o.beacon.blocks, 1, "operator %d", o.id)
			cluster.verifyBlockSignature(t, o.beacon.blocks[0], value)
			require.Empty(t, o.beacon.envelopes, "operator %d", o.id)
		}
		cluster.requireLogsAfterSlot(t, nil, 1, 2, 3, 4)
	})
}

// Operators on a remote signer can't sign the envelope, so they send the block entry alone. With at most f
// of them, the builder still reaches the envelope quorum from the others and publishes once. With more than
// f, every operator still submits the block and finishes the duty, nobody publishes, and when the slot ends
// the builder alone warns that its payload went unrevealed. A remote builder can't sign its own envelope
// either, but keeps its payload and publishes from the other three operators' shares.
func TestProposerClusterGloasEnvelopeMixedSigners(t *testing.T) {
	t.Parallel()

	const builder = spectypes.OperatorID(1)
	tests := []struct {
		name      string
		remote    []spectypes.OperatorID
		envelopes int
		want      map[spectypes.OperatorID][]string
	}{
		{name: "one remote signer", remote: []spectypes.OperatorID{4}, envelopes: 1},
		{name: "remote builder", remote: []spectypes.OperatorID{builder}, envelopes: 1},
		{name: "two remote signers", remote: []spectypes.OperatorID{3, 4}, envelopes: 0, want: map[spectypes.OperatorID][]string{builder: {atWarn(clusterRevealMissLog)}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				cluster := newProposerCluster(t, ownBeacons(t), tt.remote...)
				cluster.startAndProduce(t)
				value := cluster.decide(t, builder)
				for _, id := range tt.remote {
					require.Len(t, cluster.op(id).postConsensusPacket(t).Messages, 1, "operator %d sends the block entry alone", id)
				}
				cluster.deliverAll(t)

				require.Equal(t, tt.envelopes, cluster.totalEnvelopes())
				require.Len(t, cluster.op(builder).beacon.envelopes, tt.envelopes)
				for _, published := range cluster.op(builder).beacon.envelopes {
					cluster.verifyEnvelopeSignature(t, published, value)
				}
				for _, o := range cluster.operators {
					o.requireNoPostErrors(t)
					require.True(t, o.runner.State.Succeeded, "operator %d", o.id)
					require.Len(t, o.beacon.blocks, 1, "operator %d", o.id)
					cluster.verifyBlockSignature(t, o.beacon.blocks[0], value)
				}
				cluster.requireLogsAfterSlot(t, tt.want, 1, 2, 3, 4)
			})
		})
	}
}

// A non-builder whose beacon node refuses the decided block (one it didn't produce) reports the refusal and
// fails its duty; the other three succeed and the builder publishes once. This pins today's behavior: on the
// pre-Gloas path such a refusal ends as not published, logged at Info. How a real beacon node answers a block
// it didn't build is for a devnet to show.
func TestProposerClusterGloasNonBuilderBlockRefused(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		const builder, refusing = spectypes.OperatorID(1), spectypes.OperatorID(3)
		beacons := ownBeacons(t)
		beacons[refusing-1].blockErr = errors.New("beacon node refused the block")
		cluster := newProposerCluster(t, beacons)
		cluster.startAndProduce(t)
		cluster.decide(t, builder)
		cluster.deliverAll(t)

		require.Equal(t, 1, cluster.totalEnvelopes())
		require.Len(t, cluster.op(builder).beacon.envelopes, 1)
		r := cluster.op(refusing)
		require.False(t, r.runner.State.Succeeded, "the refused block fails the duty")
		failures := r.postFailures(t)
		require.Len(t, failures, 1)
		require.ErrorContains(t, failures[0], clusterBlockFailLog)
		for _, id := range []spectypes.OperatorID{1, 2, 4} {
			o := cluster.op(id)
			o.requireNoPostErrors(t)
			require.True(t, o.runner.State.Succeeded, "operator %d", id)
		}
		cluster.requireLogsAfterSlot(t, map[spectypes.OperatorID][]string{refusing: {atError(clusterBlockFailLog), atWarn(clusterDutyFailedLog)}}, 1, 2, 3, 4)
	})
}

// The builder's own beacon node refuses the block. A failed submit doesn't hold the reveal back: the builder
// still publishes its envelope once, from the same packet that brought both quorums, then reports the
// refusal and fails its duty. The other three succeed.
func TestProposerClusterGloasBuilderBlockRefused(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		const builder = spectypes.OperatorID(1)
		beacons := ownBeacons(t)
		beacons[builder-1].blockErr = errors.New("beacon node refused the block")
		cluster := newProposerCluster(t, beacons)
		cluster.startAndProduce(t)
		value := cluster.decide(t, builder)
		cluster.deliverAll(t)

		b := cluster.op(builder)
		require.Equal(t, 1, cluster.totalEnvelopes())
		require.Len(t, b.beacon.envelopes, 1)
		cluster.verifyEnvelopeSignature(t, b.beacon.envelopes[0], value)
		require.False(t, b.runner.State.Succeeded, "the refused block fails the duty")
		failures := b.postFailures(t)
		require.Len(t, failures, 1)
		require.ErrorContains(t, failures[0], clusterBlockFailLog)
		for id := spectypes.OperatorID(2); id <= 4; id++ {
			o := cluster.op(id)
			o.requireNoPostErrors(t)
			require.True(t, o.runner.State.Succeeded, "operator %d", id)
		}
		cluster.requireLogsAfterSlot(t, map[spectypes.OperatorID][]string{builder: {atError(clusterBlockFailLog), atWarn(clusterDutyFailedLog)}}, 1, 2, 3, 4)
	})
}

// A remote operator that never reaches quorum: its envelope refusal, noted when it decided, is what it
// reports when the slot ends, not a stuck duty.
func TestProposerClusterGloasRemoteSignerWithoutQuorum(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		const builder, remote = spectypes.OperatorID(1), spectypes.OperatorID(4)
		cluster := newProposerCluster(t, ownBeacons(t), remote)
		cluster.startAndProduce(t)
		cluster.decide(t, builder)
		cluster.deliver(t, remote, 4, 1)

		r := cluster.op(remote)
		r.requireNoPostErrors(t)
		require.False(t, r.runner.State.Succeeded, "operator 4 has no quorum")
		require.Empty(t, r.beacon.blocks)
		cluster.requireLogsAfterSlot(t, map[spectypes.OperatorID][]string{remote: {atWarn(clusterDutyFailedLog)}}, remote)
	})
}

// The builder's block submit is still running when the slot ends (its node takes 11.5 s; the other three
// operators are done). The builder warns that its duty is stuck and that its payload went unrevealed; the
// submit then returns and the builder still publishes, after the reveal window has closed.
func TestProposerClusterGloasBuilderBlockSubmitPastSlotEnd(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		const builder = spectypes.OperatorID(1)
		beacons := ownBeacons(t)
		beacons[builder-1].blockDelay = 11500 * time.Millisecond
		cluster := newProposerCluster(t, beacons)
		cluster.startAndProduce(t)
		value := cluster.decide(t, builder)
		for id := spectypes.OperatorID(2); id <= 4; id++ {
			cluster.deliver(t, id, 1, 2, 3, 4)
		}
		cluster.deliver(t, builder, 1, 2, 3)

		b := cluster.op(builder)
		b.requireNoPostErrors(t)
		require.Len(t, b.beacon.blocks, 1)
		require.Len(t, b.beacon.envelopes, 1)
		cluster.verifyEnvelopeSignature(t, b.beacon.envelopes[0], value)
		require.Equal(t, 1, cluster.totalEnvelopes())
		cluster.requireLogsAfterSlot(t, map[spectypes.OperatorID][]string{builder: {atWarn(clusterDutyStuckLog), atWarn(clusterRevealMissLog)}}, 1, 2, 3, 4)
	})
}

// requireClusterSameRoot compares two SSZ objects by hash tree root.
func requireClusterSameRoot(t *testing.T, want, got spectypes.HashRoot) {
	t.Helper()
	wantRoot, err := want.HashTreeRoot()
	require.NoError(t, err)
	gotRoot, err := got.HashTreeRoot()
	require.NoError(t, err)
	require.Equal(t, wantRoot, gotRoot)
}
