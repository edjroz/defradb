// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

//go:build !js

package node

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/sourcenetwork/go-p2p"
	"github.com/sourcenetwork/go-p2p/wifiaware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/event"
)

func TestBuildP2POpts_WifiAware(t *testing.T) {
	opts := options.NodeP2POptions{EnableWifiAware: true}

	applied := p2p.DefaultOptions()
	p2pOpts, err := buildP2POpts(&opts)
	require.NoError(t, err)
	for _, opt := range p2pOpts {
		opt(applied)
	}

	assert.True(t, applied.EnableWifiAware)
}

// receiveMessage waits for a bus message or fails the test on timeout.
func receiveMessage(t *testing.T, sub event.Subscription) event.Message {
	t.Helper()
	select {
	case msg := <-sub.Message():
		return msg
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for bus message")
		return event.Message{}
	}
}

func TestForwardWifiAwareEvents_PublishesPeerFound(t *testing.T) {
	bus := event.NewChannelBus(16, 16)
	defer bus.Close()
	sub, err := bus.Subscribe(event.WifiAwarePeerName)
	require.NoError(t, err)

	events := make(chan wifiaware.Event, 1)
	done := make(chan struct{})
	go func() {
		forwardWifiAwareEvents(bus, events)
		close(done)
	}()

	addr := ma.StringCast("/ip4/192.168.1.5/tcp/9171")
	events <- wifiaware.Event{
		Type: wifiaware.PeerFound,
		Peer: peer.AddrInfo{ID: peer.ID("peer-x"), Addrs: []ma.Multiaddr{addr}},
	}

	msg := receiveMessage(t, sub)
	data, ok := msg.Data.(event.WifiAwarePeer)
	require.True(t, ok, "expected WifiAwarePeer payload, got %T", msg.Data)
	assert.Equal(t, "FOUND", data.EventType)
	assert.Equal(t, peer.ID("peer-x").String(), data.PeerID)
	assert.Equal(t, []string{addr.String()}, data.Addresses)

	close(events)
	<-done
}

func TestForwardWifiAwareEvents_PublishesStatusOnStartAndClose(t *testing.T) {
	bus := event.NewChannelBus(16, 16)
	defer bus.Close()
	sub, err := bus.Subscribe(event.WifiAwareStatusName)
	require.NoError(t, err)

	events := make(chan wifiaware.Event)
	done := make(chan struct{})
	go func() {
		forwardWifiAwareEvents(bus, events)
		close(done)
	}()

	msg := receiveMessage(t, sub)
	status, ok := msg.Data.(event.WifiAwareStatus)
	require.True(t, ok, "expected WifiAwareStatus payload, got %T", msg.Data)
	assert.True(t, status.Running)

	close(events)
	msg = receiveMessage(t, sub)
	status, ok = msg.Data.(event.WifiAwareStatus)
	require.True(t, ok, "expected WifiAwareStatus payload, got %T", msg.Data)
	assert.False(t, status.Running)

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("forwarder did not exit after source channel closed")
	}
}

func TestForwardWifiAwareEvents_PublishesPeerLost(t *testing.T) {
	bus := event.NewChannelBus(16, 16)
	defer bus.Close()
	sub, err := bus.Subscribe(event.WifiAwarePeerName)
	require.NoError(t, err)

	events := make(chan wifiaware.Event, 1)
	go forwardWifiAwareEvents(bus, events)

	events <- wifiaware.Event{
		Type: wifiaware.PeerLost,
		Peer: peer.AddrInfo{ID: peer.ID("peer-x")},
	}

	msg := receiveMessage(t, sub)
	data, ok := msg.Data.(event.WifiAwarePeer)
	require.True(t, ok, "expected WifiAwarePeer payload, got %T", msg.Data)
	assert.Equal(t, "LOST", data.EventType)

	close(events)
}

