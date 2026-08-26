// Vendored into defradb.rs. Canonical copy: tools/ffi-test/goclient/tests/state/identity_rust_js.go
// Materialised into the Go tree by `ffi-test materialise`; edits made there are overwritten.
//
// Origin: sourcenetwork/defradb @ jack/ffi-rust-compat 57fefc55 (imported 2026-08-21)
// Applies to: GO_COMPAT_COMMIT 13c46ec9 (crates/defra-version/src/lib.rs)
// Details: tools/ffi-test/goclient/README.md

// Copyright 2025 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package state

import (
	acpIdentity "github.com/sourcenetwork/defradb/acp/identity"
)

// registerIdentityIfNeeded is a no-op on js/wasm since the Rust FFI client
// is not available in that environment.
func registerIdentityIfNeeded(_ *State, _ acpIdentity.Identity) {}
