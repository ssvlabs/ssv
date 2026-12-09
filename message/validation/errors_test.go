package validation

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/networkconfig"
)

// TestHandleValidationError_SelfDiscardLeveling pins the logging contract for validation discards:
// our own outbound messages (peerID == selfPID) are leveled by what the discard says about this
// node — a routine self-ignore (own dedup / benign slot- or round-progression condition, see
// routineSelfIgnores) and a cancellation (shutdown) at debug, while a reject, a timeout, or any
// non-routine ignore is at warn (own message refused by own validation, or never published because
// validation was too slow) — while messages received from peers keep their existing debug logging.
// It also pins that the topic threaded in by the caller is logged even when the message never
// decoded (nil decodedMessage).
func TestHandleValidationError_SelfDiscardLeveling(t *testing.T) {
	const self = peer.ID("self")
	const other = peer.ID("other")

	// A parameterised copy, as validateConsensusMessageSemantics returns it: the routine match must
	// hold on the error text alone.
	roundTooHigh := ErrRoundTooHigh
	roundTooHigh.got = "3 (PROPOSER role)"
	roundTooHigh.want = "2 (PROPOSER role)"

	tests := []struct {
		name       string
		selfPID    peer.ID
		peerID     peer.ID
		topic      string
		err        error
		wantResult pubsub.ValidationResult
		wantLevel  zapcore.Level
		wantMsg    string
	}{
		{
			name:       "own routine ignore is quiet (debug)",
			selfPID:    self,
			peerID:     self,
			err:        ErrDecidedMessageWithTooFewSigners, // non-reject, routine -> ignore/debug
			wantResult: pubsub.ValidationIgnore,
			wantLevel:  zapcore.DebugLevel,
			wantMsg:    "own outbound message ignored by local validation",
		},
		{
			name:       "own round above the role cap is quiet (debug)",
			selfPID:    self,
			peerID:     self,
			err:        roundTooHigh, // instance outliving the proposer's round cap -> ignore/debug
			wantResult: pubsub.ValidationIgnore,
			wantLevel:  zapcore.DebugLevel,
			wantMsg:    "own outbound message ignored by local validation",
		},
		{
			name:       "own non-routine ignore is surfaced (warn)",
			selfPID:    self,
			peerID:     self,
			err:        ErrIncorrectTopic, // non-reject but not routine -> ignore/warn
			wantResult: pubsub.ValidationIgnore,
			wantLevel:  zapcore.WarnLevel,
			wantMsg:    "own outbound message ignored by local validation (unexpected)",
		},
		{
			name:       "own message past the slot bound is surfaced (warn)",
			selfPID:    self,
			peerID:     self,
			err:        ErrSlotTooFarAhead, // no clock race puts our own message that far ahead -> ignore/warn
			wantResult: pubsub.ValidationIgnore,
			wantLevel:  zapcore.WarnLevel,
			wantMsg:    "own outbound message ignored by local validation (unexpected)",
		},
		{
			name:       "own rejected message is surfaced (warn) with topic",
			selfPID:    self,
			peerID:     self,
			topic:      "ssv.v2.some-topic", // pre-decode reject -> nil decodedMessage; topic is all we have
			err:        ErrEmptyData,        // reject:true -> reject
			wantResult: pubsub.ValidationReject,
			wantLevel:  zapcore.WarnLevel,
			wantMsg:    "own outbound message rejected by local validation",
		},
		{
			name:       "own cancellation is quiet (debug)",
			selfPID:    self,
			peerID:     self,
			err:        context.Canceled,
			wantResult: pubsub.ValidationIgnore,
			wantLevel:  zapcore.DebugLevel,
			wantMsg:    "own outbound message discarded by local validation cancellation",
		},
		{
			name:       "own drop via validation timeout is surfaced (warn)",
			selfPID:    self,
			peerID:     self,
			err:        context.DeadlineExceeded,
			wantResult: pubsub.ValidationIgnore,
			wantLevel:  zapcore.WarnLevel,
			wantMsg:    "own outbound message dropped by local validation timeout",
		},
		{
			name:       "inbound timeout keeps existing debug log",
			selfPID:    self,
			peerID:     other,
			err:        context.DeadlineExceeded,
			wantResult: pubsub.ValidationIgnore,
			wantLevel:  zapcore.DebugLevel,
			wantMsg:    "ignoring message due to validation timeout",
		},
		{
			name:       "inbound ignore keeps existing debug log",
			selfPID:    self,
			peerID:     other,
			err:        ErrIncorrectTopic, // non-routine for self, but inbound stays debug
			wantResult: pubsub.ValidationIgnore,
			wantLevel:  zapcore.DebugLevel,
			wantMsg:    "ignoring invalid message",
		},
		{
			name:       "inbound reject stays debug (not our bug)",
			selfPID:    self,
			peerID:     other,
			err:        ErrEmptyData,
			wantResult: pubsub.ValidationReject,
			wantLevel:  zapcore.DebugLevel,
			wantMsg:    "rejecting invalid message",
		},
		{
			name:       "unset selfPID falls back to inbound handling",
			selfPID:    "",
			peerID:     self,
			err:        ErrDecidedMessageWithTooFewSigners,
			wantResult: pubsub.ValidationIgnore,
			wantLevel:  zapcore.DebugLevel,
			wantMsg:    "ignoring invalid message",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			mv := &messageValidator{
				logger:  zap.New(core),
				selfPID: tt.selfPID,
			}

			got := mv.handleValidationError(context.Background(), tt.peerID, tt.topic, nil, tt.err, time.Now())
			require.Equal(t, tt.wantResult, got)

			entries := logs.All()
			require.Len(t, entries, 1, "expected exactly one log entry")
			require.Equal(t, tt.wantLevel, entries[0].Level)
			require.Equal(t, tt.wantMsg, entries[0].Message)
			if tt.topic != "" {
				require.Equal(t, tt.topic, entries[0].ContextMap()["topic"],
					"topic threaded by the caller must be logged even with nil decodedMessage")
			}
		})
	}
}

