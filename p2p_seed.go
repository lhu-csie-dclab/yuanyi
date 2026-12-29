// Copyright 2026 LHU CSIE DCLAB (yuanyi) Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/control"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/pnet"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/core/sec"
	"github.com/multiformats/go-multiaddr"
	"github.com/multiformats/go-multistream"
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

	// refused is the actual ID of a node at this address that requires its PeerID
	// (BoosterRequireID) while the config has none, or a wrong one.
	refused peer.ID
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
	s.info.ID, s.refused = id, ""
}

func (s *seedPeer) setRefused(id peer.ID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refused = id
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

// learnPeerID asks whoever answers at info.Addrs for its PeerID, and whether it accepts being
// used as a seed without that ID having been configured (errSeedRequiresID if not; the ID is
// returned in that case too). self is this node's own ID, or empty before its host exists.
//
// libp2p refuses to dial without an expected PeerID, so this dials expecting a throwaway one:
// the handshake then fails with a mismatch error that carries the remote's actual ID. The
// PSK layer sits underneath that handshake, so a node with a different swarm.key never gets
// far enough to report anything. The ID is only a claim at that point; connecting with it is
// what authenticates it.
//
// A short-lived host does all this so that the node itself, with its gossip and DHT, never
// touches a seed that would refuse it, and so that it can run before the node's own host
// exists (AutoRelay wants its relays as early as possible).
func learnPeerID(ctx context.Context, psk pnet.PSK, info peer.AddrInfo, self peer.ID) (peer.ID, error) {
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
	if !errors.As(err, &mismatch) {
		if err == nil {
			err = errors.New("remote accepted a throwaway PeerID")
		}
		return "", err
	}

	id := mismatch.Actual
	if id == self {
		return id, nil
	}
	if err := h.Connect(ctx, peer.AddrInfo{ID: id, Addrs: info.Addrs}); err != nil {
		return "", err
	}
	return id, checkSeedPolicy(ctx, h, id)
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
				n.app.TUI.AddLog("[WARN]", fmt.Sprintf("Could not use Bootstrap node %s yet, will keep retrying: %v", s.raw, err))
			}
		}()
	}
	wg.Wait()
}

// learnSeedID learns or refreshes the PeerID of an unpinned seed.
func (n *NetworkNode) learnSeedID(ctx context.Context, s *seedPeer) error {
	var self peer.ID
	if n.host != nil {
		self = n.host.ID()
	}
	old, known := s.addrInfo()
	id, err := learnPeerID(ctx, n.psk, old, self)
	if errors.Is(err, errSeedRequiresID) {
		n.refuseSeed(s, id)
	}
	if err != nil {
		return err
	}
	s.setID(id)
	if !known {
		n.app.TUI.AddLog("[INFO]", fmt.Sprintf("Bootstrap node %s identified as %s (append /p2p/%s to accept only this node)", s.raw, id, id))
	} else if old.ID != id {
		n.app.TUI.AddLog("[WARN]", fmt.Sprintf("Bootstrap node %s changed identity from %s to %s", s.raw, old.ID, id))
	}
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

// SeedPolicyProtocolID lets a node that was configured without a seed's PeerID ask that seed
// whether it accepts such nodes (P2PConfig.BoosterRequireID).
const SeedPolicyProtocolID = "/yuanyi/seed-policy/1.0.0"

const (
	seedPolicyOpen       = "open"
	seedPolicyIDRequired = "id-required"
)

var errSeedRequiresID = errors.New("it only accepts nodes configured with its PeerID (host:port/p2p/<PeerID>); ask its operator for the ID")

// errSeedWrongID replaces libp2p's mismatch error, which spells out the ID the seed really has
// and would thereby hand it to whoever guessed wrong.
var errSeedWrongID = errors.New("the node at this address has a different PeerID than the configured one")

func (n *NetworkNode) serveSeedPolicy(s network.Stream) {
	defer s.Close()
	policy := seedPolicyOpen
	if n.app.Config.P2P.BoosterRequireID {
		policy = seedPolicyIDRequired
	}
	_ = s.SetDeadline(time.Now().Add(seedDialTimeout))
	_, _ = io.WriteString(s, policy)
}

// checkSeedPolicy returns errSeedRequiresID if the seed turns away nodes that do not have its
// PeerID configured. Any other error means the answer is unknown, not that access is granted.
func checkSeedPolicy(ctx context.Context, h host.Host, id peer.ID) error {
	s, err := h.NewStream(ctx, id, SeedPolicyProtocolID)
	var unsupported multistream.ErrNotSupported[protocol.ID]
	if errors.As(err, &unsupported) {
		return nil // a build that predates the option has no such restriction
	}
	if err != nil {
		return err
	}
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(seedDialTimeout))
	answer, err := io.ReadAll(io.LimitReader(s, 64))
	if err != nil {
		return err
	}
	switch string(answer) {
	case seedPolicyOpen:
		return nil
	case seedPolicyIDRequired:
		return errSeedRequiresID
	}
	return fmt.Errorf("unexpected seed policy %q", answer)
}

