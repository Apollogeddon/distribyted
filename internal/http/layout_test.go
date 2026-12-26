package http

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Every page marks its place in the bottom tabs, and one that shares its place leads to the
// others there, so each is at most two taps away.
func TestPhoneTabs(t *testing.T) {
	for _, item := range navItems {
		for _, active := range item.Pages {
			var b bytes.Buffer
			require.NoError(t, page("Test", active.Key).Render(t.Context(), &b))
			_, tabs, found := strings.Cut(b.String(), `<nav class="tabs"`)
			require.True(t, found)
			for _, other := range navItems {
				require.Contains(t, tabs, `href="`+other.Pages[0].Href+`"`)
			}
			require.Equal(t, 1, strings.Count(tabs, `aria-current="page"`), active.Label)

			b.Reset()
			require.NoError(t, subnav(active.Key).Render(t.Context(), &b))
			if len(item.Pages) == 1 {
				require.Empty(t, b.String())
				continue
			}
			for _, p := range item.Pages {
				require.Contains(t, b.String(), `href="`+p.Href+`"`)
			}
			require.Equal(t, 1, strings.Count(b.String(), `aria-current="page"`), active.Label)
		}
	}
}
