// Copyright 2026 LHU CSIE DCLAB (yuanyi) Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/pnet"
)

const testPeerID = "12D3KooWBaeTNHHUc1RAePLbYJWvxy9xJXBVyYyW5aEY5hNWfzAh"

func TestParseSeed(t *testing.T) {
	for _, tc := range []struct{ raw, addr, id string }{
		{"192.168.1.10:50004", "/ip4/192.168.1.10/tcp/50004", ""},
		{" 192.168.1.10:50004 ", "/ip4/192.168.1.10/tcp/50004", ""},
		{"[2001:db8::1]:50004", "/ip6/2001:db8::1/tcp/50004", ""},
		{"host.example.com:50004", "/dns4/host.example.com/tcp/50004", ""},
		{"/ip4/192.168.1.10/tcp/50004", "/ip4/192.168.1.10/tcp/50004", ""},
		{"192.168.1.10:50004/p2p/" + testPeerID, "/ip4/192.168.1.10/tcp/50004", testPeerID},
		{"/dns4/host.example.com/tcp/50004/p2p/" + testPeerID, "/dns4/host.example.com/tcp/50004", testPeerID},
	} {
		s, err := parseSeed(tc.raw)
		if err != nil {
			t.Errorf("parseSeed(%q): %v", tc.raw, err)
			continue
		}
		if got := s.info.Addrs[0].String(); got != tc.addr {
			t.Errorf("parseSeed(%q) addr = %s, want %s", tc.raw, got, tc.addr)
		}
		if got := s.info.ID.String(); got != tc.id || s.pinned != (tc.id != "") {
			t.Errorf("parseSeed(%q) id = %q pinned = %v, want %q", tc.raw, got, s.pinned, tc.id)
		}
	}

	for _, raw := range []string{
		"192.168.1.10", "192.168.1.10:", ":50004", "192.168.1.10:0", "192.168.1.10:70000",
		"192.168.1.10:50004/p2p/not-an-id", "/ip4/192.168.1.10", "http://192.168.1.10:50004",
		"/ip4/192.168.1.10/tcp/50004/p2p/" + testPeerID + "/p2p-circuit",
	} {
		if s, err := parseSeed(raw); err == nil {
			t.Errorf("parseSeed(%q) = %+v, want an error", raw, s.info)
		}
	}
}

func TestSeedHostname(t *testing.T) {
	for raw, want := range map[string]string{
		"192.168.1.10:50004": "192.168.1.10",
		"/dns4/host.example.com/tcp/50004/p2p/" + testPeerID: "host.example.com",
		"": "",
	} {
		if got := seedHostname(raw); got != want {
			t.Errorf("seedHostname(%q) = %q, want %q", raw, got, want)
		}
	}
}

func testHost(t *testing.T, key byte, listen string, opts ...libp2p.Option) host.Host {
	t.Helper()
	h, err := libp2p.New(append(opts, libp2p.PrivateNetwork(testPSK(key)), libp2p.ListenAddrStrings(listen))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	return h
}

func testPSK(key byte) pnet.PSK { return bytes.Repeat([]byte{key}, 32) }

func testNode(t *testing.T, key byte, seed string) *NetworkNode {
	t.Helper()
	seeds, err := parseSeeds(P2PConfig{ServerAddress: seed})
	if err != nil {
		t.Fatal(err)
	}
	n := &NetworkNode{
		app:   &App{TUI: &TUI{maxLogLine: 300}, Config: &ClientConfig{}},
		psk:   testPSK(key),
		seeds: seeds,
	}
	n.host = testHost(t, key, "/ip4/127.0.0.1/tcp/0", libp2p.ConnectionGater(seedGater{n}))
	return n
}

func TestConnectSeed(t *testing.T) {
	booster := testHost(t, 1, "/ip4/127.0.0.1/tcp/0")
	addr := booster.Addrs()[0].String()

	for _, tc := range []struct {
		name, seed string
		key        byte
		ok         bool
	}{
		{"without id", addr, 1, true},
		{"correct id", addr + "/p2p/" + booster.ID().String(), 1, true},
		{"wrong id", addr + "/p2p/" + testPeerID, 1, false},
		{"without id, different swarm.key", addr, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := testNode(t, tc.key, tc.seed)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			connected, err := n.connectSeed(ctx, n.seeds[0])
			if connected != tc.ok || (err == nil) != tc.ok {
				t.Fatalf("connectSeed = %v, %v; want connected = %v", connected, err, tc.ok)
			}
			if got := n.host.Network().Connectedness(booster.ID()) == network.Connected; got != tc.ok {
				t.Fatalf("connected to booster = %v, want %v", got, tc.ok)
			}
			if again, err := n.connectSeed(ctx, n.seeds[0]); tc.ok && (again || err != nil) {
				t.Fatalf("second connectSeed = %v, %v; want a no-op", again, err)
			}
		})
	}
}

