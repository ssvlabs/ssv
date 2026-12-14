package spectest

import (
	"context"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectests "github.com/ssvlabs/ssv-spec/qbft/spectest/tests"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	spectestingutils "github.com/ssvlabs/ssv-spec/types/testingutils"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/protocol/v2/qbft/roundtimer"
	"github.com/ssvlabs/ssv/protocol/v2/ssv"
	"github.com/ssvlabs/ssv/protocol/v2/ssv/runner"
	protocoltesting "github.com/ssvlabs/ssv/protocol/v2/testing"
)

type StartNewRunnerDutySpecTest struct {
	Name                    string
	Runner                  runner.Runner
	Duty                    spectypes.Duty
	Threshold               uint64
	PostDutyRunnerStateRoot string
	PostDutyRunnerState     spectypes.Root `json:"-"` // Field is ignored by encoding/json
	OutputMessages          []*spectypes.PartialSignatureMessages
	ExpectedErrorCode       int
}

func (test *StartNewRunnerDutySpecTest) TestName() string {
	return test.Name
}

// overrideStateComparison overrides the state comparison to compare the runner state
func (test *StartNewRunnerDutySpecTest) overrideStateComparison(t *testing.T) {
	testType := reflect.TypeFor[*StartNewRunnerDutySpecTest]().String()
	testType = strings.Replace(testType, "spectest.", "newduty.", 1)
	overrideStateComparisonForStartNewRunnerDutySpecTest(t, test, test.Name, testType)
}

func (test *StartNewRunnerDutySpecTest) RunAsPartOfMultiTest(t *testing.T, logger *zap.Logger) {
	err := test.runPreTesting(logger)
	spectests.AssertErrorCode(t, adjustExpectedErrorCode(test.ExpectedErrorCode), err)

	// test output message
	broadcastedSignedMsgs := test.Runner.GetNetwork().(*protocoltesting.TestingNetwork).BroadcastedMsgs
	broadcastedMsgs := spectestingutils.ConvertBroadcastedMessagesToSSVMessages(broadcastedSignedMsgs)
	if len(broadcastedMsgs) > 0 {
		index := 0
		for _, msg := range broadcastedMsgs {
			if msg.MsgType != spectypes.SSVPartialSignatureMsgType {
				continue
			}

			msg1 := &spectypes.PartialSignatureMessages{}
			require.NoError(t, msg1.Decode(msg.Data))
			msg2 := test.OutputMessages[index]
			require.Len(t, msg1.Messages, len(msg2.Messages))

			// messages are not guaranteed to be in order so we map them and then test all roots to be equal
			roots := make(map[string]string)
			for i, partialSigMsg2 := range msg2.Messages {
				r2, err := partialSigMsg2.GetRoot()
				require.NoError(t, err)
				if _, found := roots[hex.EncodeToString(r2[:])]; !found {
					roots[hex.EncodeToString(r2[:])] = ""
				} else {
					roots[hex.EncodeToString(r2[:])] = hex.EncodeToString(r2[:])
				}

				partialSigMsg1 := msg1.Messages[i]
				r1, err := partialSigMsg1.GetRoot()
				require.NoError(t, err)

				if _, found := roots[hex.EncodeToString(r1[:])]; !found {
					roots[hex.EncodeToString(r1[:])] = ""
				} else {
					roots[hex.EncodeToString(r1[:])] = hex.EncodeToString(r1[:])
				}
			}
			for k, v := range roots {
				require.EqualValues(t, k, v, "missing output msg")
			}

			index++
		}

		require.Len(t, test.OutputMessages, index)
	}

	switch r := test.Runner.(type) {
	case *runner.CommitteeRunner:
		for _, inst := range r.QBFTController.RecentInstances {
			inst.ValueChecker = protocoltesting.TestingValueChecker{}
		}
		if r.HasStartedQBFTInstance() {
			r.State.RunningInstance.ValueChecker = protocoltesting.TestingValueChecker{}
		}
	case *runner.AggregatorRunner:
		for _, inst := range r.QBFTController.RecentInstances {
			inst.ValueChecker = protocoltesting.TestingValueChecker{}
		}
		if r.HasStartedQBFTInstance() {
			r.State.RunningInstance.ValueChecker = protocoltesting.TestingValueChecker{}
		}
	case *runner.ProposerRunner:
		for _, inst := range r.QBFTController.RecentInstances {
			inst.ValueChecker = protocoltesting.TestingValueChecker{}
		}
		if r.HasStartedQBFTInstance() {
			r.State.RunningInstance.ValueChecker = protocoltesting.TestingValueChecker{}
		}
	case *runner.SyncCommitteeAggregatorRunner:
		for _, inst := range r.QBFTController.RecentInstances {
			inst.ValueChecker = protocoltesting.TestingValueChecker{}
		}
		if r.HasStartedQBFTInstance() {
			r.State.RunningInstance.ValueChecker = protocoltesting.TestingValueChecker{}
		}
	}

	// post root
	postRoot, err := test.Runner.GetRoot()
	require.NoError(t, err)

	if test.PostDutyRunnerStateRoot != hex.EncodeToString(postRoot[:]) {
		diff := dumpState(t, test.Name, test.Runner, test.PostDutyRunnerState)
		require.EqualValues(t, test.PostDutyRunnerStateRoot, hex.EncodeToString(postRoot[:]), fmt.Sprintf("post runner state not equal\n%s\n", diff))
	}
}

