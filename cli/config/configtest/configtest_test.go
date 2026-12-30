package configtest

import (
	"fmt"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// The real configs pass every check, so these tests feed the checks configs that must fail them.

func TestAssertDefaultsComplete(t *testing.T) {
	cfg := &struct {
		Seeded   string `yaml:"Seeded" env:"SEEDED"`
		Zero     int    `yaml:"Zero" env:"ZERO"`
		Required string `yaml:"Required" env:"REQUIRED" env-required:"true"`
	}{Seeded: "seeded"}

	AssertDefaultsComplete(t, cfg, []string{"Zero"})

	// One run reports every problem.
	failures := failuresOf(t, func(t testing.TB) { AssertDefaultsComplete(t, cfg, []string{"Seeded", "Removed"}) })
	require.Len(t, failures, 3)
	require.Contains(t, failures[0], "Zero (ZERO) is zero after ApplyDefaults")
	require.Contains(t, failures[1], `entry "Seeded" now has a default`)
	require.Contains(t, failures[2], `stale intentionallyZero entry "Removed"`)
}

func TestAssertEnvNamesGolden(t *testing.T) {
	type cfg struct {
		A string `yaml:"A" env:"A"`
	}
	type renamed struct {
		A string `yaml:"A" env:"A_TYPO"`
	}
	golden := filepath.Join(t.TempDir(), "golden.json")

	t.Setenv("UPDATE_GOLDEN", "1")
	AssertEnvNamesGolden(t, golden, &cfg{})

	t.Setenv("UPDATE_GOLDEN", "")
	AssertEnvNamesGolden(t, golden, &cfg{})
	failures := failuresOf(t, func(t testing.TB) { AssertEnvNamesGolden(t, golden, &renamed{}) })
	require.Len(t, failures, 1)
	require.Contains(t, failures[0], "A_TYPO")
}

// Regenerating must fail as well, or it would write a golden that is missing a field.
func TestGoldens_repeatedYAMLPath(t *testing.T) {
	type section struct {
		A string `env:"A"`
		B string `env:"B"`
	}
	type cfg struct {
		Section section `yaml:"section"`
	}
	golden := filepath.Join(t.TempDir(), "golden.json")

	t.Setenv("UPDATE_GOLDEN", "1")
	for _, check := range []func(testing.TB, string, any){AssertDefaultsGolden, AssertEnvNamesGolden} {
		failures := failuresOf(t, func(t testing.TB) { check(t, golden, &cfg{}) })
		require.Len(t, failures, 1)
		require.Contains(t, failures[0], `B has the same YAML path as another env-backed field: "section"`)
		require.NoFileExists(t, golden)
	}
}

func TestAssertEnvNamesMatchCleanenv(t *testing.T) {
	type section struct {
		A string `yaml:"A" env:"A"`
	}
	type prefixed struct {
		Section section `yaml:"section" env-prefix:"SECTION_"`
	}
	type untaggedSection struct {
		Section section
	}
	type aliased struct {
		A string `yaml:"A" env:"A,B"`
	}

	AssertEnvNamesMatchCleanenv(t, &prefixed{})
	for _, cfg := range []any{&untaggedSection{}, &aliased{}} {
		require.Lenf(t, failuresOf(t, func(t testing.TB) { AssertEnvNamesMatchCleanenv(t, cfg) }), 1, "%T", cfg)
	}
}

// One run reports every problem.
func TestAssertFieldsWellFormed(t *testing.T) {
	type cfg struct {
		A string `yaml:"A" env:"SAME"`
		B string `yaml:"B" env:"SAME" env-description:"b"`
	}

	failures := failuresOf(t, func(t testing.TB) { AssertFieldsWellFormed(t, &cfg{}) })
	require.Len(t, failures, 2)
	require.Contains(t, failures[0], "A has no env-description")
	require.Contains(t, failures[1], "env var SAME is shared by A and B")
}

// failuresOf returns the failures check reports. It runs check in a goroutine of its own, for FailNow
// to end.
func failuresOf(t *testing.T, check func(t testing.TB)) []string {
	r := &failureRecorder{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		check(r)
	}()
	<-done
	return r.failures
}

// failureRecorder is a testing.TB that records failures instead of failing the test.
type failureRecorder struct {
	testing.TB
	failures []string
}

func (r *failureRecorder) Errorf(format string, args ...any) {
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}

func (r *failureRecorder) FailNow() { runtime.Goexit() }
