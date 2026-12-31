package spectest

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.uber.org/zap"

	protocoltesting "github.com/ssvlabs/ssv/protocol/v2/testing"
)

type MultiMsgProcessingSpecTest struct {
	Name  string
	Tests []*MsgProcessingSpecTest
	// Skipped are the cases the harness does not run.
	Skipped []skippedSubtest

	logger *zap.Logger
}

func (tests *MultiMsgProcessingSpecTest) TestName() string {
	return tests.Name
}

func (tests *MultiMsgProcessingSpecTest) Run(t *testing.T) {
	tests.logger = protocoltesting.SpectestLogger(t)
	tests.overrideStateComparison(t)

	for _, test := range tests.Tests {
		t.Run(test.TestName(), func(t *testing.T) {
			test.ParentName = tests.Name
			test.RunAsPartOfMultiTest(t, tests.logger)
		})
	}
	reportSkippedSubtests(t, tests.Skipped, len(tests.Tests))
}

// overrideStateComparison overrides the post state comparison for all tests in the multi test
func (tests *MultiMsgProcessingSpecTest) overrideStateComparison(t *testing.T) {
	testsName := strings.ReplaceAll(tests.TestName(), " ", "_")
	for _, test := range tests.Tests {
		path := filepath.Join(testsName, test.TestName())
		testType := reflect.TypeFor[*MultiMsgProcessingSpecTest]().String()
		testType = strings.Replace(testType, "spectest.", "tests.", 1)
		overrideStateComparison(t, test, path, testType)
	}
}
