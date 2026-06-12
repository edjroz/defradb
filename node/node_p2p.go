// Copyright 2025 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

// P2P networking stack does not work in JS builds.
//
//go:build !js

package node

import (
	"context"
	"strings"
	"sync"

	"github.com/sourcenetwork/corekv"
	"github.com/sourcenetwork/go-p2p"
	"github.com/sourcenetwork/go-p2p/wifiaware"
	"github.com/sourcenetwork/immutable"

	"github.com/sourcenetwork/defradb/client/options"
	"github.com/sourcenetwork/defradb/event"
	"github.com/sourcenetwork/defradb/internal/datastore"
)

// forwardWifiAwareEvents republishes Wi-Fi Aware discovery events onto the
// DefraDB event bus, returning when the source channel closes. Status events
// bracket the stream: Running true on entry, false on exit.
func forwardWifiAwareEvents(bus event.Bus, events <-chan wifiaware.Event) {
	bus.Publish(event.NewMessage(event.WifiAwareStatusName, event.WifiAwareStatus{Running: true}))
	defer bus.Publish(event.NewMessage(event.WifiAwareStatusName, event.WifiAwareStatus{Running: false}))
	for ev := range events {
		addrs := make([]string, len(ev.Peer.Addrs))
		for i, addr := range ev.Peer.Addrs {
			addrs[i] = addr.String()
		}
		bus.Publish(event.NewMessage(event.WifiAwarePeerName, event.WifiAwarePeer{
			PeerID:    ev.Peer.ID.String(),
			Addresses: addrs,
			EventType: string(ev.Type),
		}))
	}
}

// wifiAwareEventSource is satisfied by *p2p.Peer when Wi-Fi Aware is enabled.
type wifiAwareEventSource interface {
	WifiAwareEvents() <-chan wifiaware.Event
}

// startWifiAwareForwarding spawns the discovery event forwarder. Must be
// called after the DB (and its event bus) is available.
func (n *Node) startWifiAwareForwarding() {
	src, ok := n.peer.(wifiAwareEventSource)
	if !ok || src.WifiAwareEvents() == nil {
		return
	}
	n.wifiAwareDone = make(chan struct{})
	go func() {
		defer close(n.wifiAwareDone)
		forwardWifiAwareEvents(n.DB.Events(), src.WifiAwareEvents())
	}()
}

var (
	wifiAwareBackendsMu sync.Mutex
	wifiAwareBackends   = map[string]wifiaware.ServiceFactory{}
)

// RegisterWifiAwareBackend makes a named Wi-Fi Aware discovery backend
// resolvable via the net.wifiawarebackends config (used by platform
// embedders, e.g. the Android bridge).
func RegisterWifiAwareBackend(name string, factory wifiaware.ServiceFactory) {
	wifiAwareBackendsMu.Lock()
	defer wifiAwareBackendsMu.Unlock()
	wifiAwareBackends[name] = factory
}

// usdCtrlPath maps a "usd" or "usd:<ifname>" backend name to the
// wpa_supplicant control socket path.
func usdCtrlPath(name string) string {
	if ifname, ok := strings.CutPrefix(name, "usd:"); ok {
		return "/var/run/wpa_supplicant/" + ifname
	}
	return "/var/run/wpa_supplicant/wlan0"
}

// resolveWifiAwareBackends maps backend names to a single ServiceFactory,
// combining several names with a Multi backend.
func resolveWifiAwareBackends(names []string) (wifiaware.ServiceFactory, error) {
	factories := make([]wifiaware.ServiceFactory, len(names))
	for i, name := range names {
		switch {
		case name == "mdns":
			factories[i] = wifiaware.MdnsFactory()
		case name == "usd" || strings.HasPrefix(name, "usd:"):
			factories[i] = wifiaware.UsdFactory(usdCtrlPath(name))
		default:
			wifiAwareBackendsMu.Lock()
			factory, ok := wifiAwareBackends[name]
			wifiAwareBackendsMu.Unlock()
			if !ok {
				return nil, NewErrUnknownWifiAwareBackend(name)
			}
			factories[i] = factory
		}
	}
	if len(factories) == 1 {
		return factories[0], nil
	}
	return wifiaware.MultiFactory(factories...), nil
}

// buildP2POpts translates node P2P options into go-p2p node options.
func buildP2POpts(opts *options.NodeP2POptions) ([]p2p.NodeOpt, error) {
	var p2pOpts []p2p.NodeOpt
	if len(opts.ListenAddresses) > 0 {
		p2pOpts = append(p2pOpts, p2p.WithListenAddresses(opts.ListenAddresses...))
	}
	if len(opts.BootstrapPeers) > 0 {
		p2pOpts = append(p2pOpts, p2p.WithBootstrapPeers(opts.BootstrapPeers...))
	}
	p2pOpts = append(p2pOpts, p2p.WithEnablePubSub(opts.EnablePubSub))
	if opts.EnableRelay {
		p2pOpts = append(p2pOpts, p2p.WithEnableRelay(true))
	}
	if opts.EnableClearBackoffOnRetry {
		p2pOpts = append(p2pOpts, p2p.WithClearBackoffOnRetry(true))
	}
	if len(opts.PrivateKey) > 0 {
		p2pOpts = append(p2pOpts, p2p.WithPrivateKey(opts.PrivateKey))
	}
	if opts.EnableWifiAware {
		p2pOpts = append(p2pOpts, p2p.WithEnableWifiAware(true))
		// A bare ["mdns"] (or nothing) keeps go-p2p's built-in mdns default.
		if len(opts.WifiAwareBackends) > 0 &&
			!(len(opts.WifiAwareBackends) == 1 && opts.WifiAwareBackends[0] == "mdns") {
			factory, err := resolveWifiAwareBackends(opts.WifiAwareBackends)
			if err != nil {
				return nil, err
			}
			p2pOpts = append(p2pOpts, p2p.WithWifiAwareFactory(factory))
		}
	}
	return p2pOpts, nil
}

func (n *Node) startP2P(ctx context.Context, store corekv.ReaderWriter, chunkSize immutable.Option[int]) error {
	if n.opts.DisableP2P {
		return nil
	}

	p2pOpts, err := buildP2POpts(&n.opts.P2P)
	if err != nil {
		return err
	}
	p2pOpts = append(p2pOpts, p2p.WithBlockstore(datastore.P2PBlockstoreFrom(store, chunkSize)))

	peer, err := p2p.NewPeer(ctx, p2pOpts...)
	if err != nil {
		return err
	}
	n.peer = peer
	return nil
}