// A booster that is down at first and later returns with a new identity.key is followed when
// it was configured without an ID, and refused when it was pinned.
func TestConnectSeedAfterIdentityChange(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	first := testHost(t, 1, "/ip4/127.0.0.1/tcp/0")
	addr := first.Addrs()[0].String()
	open := testNode(t, 1, addr)
	pinned := testNode(t, 1, addr+"/p2p/"+first.ID().String())
	for _, n := range []*NetworkNode{open, pinned} {
		if _, err := n.connectSeed(ctx, n.seeds[0]); err != nil {
			t.Fatal(err)
		}
	}

	first.Close()
	for _, n := range []*NetworkNode{open, pinned} {
		for n.host.Network().Connectedness(first.ID()) == network.Connected {
			if ctx.Err() != nil {
				t.Fatal("disconnect not noticed")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := n.connectSeed(ctx, n.seeds[0]); err == nil {
			t.Fatal("connected to a stopped booster")
		}
	}

	second := testHost(t, 1, addr)
	if ok, err := open.connectSeed(ctx, open.seeds[0]); !ok || err != nil {
		t.Fatalf("unpinned: connectSeed = %v, %v", ok, err)
	}
	if got := open.knownSeeds(); len(got) != 1 || got[0].ID != second.ID() {
		t.Fatalf("knownSeeds = %v, want %s", got, second.ID())
	}
	if ok, err := pinned.connectSeed(ctx, pinned.seeds[0]); ok || err == nil {
		t.Fatal("pinned seed accepted a different identity")
	}
}

func TestConnectSeedIsSelf(t *testing.T) {
	n := testNode(t, 1, "")
	s, err := parseSeed(n.host.Addrs()[0].String())
	if err != nil {
		t.Fatal(err)
	}
	if connected, err := n.connectSeed(context.Background(), s); connected || err != nil {
		t.Fatalf("connectSeed(self) = %v, %v; want a no-op", connected, err)
	}
}

// The switch lives on the booster and has to hold for every route to it, including for nodes
// that were already connected when it was turned on.
func TestBoosterRequireID(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	booster := testNode(t, 1, "")
	booster.host.SetStreamHandler(SeedPolicyProtocolID, booster.serveSeedPolicy)
	id := booster.host.ID()
	info := peer.AddrInfo{ID: id, Addrs: booster.host.Addrs()}
	addr := booster.host.Addrs()[0].String()
	open := testNode(t, 1, addr)
	pinned := testNode(t, 1, addr+"/p2p/"+id.String())
	wrong := testNode(t, 1, addr+"/p2p/"+testPeerID)
	isConnected := func(n *NetworkNode) bool { return n.host.Network().Connectedness(id) == network.Connected }

	for _, n := range []*NetworkNode{open, pinned} {
		if ok, err := n.connectSeed(ctx, n.seeds[0]); !ok || err != nil {
			t.Fatalf("switch off: connectSeed = %v, %v", ok, err)
		}
	}

	booster.app.Config.P2P.BoosterRequireID = true
	for i := 0; i < 2; i++ { // first on the existing connection, then on a fresh attempt
		if _, err := open.connectSeed(ctx, open.seeds[0]); !errors.Is(err, errSeedRequiresID) {
			t.Fatalf("switch on, without id: err = %v", err)
		}
		if isConnected(open) || len(open.knownSeeds()) != 0 {
			t.Fatal("node without id still uses the booster")
		}
	}
	// A wrong ID, also when something else (mDNS, gossip) had already connected the two.
	if err := wrong.host.Connect(ctx, info); err != nil {
		t.Fatal(err)
	}
	if _, err := wrong.connectSeed(ctx, wrong.seeds[0]); err == nil || strings.Contains(err.Error(), id.String()) {
		t.Fatalf("wrong id: err = %v, want one that does not reveal the real id", err)
	}
	if _, err := wrong.FetchHubAPI(ctx, "/hub/api/topology"); err == nil || strings.Contains(err.Error(), id.String()) {
		t.Fatalf("wrong id: FetchHubAPI err = %v, want one that does not reveal the real id", err)
	}
	if isConnected(wrong) {
		t.Fatal("node with a wrong id is still connected")
	}
	for _, n := range []*NetworkNode{open, wrong} {
		if err := n.host.Connect(ctx, info); err == nil {
			t.Fatal("refused node could still dial the booster by another route")
		}
	}
	if err := booster.host.Connect(ctx, peer.AddrInfo{ID: open.host.ID(), Addrs: open.host.Addrs()}); err == nil && isConnected(open) {
		t.Fatal("refused node accepted a connection from the booster")
	}
	if _, err := pinned.connectSeed(ctx, pinned.seeds[0]); err != nil || !isConnected(pinned) {
		t.Fatalf("switch on, with id: connected = %v, err = %v", isConnected(pinned), err)
	}

	booster.app.Config.P2P.BoosterRequireID = false
	if _, err := wrong.connectSeed(ctx, wrong.seeds[0]); err == nil || wrong.isRefused(id) {
		t.Fatalf("switch off again, wrong id: err = %v, refused = %v", err, wrong.isRefused(id))
	}
	if ok, err := open.connectSeed(ctx, open.seeds[0]); !ok || err != nil {
		t.Fatalf("switch off again: connectSeed = %v, %v", ok, err)
	}
}