func (test *StartNewRunnerDutySpecTest) Run(t *testing.T, logger *zap.Logger) {
	test.overrideStateComparison(t)
	test.RunAsPartOfMultiTest(t, logger)
}

type MultiStartNewRunnerDutySpecTest struct {
	Name  string
	Tests []*StartNewRunnerDutySpecTest
	// Skipped are the cases the harness does not run.
	Skipped []skippedSubtest
}

func (tests *MultiStartNewRunnerDutySpecTest) TestName() string {
	return tests.Name
}

func (tests *MultiStartNewRunnerDutySpecTest) Run(t *testing.T, logger *zap.Logger) {
	tests.overrideStateComparison(t)

	for _, test := range tests.Tests {
		t.Run(test.TestName(), func(t *testing.T) {
			test.RunAsPartOfMultiTest(t, logger)
		})
	}
	reportSkippedSubtests(t, tests.Skipped, len(tests.Tests))
}

// overrideStateComparison overrides the post state comparison for all tests in the multi test
func (tests *MultiStartNewRunnerDutySpecTest) overrideStateComparison(t *testing.T) {
	testsName := strings.ReplaceAll(tests.TestName(), " ", "_")
	for _, test := range tests.Tests {
		path := filepath.Join(testsName, test.TestName())
		testType := reflect.TypeFor[*MultiStartNewRunnerDutySpecTest]().String()
		testType = strings.Replace(testType, "spectest.", "newduty.", 1)
		overrideStateComparisonForStartNewRunnerDutySpecTest(t, test, path, testType)
	}
}

func overrideStateComparisonForStartNewRunnerDutySpecTest(t *testing.T, test *StartNewRunnerDutySpecTest, name string, testType string) {
	r := runnerForTest(t, test.Runner, name, testType)

	test.PostDutyRunnerState = r

	root, err := r.GetRoot()
	require.NoError(t, err)

	test.PostDutyRunnerStateRoot = hex.EncodeToString(root[:])
}

func (test *StartNewRunnerDutySpecTest) runPreTesting(logger *zap.Logger) error {
	test.Runner.SetQBFTRoundTimerF(func(_ context.Context, _ *zap.Logger, _ phase0.Slot) ssv.QBFTRoundTimer {
		return roundtimer.NewTestingTimer()
	})
	return test.Runner.StartNewDuty(context.TODO(), logger, test.Duty, test.Threshold)
}
