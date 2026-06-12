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

/*
#include <stdlib.h>
#include "defra_structs.h"
*/
import "C"

import (
	"context"
	"encoding/hex"
	"encoding/json"

	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/go-p2p/wifiaware"
)

// bridgeHolderFromPointer resolves the wifi-aware bridge for a node handle.
func bridgeHolderFromPointer(nodePtr C.uintptr_t) (*bridgeHolder, error) {
	n, err := getNodeFromPointer(nodePtr)
	if err != nil {
		return nil, err
	}
	holder, ok := bridgeHolders.Load(n)
	if !ok {
		return nil, ErrWifiAwareBridgeNotEnabled
	}
	return holder.(*bridgeHolder), nil
}

//export WifiAwareLocalInfo
func WifiAwareLocalInfo(nodePtr C.uintptr_t) C.Result {
	holder, err := bridgeHolderFromPointer(nodePtr)
	if err != nil {
		return returnC(returnGoC(1, err.Error(), ""))
	}
	n, err := getNodeFromPointer(nodePtr)
	if err != nil {
		return returnC(returnGoC(1, err.Error(), ""))
	}
	addrs, err := n.DB.PeerInfo(context.Background(), options.PeerInfo())
	if err != nil {
		return returnC(returnGoC(1, err.Error(), ""))
	}
	info, err := wifiAwareLocalInfoJSON(holder.bridge, addrs)
	if err != nil {
		return returnC(returnGoC(1, err.Error(), ""))
	}
	return returnC(returnGoC(0, "", info))
}

//export WifiAwareOnPeerFound
func WifiAwareOnPeerFound(nodePtr C.uintptr_t, peerID *C.char, ipv6 *C.char, zone *C.char, port C.int) C.Result {
	holder, err := bridgeHolderFromPointer(nodePtr)
	if err != nil {
		return returnC(returnGoC(1, err.Error(), ""))
	}
	addr, err := buildAwareMultiaddr(C.GoString(ipv6), C.GoString(zone), int(port))
	if err != nil {
		return returnC(returnGoC(1, err.Error(), ""))
	}
	if err := holder.onPeerFound(C.GoString(peerID), []string{addr}); err != nil {
		return returnC(returnGoC(1, err.Error(), ""))
	}
	return returnC(returnGoC(0, "", ""))
}

//export WifiAwareOnPeerLost
func WifiAwareOnPeerLost(nodePtr C.uintptr_t, peerID *C.char) C.Result {
	holder, err := bridgeHolderFromPointer(nodePtr)
	if err != nil {
		return returnC(returnGoC(1, err.Error(), ""))
	}
	if err := holder.onPeerLost(C.GoString(peerID)); err != nil {
		return returnC(returnGoC(1, err.Error(), ""))
	}
	return returnC(returnGoC(0, "", ""))
}

//export WifiAwareDecodeSSI
func WifiAwareDecodeSSI(ssiHex *C.char) C.Result {
	raw, err := hex.DecodeString(C.GoString(ssiHex))
	if err != nil {
		return returnC(returnGoC(1, err.Error(), ""))
	}
	ai, err := wifiaware.DecodeSSI(raw)
	if err != nil {
		return returnC(returnGoC(1, err.Error(), ""))
	}
	addrs := make([]string, len(ai.Addrs))
	for i, addr := range ai.Addrs {
		addrs[i] = addr.String()
	}
	out, err := json.Marshal(map[string]any{"peerID": ai.ID.String(), "addrs": addrs})
	if err != nil {
		return returnC(returnGoC(1, err.Error(), ""))
	}
	return returnC(returnGoC(0, "", string(out)))
}
