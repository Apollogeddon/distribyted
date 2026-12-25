package http

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Phones reach every page from the bottom tabs: the first four directly, the rest under More,
// which is marked when one of them is open.
func TestPhoneTabs(t *testing.T) {
	for _, active := range navItems {
		var b bytes.Buffer
		require.NoError(t, page("Test", active.Key).Render(t.Context(), &b))
		_, tabs, found := strings.Cut(b.String(), `<nav class="tabs"`)
		require.True(t, found)
		bar, sheet, found := strings.Cut(tabs, `<dialog id="more-dialog"`)
		require.True(t, found)

		for i, item := range navItems {
			link := `href="` + item.Href + `"`
			require.Equal(t, i < tabItems, strings.Contains(bar, link), "%s in the bar", item.Label)
			require.Equal(t, i >= tabItems, strings.Contains(sheet, link), "%s under More", item.Label)
		}
		require.Equal(t, underMore(active.Key), strings.Contains(bar, `class="nav-link current"`), active.Label)
		require.Equal(t, !underMore(active.Key), strings.Contains(bar, `aria-current="page"`), active.Label)
	}
}
