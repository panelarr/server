// SPDX-License-Identifier: GPL-3.0-or-later

package mcp

import (
	"testing"

	"github.com/panelarr/server/internal/api/apigen"
)

func TestCheckAgainByWhatIsLeft(t *testing.T) {
	t.Parallel()
	wait := func(state apigen.ImportState, done, total int) int {
		in := apigen.Import{State: state, Progress: apigen.ImportProgress{Done: done, Total: total}}
		return (&API{}).importInfo(in).CheckAgainIn
	}
	for _, c := range []struct {
		state       apigen.ImportState
		done, total int
		want        int
	}{
		{apigen.ImportStatePreviewing, 0, 20, 5},
		{apigen.ImportStatePreviewing, 0, 300, 30},
		{apigen.ImportStatePreviewing, 0, 5000, 60},
		{apigen.ImportStateApplying, 4900, 5000, 10},
		{apigen.ImportStatePreview, 300, 300, 0},
		{apigen.ImportStateDone, 300, 300, 0},
	} {
		if got := wait(c.state, c.done, c.total); got != c.want {
			t.Errorf("%s %d/%d: %d, want %d", c.state, c.done, c.total, got, c.want)
		}
	}
}
