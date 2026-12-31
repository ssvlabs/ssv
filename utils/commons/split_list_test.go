package commons

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSplitList(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"a", []string{"a"}},
		{"b;a", []string{"b", "a"}},      // in the order given
		{" a ; b\n", []string{"a", "b"}}, // spaces around an entry
		{";a;; ;b;", []string{"a", "b"}}, // empty entries
		{"", nil},
		{" ; ", nil},
	} {
		require.Equal(t, tc.want, SplitList(tc.in), "input %q", tc.in)
	}
}
