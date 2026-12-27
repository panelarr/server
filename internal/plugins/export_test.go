// SPDX-License-Identifier: GPL-3.0-or-later

package plugins

import "context"

// RunNetworkPush runs the push task's handler.
func (h *Host) RunNetworkPush(ctx context.Context) error {
	_, err := h.handleNetworkPush(ctx, nil)
	return err
}
