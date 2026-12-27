// SPDX-License-Identifier: GPL-3.0-or-later

// Package api holds the contract of the server's client API.
package api

import _ "embed"

// Spec is openapi.yaml, whole. The copy inside the generated code leaves
// out what isn't generated, so who may call what is read from here.
//
//go:embed openapi.yaml
var Spec []byte