func TestResolveWifiAwareBackends_UnknownName_Error(t *testing.T) {
	_, err := resolveWifiAwareBackends([]string{"nope"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "nope")
}

func TestResolveWifiAwareBackends_UsdInterfaceSyntax(t *testing.T) {
	require.Equal(t, "/var/run/wpa_supplicant/wlan0", usdCtrlPath("usd"))
	require.Equal(t, "/var/run/wpa_supplicant/wlan1", usdCtrlPath("usd:wlan1"))
}

func TestResolveWifiAwareBackends_RegisteredBackend(t *testing.T) {
	medium := wifiaware.NewMedium()
	RegisterWifiAwareBackend("test-fake", medium.Factory())

	factory, err := resolveWifiAwareBackends([]string{"test-fake"})
	require.NoError(t, err)
	require.NotNil(t, factory)
}

func TestBuildP2POpts_WifiAwareBackends_NonDefault_SetsFactory(t *testing.T) {
	medium := wifiaware.NewMedium()
	RegisterWifiAwareBackend("test-fake-2", medium.Factory())

	apply := func(backends []string) *p2p.Options {
		opts := options.NodeP2POptions{EnableWifiAware: true, WifiAwareBackends: backends}
		applied := p2p.DefaultOptions()
		p2pOpts, err := buildP2POpts(&opts)
		require.NoError(t, err)
		for _, opt := range p2pOpts {
			opt(applied)
		}
		return applied
	}

	require.True(t, apply([]string{"test-fake-2"}).WifiAwareFactory.HasValue(),
		"non-default backend list should inject a factory")
	require.False(t, apply([]string{"mdns"}).WifiAwareFactory.HasValue(),
		"plain mdns keeps go-p2p's built-in default")
	require.False(t, apply(nil).WifiAwareFactory.HasValue(),
		"empty backend list keeps go-p2p's built-in default")
}

func TestNode_Start_WithWifiAware_ForwardsEvents(t *testing.T) {
	ctx := context.Background()
	n, err := New(ctx,
		options.Node().
			SetDisableAPI(true).
			P2P().
			SetListenAddresses("/ip4/127.0.0.1/tcp/0").
			SetEnableWifiAware(true).
			Node().
			Store().SetPath(t.TempDir()).
			Node(),
	)
	require.NoError(t, err)
	require.NoError(t, n.Start(ctx))

	// Whether the subscriber catches the initial Running:true depends on
	// goroutine scheduling (covered deterministically by the forwarder unit
	// tests). The lifecycle guarantee asserted here is the terminal state:
	// closing the node terminates the forwarder, which publishes
	// Running:false before the bus shuts down.
	sub, err := n.DB.Events().Subscribe(event.WifiAwareStatusName)
	require.NoError(t, err)

	require.NoError(t, n.Close(ctx))

	for {
		msg := receiveMessage(t, sub)
		status, ok := msg.Data.(event.WifiAwareStatus)
		require.True(t, ok, "expected WifiAwareStatus payload, got %T", msg.Data)
		if !status.Running {
			return
		}
	}
}

// startWifiAwareNode starts a full node with wifi-aware discovery enabled.
func startWifiAwareNode(t *testing.T, ctx context.Context) *Node {
	t.Helper()
	n, err := New(ctx,
		options.Node().
			SetDisableAPI(true).
			P2P().
			SetListenAddresses("/ip4/127.0.0.1/tcp/0").
			SetEnableWifiAware(true).
			Node().
			Store().SetPath(t.TempDir()).
			Node(),
	)
	require.NoError(t, err)
	require.NoError(t, n.Start(ctx))
	t.Cleanup(func() { _ = n.Close(ctx) })
	return n
}

// nodeHasActivePeer reports whether the node has an active connection to the
// peer with the given ID.
func nodeHasActivePeer(t *testing.T, n *Node, id string) bool {
	t.Helper()
	addrs, err := n.peer.ActivePeers()
	require.NoError(t, err)
	for _, addr := range addrs {
		if strings.Contains(addr, id) {
			return true
		}
	}
	return false
}

func TestWifiAware_TwoNodes_DiscoverAndConnect(t *testing.T) {
	if os.Getenv("DEFRA_TEST_WIFI_AWARE") == "" {
		t.Skip("requires mDNS multicast; set DEFRA_TEST_WIFI_AWARE=1")
	}
	ctx := context.Background()
	n1 := startWifiAwareNode(t, ctx)
	n2 := startWifiAwareNode(t, ctx)

	id1 := n1.peer.ID()
	id2 := n2.peer.ID()

	// No bootstrap peers were configured: any connection between the two
	// nodes can only come from wifi-aware discovery.
	require.Eventually(t, func() bool {
		return nodeHasActivePeer(t, n1, id2) && nodeHasActivePeer(t, n2, id1)
	}, 15*time.Second, 100*time.Millisecond, "nodes should discover and connect via wifi-aware")
}

func TestBuildP2POpts_WifiAwareDisabledByDefault(t *testing.T) {
	opts := options.NodeP2POptions{}

	applied := p2p.DefaultOptions()
	p2pOpts, err := buildP2POpts(&opts)
	require.NoError(t, err)
	for _, opt := range p2pOpts {
		opt(applied)
	}

	assert.False(t, applied.EnableWifiAware)
}
