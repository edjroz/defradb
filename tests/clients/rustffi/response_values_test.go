// Vendored into defradb.rs. Canonical copy: tools/ffi-test/goclient/tests/clients/rustffi/response_values_test.go
// Materialised into the Go tree by `ffi-test materialise`; edits made there are overwritten.
//
// Origin: sourcenetwork/defradb @ jack/ffi-rust-compat 57fefc55 (imported 2026-08-21)
// Applies to: GO_COMPAT_COMMIT 13c46ec9 (crates/defra-version/src/lib.rs)
// Details: tools/ffi-test/goclient/README.md

// Copyright 2026 Democratized Data Foundation
//
// This file is part of the DefraDB test suite.
//
// The DefraDB test suite is licensed under either:
//
//   (1) GNU Affero General Public License v3
//   (2) Business Source License 1.1
//
// See tests/LICENSE for details.

//go:build rust_ffi

package rustffi

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client"
	"github.com/sourcenetwork/immutable"
)

func TestNormalizeCollectionDateTimesPreservesNullableElements(t *testing.T) {
	first := time.Date(2026, time.July, 30, 12, 0, 0, 0, time.UTC)
	second := first.Add(time.Hour)
	value := map[string]any{
		"times": []any{first, nil, second},
	}
	version := client.CollectionVersion{
		Fields: []client.CollectionFieldDescription{{
			Name: "times",
			Kind: client.FieldKind_NILLABLE_DATETIME_ARRAY,
		}},
	}

	normalizeCollectionDateTimes(value, version)

	require.Equal(t, []immutable.Option[time.Time]{
		immutable.Some(first),
		immutable.None[time.Time](),
		immutable.Some(second),
	}, value["times"])
}
