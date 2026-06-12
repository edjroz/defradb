// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package cbindings

import (
	"github.com/sourcenetwork/defradb/errors"
)

// ErrWifiAwareBridgeNotEnabled is returned by the WifiAware* exports when the
// node was not created with the "bridge" backend.
var ErrWifiAwareBridgeNotEnabled = errors.New("wifi-aware bridge backend is not enabled on this node")
