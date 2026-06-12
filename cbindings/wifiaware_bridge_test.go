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
	"context"
	"encoding/json"
	"testing"

	"github.com/libp2p/go-libp2p"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWifiAwareBridge_StartPublish_UpdatesStateAndGeneration(t *testing.T) {
	b := &cBridge{}

	require.NoError(t, b.StartPublish("svc", []byte{1, 2}))
	require.NoError(t, b.StartSubscribe("svc"))
	name, ssi, gen, running := b.snapshot()
	assert.Equal(t, "svc", name)
	assert.Equal(t, []byte{1, 2}, ssi)
	assert.Equal(t, uint64(1), gen)
	assert.True(t, running)

	require.NoError(t, b.Stop())
	_, _, _, running = b.snapshot()
	assert.False(t, running)

	// A backend restart republished: the platform detects it via generation.
	require.NoError(t, b.StartPublish("svc", []byte{3}))
	_, ssi, gen, running = b.snapshot()
	assert.Equal(t, []byte{3}, ssi)
	assert.Equal(t, uint64(2), gen)
	assert.True(t, running)
}

func TestBuildAwareMultiaddr_Ip6Zone(t *testing.T) {
	addr, err := buildAwareMultiaddr("fe80::1", "aware_data0", 4001)
	require.NoError(t, err)
	assert.Equal(t, "/ip6zone/aware_data0/ip6/fe80::1/tcp/4001", addr)

	addr, err = buildAwareMultiaddr("fe80::1", "", 4001)
	require.NoError(t, err)
	assert.Equal(t, "/ip6/fe80::1/tcp/4001", addr)

	_, err = buildAwareMultiaddr("not-an-ip", "", 4001)
	require.Error(t, err)
}

func TestWifiAwareBridge_LocalInfoJSON(t *testing.T) {
	b := &cBridge{}
	require.NoError(t, b.StartPublish("svc", []byte{0x01, 0x02}))

	raw, err := wifiAwareLocalInfoJSON(b, []string{"/ip4/127.0.0.1/tcp/9171/p2p/12D3KooWtest"})
	require.NoError(t, err)

	var info struct {
		ServiceName string `json:"serviceName"`
		SSIHex      string `json:"ssiHex"`
		Port        int    `json:"port"`
		Generation  uint64 `json:"generation"`
		Running     bool   `json:"running"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &info))
	assert.Equal(t, "svc", info.ServiceName)
	assert.Equal(t, "0102", info.SSIHex)
	assert.Equal(t, 9171, info.Port)
	assert.Equal(t, uint64(1), info.Generation)
	assert.True(t, info.Running)
}

func TestWifiAwareBridge_HolderFactory_RecordsCurrentService(t *testing.T) {
	ctx := context.Background()
	h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Close() })

	holder := newBridgeHolder()
	factory := holder.factory()

	first, err := factory(h, "svc")
	require.NoError(t, err)
	require.NoError(t, first.Start(ctx))

	// Simulate a backend restart: a second service over the same bridge.
	second, err := factory(h, "svc")
	require.NoError(t, err)
	require.NoError(t, second.Start(ctx))
	t.Cleanup(func() { _ = second.Stop() })

	// Callbacks must route to the latest service.
	remote, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = remote.Close() })
	require.NoError(t, holder.onPeerFound(remote.ID().String(), []string{"/ip4/127.0.0.1/tcp/4001"}))

	select {
	case ev := <-second.Events():
		assert.Equal(t, remote.ID(), ev.Peer.ID)
	default:
		t.Fatal("event should have been delivered to the latest service")
	}
}
