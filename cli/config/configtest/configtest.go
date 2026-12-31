// Package configtest holds the checks that the tests of cli/operator and cli/bootnode run on their
// config structs.
package configtest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ilyakaznacheev/cleanenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	globalcfg "github.com/ssvlabs/ssv/cli/config"
)

// AssertDefaultsGolden compares the default of every env-backed field with the golden file. The
// caller applies the defaults to cfg first.
func AssertDefaultsGolden(t testing.TB, goldenPath string, cfg any) {
	t.Helper()
	assertGolden(t, goldenPath, cfg, func(d globalcfg.FieldDoc) string { return d.Default })
}

// AssertDefaultsComplete checks that every env-backed field is non-zero, except the YAML paths in
// intentionallyZero, which must all still exist and be zero. The caller applies the defaults to cfg
// first.
//
// The golden can't do this, since regenerating it accepts any zero. Here a new field without a
// default, or a section whose ApplyDefaults isn't wired into the root, forces a deliberate choice:
// seed the default, or declare the zero intentional. env-required fields are exempt, as cleanenv
// enforces those.
func AssertDefaultsComplete(t testing.TB, cfg any, intentionallyZero []string) {
	t.Helper()

	zeroRendering := map[string]bool{"": true, "0": true, "false": true, "0s": true}
	zeroByPath := map[string]bool{}
	for _, d := range envFields(cfg) {
		isZero := !d.Required && zeroRendering[d.Default]
		zeroByPath[d.YAMLPath] = isZero
		if isZero {
			assert.Truef(t, slices.Contains(intentionallyZero, d.YAMLPath),
				"%s (%s) is zero after ApplyDefaults and not declared intentional — seed its default in the "+
					"relevant ApplyDefaults, or add it to intentionallyZero with a rationale", d.YAMLPath, d.EnvName)
		}
	}

	for _, p := range intentionallyZero {
		isZero, ok := zeroByPath[p]
		if assert.Truef(t, ok, "stale intentionallyZero entry %q — field renamed or removed", p) {
			assert.Truef(t, isZero, "intentionallyZero entry %q now has a default — remove it from the list", p)
		}
	}
}

// AssertEnvNamesGolden compares the env var name of every env-backed field with the golden file. The
// names otherwise live only in struct tags, so a typo or rename there would silently stop an
// operator's env var from applying, and a test that reads the name back from the tag would read the
// typo too.
//
// It guards existing names only: a typo in a new field's tag goes into the golden with the regen, so
// the golden diff is where it has to be caught.
func AssertEnvNamesGolden(t testing.TB, goldenPath string, cfg any) {
	t.Helper()
	assertGolden(t, goldenPath, cfg, func(d globalcfg.FieldDoc) string { return d.EnvName })
}

// AssertEnvNamesMatchCleanenv checks that the names AssertEnvNamesGolden pins are the ones cleanenv
// reads. globalcfg.Describe works them out on its own, so the two can disagree: it skips a nested
// struct without a yaml tag, for example, and takes an `env:"A,B"` alias list for one name.
func AssertEnvNamesMatchCleanenv(t testing.TB, cfg any) {
	t.Helper()

	fields := envFields(cfg)
	described := make([]string, 0, len(fields))
	for _, d := range fields {
		described = append(described, d.EnvName)
	}
	assert.ElementsMatch(t, cleanenvNames(t, cfg), described)
}

// AssertFieldsWellFormed checks that no two fields share an env var (cleanenv would set both from
// it), and that every env-backed field has an env-description (--help and the generated config docs
// print it).
func AssertFieldsWellFormed(t testing.TB, cfg any) {
	t.Helper()

	fieldByEnv := map[string]string{}
	for _, d := range envFields(cfg) {
		if other, dup := fieldByEnv[d.EnvName]; dup {
			t.Errorf("env var %s is shared by %s and %s", d.EnvName, other, d.YAMLPath)
		}
		fieldByEnv[d.EnvName] = d.YAMLPath
		assert.NotEmptyf(t, d.Description, "%s has no env-description", d.YAMLPath)
	}
}

// assertGolden compares one column of cfg's env-backed fields, keyed by YAML path, with the golden
// file, or rewrites the file when UPDATE_GOLDEN is set.
func assertGolden(t testing.TB, goldenPath string, cfg any, column func(globalcfg.FieldDoc) string) {
	t.Helper()

	snapshot := map[string]string{}
	for _, d := range envFields(cfg) {
		// A repeated key would silently drop the earlier field from the golden.
		_, taken := snapshot[d.YAMLPath]
		require.Falsef(t, taken, "%s has the same YAML path as another env-backed field: %q (missing yaml tag?)",
			d.EnvName, d.YAMLPath)
		snapshot[d.YAMLPath] = column(d)
	}
	data, err := json.MarshalIndent(snapshot, "", "  ")
	require.NoError(t, err)
	data = append(data, '\n')

	if os.Getenv("UPDATE_GOLDEN") != "" {
		require.NoError(t, os.MkdirAll(filepath.Dir(goldenPath), 0o750))
		require.NoError(t, os.WriteFile(goldenPath, data, 0o600))
		t.Logf("wrote golden %s", goldenPath)
		return
	}

	want, err := os.ReadFile(filepath.Clean(goldenPath))
	require.NoError(t, err, "missing golden file; regenerate with UPDATE_GOLDEN=1")
	require.JSONEq(t, string(want), string(data))
}

// envFields describes cfg's env-backed fields, leaving out the nested-struct container rows.
func envFields(cfg any) []globalcfg.FieldDoc {
	return slices.DeleteFunc(globalcfg.Describe(cfg), func(d globalcfg.FieldDoc) bool { return d.EnvName == "" })
}

// cleanenvNames lists the env vars cleanenv reads for cfg. cleanenv doesn't export its field
// metadata, so the names are parsed out of its help text, where each variable is a two-space
// indented "NAME kind" line.
func cleanenvNames(t testing.TB, cfg any) []string {
	t.Helper()

	help, err := cleanenv.GetDescription(cfg, nil)
	require.NoError(t, err)

	var names []string
	for _, line := range strings.Split(help, "\n") {
		if strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   ") {
			names = append(names, strings.Fields(line)[0])
		}
	}
	require.NotEmpty(t, names)
	return names
}