// refuseSeed drops s after it answered that it requires its PeerID. Forgetting the ID alone
// would not be enough: mDNS, gossip or AutoRelay would soon reconnect to the same node, so
// seedGater blocks it until a later attempt finds the policy relaxed.
func (n *NetworkNode) refuseSeed(s *seedPeer, id peer.ID) {
	s.mu.Lock()
	s.info.ID = ""
	s.mu.Unlock()
	n.blockSeed(s, id)
}

// blockSeed records that the node with this ID, answering at s, refused this node.
func (n *NetworkNode) blockSeed(s *seedPeer, id peer.ID) {
	s.setRefused(id)
	if n.host != nil && n.isRefused(id) {
		_ = n.host.Network().ClosePeer(id)
	}
}

func (n *NetworkNode) isRefused(id peer.ID) bool {
	refused := false
	for _, s := range n.seeds {
		s.mu.RLock()
		if s.pinned && s.info.ID == id {
			s.mu.RUnlock()
			return false // also configured with its ID, which is all the seed asks for
		}
		refused = refused || s.refused == id
		s.mu.RUnlock()
	}
	return refused
}

// seedGater keeps this node away from seeds that refused it, in both directions.
type seedGater struct{ n *NetworkNode }

func (g seedGater) InterceptPeerDial(id peer.ID) bool                               { return !g.n.isRefused(id) }
func (g seedGater) InterceptAddrDial(peer.ID, multiaddr.Multiaddr) bool             { return true }
func (g seedGater) InterceptAccept(network.ConnMultiaddrs) bool                     { return true }
func (g seedGater) InterceptUpgraded(network.Conn) (bool, control.DisconnectReason) { return true, 0 }
func (g seedGater) InterceptSecured(_ network.Direction, id peer.ID, _ network.ConnMultiaddrs) bool {
	return !g.n.isRefused(id)
}

// connectSeed makes sure this node is connected to s. It reports whether a new connection was
// made, so callers only log actual changes.
func (n *NetworkNode) connectSeed(ctx context.Context, s *seedPeer) (bool, error) {
	info, known := s.addrInfo()
	connected := known && n.host.Network().Connectedness(info.ID) == network.Connected

	if !s.pinned && (!known || info.ID != n.host.ID()) {
		if connected {
			// The seed may have restarted with a stricter policy and been reconnected to
			// by something other than this function, so an open connection proves nothing.
			err := checkSeedPolicy(ctx, n.host, info.ID)
			if errors.Is(err, errSeedRequiresID) {
				n.refuseSeed(s, info.ID)
			}
			return false, err
		}
		// Ask again on every reconnect: the identity or the policy may have changed.
		if err := n.learnSeedID(ctx, s); err != nil {
			return false, err
		}
		info, _ = s.addrInfo()
		connected = n.host.Network().Connectedness(info.ID) == network.Connected
	}

	// A seed list can be shared by every node, seeds included, so an entry may well turn out
	// to be this very node.
	if connected || info.ID == n.host.ID() {
		return false, nil
	}
	n.clearDialBackoff(info.ID)
	err := n.host.Connect(ctx, info)
	var mismatch sec.ErrPeerIDMismatch
	if s.pinned && errors.As(err, &mismatch) {
		// A wrong ID must not get further than no ID at all: unless the seed is open to
		// anyone, keep mDNS or gossip from connecting to it behind the operator's back.
		if _, err := learnPeerID(ctx, n.psk, info, n.host.ID()); errors.Is(err, errSeedRequiresID) {
			n.blockSeed(s, mismatch.Actual)
		} else if err == nil {
			s.setRefused("")
		}
		return false, errSeedWrongID
	}
	if err == nil {
		s.setRefused("")
	}
	return err == nil, err
}
