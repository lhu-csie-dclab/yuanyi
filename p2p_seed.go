// Copyright 2026 LHU CSIE DCLAB (yuanyi) Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/pnet"
	"github.com/libp2p/go-libp2p/core/sec"
	"github.com/multiformats/go-multiaddr"
)

// seedDialTimeout bounds one attempt at learning the PeerID of (or reconnecting to) a seed.
const seedDialTimeout = 5 * time.Second

// seedPeer is one configured bootstrap/hub seed. The PeerID is optional in the config:
//
//   - Pinned (the operator wrote /p2p/<PeerID>): only that exact node is ever accepted.
//   - Unpinned (address and port only): the ID is learned from the seed itself, so any node
//     holding the same swarm.key is accepted, and a seed that later comes back with a new
//     identity is followed rather than rejected.
type seedPeer struct {
	raw    string // as configured, for logs
	pinned bool

	mu   sync.RWMutex
	info peer.AddrInfo // info.ID is empty until an unpinned seed has been reached once
}

// addrInfo returns the seed's dialable identity, or false if its PeerID is not known yet.
func (s *seedPeer) addrInfo() (peer.AddrInfo, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.info, s.info.ID != ""
}

func (s *seedPeer) setID(id peer.ID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.info.ID = id
}

// parseSeed accepts every way of writing a seed, each with or without a /p2p/<PeerID> suffix:
//
//	192.168.1.10:50004                 host.example.com:50004
//	/ip4/192.168.1.10/tcp/50004        /dns4/host.example.com/tcp/50004
func parseSeed(raw string) (*seedPeer, error) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "/") {
		hostPort, suffix := s, ""
		if i := strings.Index(s, "/"); i >= 0 {
			hostPort, suffix = s[:i], s[i:]
		}
		h, port, err := net.SplitHostPort(hostPort)
		if err != nil || h == "" {
			return nil, fmt.Errorf("invalid server address %q: expected host:port or a multiaddress", raw)
		}
		if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
			return nil, fmt.Errorf("invalid server address %q: port must be 1-65535", raw)
		}
		proto := "dns4"
		if ip := net.ParseIP(h); ip != nil {
			proto = "ip6"
			if ip.To4() != nil {
				proto = "ip4"
			}
		}
		s = fmt.Sprintf("/%s/%s/tcp/%s%s", proto, h, port, suffix)
	}

	maddr, err := multiaddr.NewMultiaddr(s)
	if err != nil {
		return nil, fmt.Errorf("invalid server address %q: %v", raw, err)
	}
	if _, id := peer.SplitAddr(maddr); id != "" {
		info, err := peer.AddrInfoFromP2pAddr(maddr)
		if err != nil {
			return nil, fmt.Errorf("invalid server address %q: %v", raw, err)
		}
		return &seedPeer{raw: raw, pinned: true, info: *info}, nil
	}

	// Without an ID there is nothing but the address to go on, so it has to be a direct one.
	if _, err := maddr.ValueForProtocol(multiaddr.P_CIRCUIT); err == nil {
		return nil, fmt.Errorf("invalid server address %q: a relayed address needs a /p2p/<PeerID> suffix", raw)
	}
	if _, err := maddr.ValueForProtocol(multiaddr.P_TCP); err != nil {
		return nil, fmt.Errorf("invalid server address %q: missing TCP port", raw)
	}
	return &seedPeer{raw: raw, info: peer.AddrInfo{Addrs: []multiaddr.Multiaddr{maddr}}}, nil
}

// parseSeeds parses P2P.ServerAddresses (preferred, may list several hub seeds) and
// P2P.ServerAddress (single legacy field, kept for backward compatibility), de-duplicating by
// raw string. The result is only an entry point: once a node reaches any one seed, DHT
// discovery finds the rest of the mesh, so no single seed is a runtime dependency.
func parseSeeds(cfg P2PConfig) ([]*seedPeer, error) {
	raw := append(append([]string{}, cfg.ServerAddresses...), cfg.ServerAddress)

	var seeds []*seedPeer
	seen := make(map[string]bool)
	for _, r := range raw {
		r = strings.TrimSpace(r)
		if r == "" || seen[r] {
			continue
		}
		seen[r] = true
		s, err := parseSeed(r)
		if err != nil {
			return nil, err
		}
		seeds = append(seeds, s)
	}
	return seeds, nil
}

// seedHostname returns the host part of a configured seed address, or "" if it has none.
func seedHostname(raw string) string {
	s, err := parseSeed(raw)
	if err != nil || len(s.info.Addrs) == 0 {
		return ""
	}
	for _, code := range []int{multiaddr.P_IP4, multiaddr.P_IP6, multiaddr.P_DNS4, multiaddr.P_DNS6, multiaddr.P_DNS} {
		if v, err := s.info.Addrs[0].ValueForProtocol(code); err == nil {
			return v
		}
	}
	return ""
}

