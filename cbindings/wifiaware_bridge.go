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
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"sync"

	"github.com/libp2p/go-libp2p/core/host"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/sourcenetwork/go-p2p/wifiaware"
)

// cBridge implements wifiaware.Bridge as passive state the platform polls:
// no C function pointers cross the boundary. The platform reads the state
// via WifiAwareLocalInfo (republishing when generation changes) and pushes
// discoveries in via WifiAwareOnPeerFound/Lost.
type cBridge struct {
	mu          sync.Mutex
	serviceName string
	ssi         []byte
	generation  uint64
	running     bool
}

var _ wifiaware.Bridge = (*cBridge)(nil)

func (b *cBridge) StartPublish(serviceName string, ssi []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.serviceName = serviceName
	b.ssi = append([]byte(nil), ssi...)
	b.generation++
	b.running = true
	return nil
}

func (b *cBridge) StartSubscribe(serviceName string) error {
	return nil
}

func (b *cBridge) Stop() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.running = false
	return nil
}

func (b *cBridge) snapshot() (string, []byte, uint64, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.serviceName, b.ssi, b.generation, b.running
}

// bridgeHolders maps *node.Node to its *bridgeHolder for the exported
// callback entry points. Entries are removed in CloseNode.
var bridgeHolders sync.Map

// bridgeHolder routes platform callbacks to the latest BridgeService: the
// node restarts the backend on address changes, replacing the service the
// factory produced earlier.
type bridgeHolder struct {
	bridge  *cBridge
	mu      sync.Mutex
	current *wifiaware.BridgeService
}

func newBridgeHolder() *bridgeHolder {
	return &bridgeHolder{bridge: &cBridge{}}
}

// factory returns a ServiceFactory that records each produced service as
// the callback target.
func (h *bridgeHolder) factory() wifiaware.ServiceFactory {
	return func(host host.Host, serviceName string) (wifiaware.Service, error) {
		svc, err := wifiaware.BridgeFactory(h.bridge)(host, serviceName)
		if err != nil {
			return nil, err
		}
		bridged := svc.(*wifiaware.BridgeService)
		h.mu.Lock()
		h.current = bridged
		h.mu.Unlock()
		return svc, nil
	}
}

func (h *bridgeHolder) service() *wifiaware.BridgeService {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.current
}

func (h *bridgeHolder) onPeerFound(peerID string, addrs []string) error {
	svc := h.service()
	if svc == nil {
		return wifiaware.ErrNotStarted
	}
	return svc.OnPeerFound(peerID, addrs)
}

func (h *bridgeHolder) onPeerLost(peerID string) error {
	svc := h.service()
	if svc == nil {
		return wifiaware.ErrNotStarted
	}
	return svc.OnPeerLost(peerID)
}

// buildAwareMultiaddr renders a multiaddr string for an Aware data-path
// endpoint: a link-local IPv6 with its interface zone and a TCP port.
func buildAwareMultiaddr(ipv6, zone string, port int) (string, error) {
	prefix := ""
	if zone != "" {
		prefix = "/ip6zone/" + zone
	}
	kind := "ip6"
	if parsed := net.ParseIP(ipv6); parsed != nil && parsed.To4() != nil {
		kind = "ip4"
	}
	addr, err := ma.NewMultiaddr(fmt.Sprintf("%s/%s/%s/tcp/%d", prefix, kind, ipv6, port))
	if err != nil {
		return "", err
	}
	return addr.String(), nil
}

// wifiAwareLocalInfoJSON renders the platform-polled local state: what to
// publish (service name, SSI) and the libp2p TCP port for the data path.
func wifiAwareLocalInfoJSON(b *cBridge, listenAddrs []string) (string, error) {
	name, ssi, gen, running := b.snapshot()
	info := map[string]any{
		"serviceName": name,
		"ssiHex":      hex.EncodeToString(ssi),
		"port":        firstTCPPort(listenAddrs),
		"generation":  gen,
		"running":     running,
	}
	out, err := json.Marshal(info)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// firstTCPPort extracts the first TCP port from multiaddr strings, 0 if none.
func firstTCPPort(addrs []string) int {
	for _, addr := range addrs {
		parsed, err := ma.NewMultiaddr(addr)
		if err != nil {
			continue
		}
		if port, err := parsed.ValueForProtocol(ma.P_TCP); err == nil {
			if n, err := strconv.Atoi(port); err == nil {
				return n
			}
		}
	}
	return 0
}