// Right after this node's switch to the gossip message id v2, a peer can deliver once more a message
// it delivered before the switch: the seen cache holds the message's v1 id and the peer advertises its v2 id.
// For the Glamsterdam fork epoch a duplicate from the same peer is therefore ignored instead
// of rejected. Every other reject, and the time before and after, is unchanged.
func TestHandleValidationError_MsgIDSwitchGrace(t *testing.T) {
	const forkEpoch = phase0.Epoch(10)
	withFork := func(fork *networkconfig.GlamsterdamFork) *networkconfig.Network {
		beacon := *networkconfig.TestNetwork.Beacon
		beacon.GenesisTime = time.Unix(1_700_000_000, 0)
		ssv := *networkconfig.TestNetwork.SSV
		ssv.Forks.Glamsterdam = fork
		return &networkconfig.Network{Beacon: &beacon, SSV: &ssv}
	}
	scheduled := withFork(&networkconfig.GlamsterdamFork{Epoch: forkEpoch})
	unscheduled := withFork(nil)
	forkStart := scheduled.EpochStartTime(forkEpoch)
	slot, epoch := scheduled.SlotDuration, scheduled.EpochDuration()

	samePeerDuplicate := ErrDuplicatedMessage
	samePeerDuplicate.reject = true
	samePeerPartialSig := ErrTooManyPartialSigMessage
	samePeerPartialSig.reject = true

	tests := []struct {
		name   string
		netCfg *networkconfig.Network
		err    error
		at     time.Time
		want   pubsub.ValidationResult
	}{
		{"just before the fork", scheduled, samePeerDuplicate, forkStart.Add(-time.Nanosecond), pubsub.ValidationReject},
		{"the fork's first instant", scheduled, samePeerDuplicate, forkStart, pubsub.ValidationIgnore},
		{"the fork's second slot", scheduled, samePeerDuplicate, forkStart.Add(slot), pubsub.ValidationIgnore},
		{"the end of the fork epoch", scheduled, samePeerDuplicate, forkStart.Add(epoch - time.Nanosecond), pubsub.ValidationIgnore},
		{"the epoch after the fork", scheduled, samePeerDuplicate, forkStart.Add(epoch), pubsub.ValidationReject},
		{"partial signature duplicate", scheduled, samePeerPartialSig, forkStart, pubsub.ValidationIgnore},
		{"partial signature duplicate after the grace", scheduled, samePeerPartialSig, forkStart.Add(epoch), pubsub.ValidationReject},
		{"wrapped duplicate", scheduled, fmt.Errorf("validate: %w", samePeerDuplicate), forkStart, pubsub.ValidationIgnore},
		{"another reject during the grace", scheduled, ErrEmptyData, forkStart, pubsub.ValidationReject},
		{"another peer's duplicate is ignored as always", scheduled, ErrDuplicatedMessage, forkStart.Add(epoch), pubsub.ValidationIgnore},
		{"fork unscheduled", unscheduled, samePeerDuplicate, forkStart, pubsub.ValidationReject},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mv := &messageValidator{logger: zap.NewNop(), netCfg: tt.netCfg}
			got := mv.handleValidationError(context.Background(), peer.ID("other"), "", nil, tt.err, tt.at)
			require.Equal(t, tt.want, got)
		})
	}
}