// learnPeerID asks whoever answers at info.Addrs for its PeerID.
//
// libp2p refuses to dial without an expected PeerID, so this dials expecting a throwaway one:
// the handshake then fails with a mismatch error that carries the remote's actual ID. The
// PSK layer sits underneath that handshake, so a node with a different swarm.key never gets
// far enough to report anything. The ID is only a claim at this point; the caller's real
// connection, made with it, is what authenticates it.
//
// A short-lived host keeps the throwaway ID out of the node's own peerstore, and lets this run
// before the node's host exists (AutoRelay wants its relays as early as possible).
func learnPeerID(ctx context.Context, psk pnet.PSK, info peer.AddrInfo) (peer.ID, error) {
	key, _, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		return "", err
	}
	throwaway, err := peer.IDFromPrivateKey(key)
	if err != nil {
		return "", err
	}

	h, err := libp2p.New(libp2p.PrivateNetwork(psk), libp2p.NoListenAddrs)
	if err != nil {
		return "", err
	}
	defer h.Close()

	err = h.Connect(ctx, peer.AddrInfo{ID: throwaway, Addrs: info.Addrs})
	var mismatch sec.ErrPeerIDMismatch
	if errors.As(err, &mismatch) {
		return mismatch.Actual, nil
	}
	if err == nil {
		err = errors.New("remote accepted a throwaway PeerID")
	}
	return "", err
}

// learnSeedIDs resolves every seed configured without a PeerID, in parallel. Failures are only
// logged: keepAlive retries them, so a seed that is down right now is picked up later.
func (n *NetworkNode) learnSeedIDs(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, seedDialTimeout)
	defer cancel()

	var wg sync.WaitGroup
	for _, s := range n.seeds {
		if _, known := s.addrInfo(); known {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := n.learnSeedID(ctx, s); err != nil {
				n.app.TUI.AddLog("[WARN]", fmt.Sprintf("Could not reach Bootstrap node %s yet, will keep retrying: %v", s.raw, err))
			}
		}()
	}
	wg.Wait()
}

func (n *NetworkNode) learnSeedID(ctx context.Context, s *seedPeer) error {
	info, _ := s.addrInfo()
	id, err := learnPeerID(ctx, n.psk, info)
	if err != nil {
		return err
	}
	s.setID(id)
	n.app.TUI.AddLog("[INFO]", fmt.Sprintf("Bootstrap node %s identified as %s (append /p2p/%s to accept only this node)", s.raw, id, id))
	return nil
}

// knownSeeds returns the seeds whose PeerID is known, each node once even if it was configured
// both with and without its ID.
func (n *NetworkNode) knownSeeds() []peer.AddrInfo {
	var infos []peer.AddrInfo
	seen := make(map[peer.ID]bool)
	for _, s := range n.seeds {
		info, known := s.addrInfo()
		if !known || seen[info.ID] {
			continue
		}
		seen[info.ID] = true
		infos = append(infos, info)
	}
	return infos
}

// relayCandidates is AutoRelay's peer source. It behaves like autorelay.WithStaticRelays,
// except that a seed whose PeerID is learned after startup is offered on the next query.
func (n *NetworkNode) relayCandidates(_ context.Context, num int) <-chan peer.AddrInfo {
	infos := n.knownSeeds()
	if len(infos) > num {
		infos = infos[:num]
	}
	ch := make(chan peer.AddrInfo, len(infos))
	defer close(ch)
	for _, info := range infos {
		ch <- info
	}
	return ch
}

// connectSeed makes sure this node is connected to s. It reports whether a new connection was
// made, so callers only log actual changes.
func (n *NetworkNode) connectSeed(ctx context.Context, s *seedPeer) (bool, error) {
	info, known := s.addrInfo()
	if !known {
		if err := n.learnSeedID(ctx, s); err != nil {
			return false, err
		}
		info, _ = s.addrInfo()
	}
	// An ID-less seed list can be shared by every node, seeds included, so an entry may well
	// turn out to be this very node.
	if info.ID == n.host.ID() || n.host.Network().Connectedness(info.ID) == network.Connected {
		return false, nil
	}

	n.clearDialBackoff(info.ID)
	err := n.host.Connect(ctx, info)
	var mismatch sec.ErrPeerIDMismatch
	if err != nil && !s.pinned && errors.As(err, &mismatch) {
		// Same address, new identity: only a pinned seed treats that as a failure.
		n.app.TUI.AddLog("[WARN]", fmt.Sprintf("Bootstrap node %s changed identity from %s to %s", s.raw, info.ID, mismatch.Actual))
		s.setID(mismatch.Actual)
		info, _ = s.addrInfo()
		if info.ID == n.host.ID() {
			return false, nil
		}
		err = n.host.Connect(ctx, info)
	}
	return err == nil, err
}
