// SPDX-License-Identifier: GPL-3.0-or-later

package library

import (
	"testing"
	"time"
)

// A plugin may take two minutes for a call; queued work waits clearly longer.
func TestQueuedCallTimeout(t *testing.T) {
	t.Parallel()
	if got := (&searches{}).queuedAnswerWithin(); got < 4*time.Minute {
		t.Errorf("queued work gives a source only %s", got)
	}
}
