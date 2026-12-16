// Copyright 2026 LHU CSIE DCLAB (yuanyi) Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p"
	dht "github.com/libp2p/go-libp2p-kad-dht"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	"github.com/libp2p/go-libp2p/core/pnet"
	"github.com/libp2p/go-libp2p/p2p/discovery/mdns"
	"github.com/libp2p/go-libp2p/p2p/host/autorelay"
	"github.com/libp2p/go-libp2p/p2p/host/peerstore/pstoremem"
	"github.com/libp2p/go-libp2p/p2p/net/swarm"
	"github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"
	"github.com/multiformats/go-multiaddr"
)

// Node roles advertised in GPUInfo.Role. RoleInference is the zero value on purpose:
// nodes running older builds omit the field entirely, and those nodes do serve inference.
const (
	RoleInference = "" // serves inference from a local GPU (default)
	RoleRelay     = "relay"
)

const GPUProtocolID = "/gpu-service/1.0.0"
const ProxyProtocolID = "/mooncake-proxy/1.0.0"

// HubAPIProtocolID carries the hub's JSON API (cluster topology, leaderboard, peers, ...)
// between nodes over libp2p instead of plain HTTP.
//
// Everything else in this swarm already travels over libp2p; the hub API was the one exception,
// fetched over raw HTTP against the hub's port. That single exception carried all the cost:
// it required the hub to expose a port to every node (so it broke behind NAT, and blocking it
// silently disabled P/D disaggregation), and it was unauthenticated, since an open HTTP port
// answers anyone who can route to it.
//
// Moving it here fixes both at once. The PSK in swarm.key gates membership of the private
// network, so anything able to open this stream is already a swarm member -- authentication
// comes for free, with no keys to distribute. Requests are framed as ordinary HTTP over the
// stream so the hub can serve them with the very same http.ServeMux it serves locally.
//
// Deliberately NOT reusing ProxyProtocolID: that one forwards to a caller-chosen local port,
// guarded by an allowlist, and widening that allowlist to include the hub port would reopen
// the SSRF surface the allowlist exists to close.
const HubAPIProtocolID = "/hub-api/1.0.0"

const (
	NamespaceDHT    = "/my-gpu-network/v1/gpu-info/"
	TopicGPUUpdates = "/my-gpu-network/v1/updates"
)

// GPUEntry describes a single GPU model and its count, used by hub-mode scoring
// (RankManager.CalculateScore) when GPUInfo.GPUs is populated or derived from Summary.
type GPUEntry struct {
	ID  string `json:"id"`
	Num int    `json:"num"`
}

// GPUInfo describes the telemetry and capacity payload broadcast across the P2P mesh.
type GPUInfo struct {
	NodeID string `json:"node_id"`
	Addr   string `json:"addr"`
	// Role advertises what this node contributes. RoleRelay means the node provides
	// network relaying but has no local inference engine, so peers must not dispatch
	// inference to it. An empty value means RoleInference: nodes running older builds
	// omit the field, and they do serve inference, so empty must keep meaning "usable".
	Role          string `json:"role,omitempty"`
	Status        string `json:"status"`
	Timestamp     int64  `json:"timestamp"`
	Summary       string `json:"summary"`
	BootstrapAddr string `json:"bootstrap_addr,omitempty"`
	EngineID      string `json:"engine_id,omitempty"`
	// VLLMPort is the port THIS node's own local vLLM listens on. Peers dispatching
	// a request here must tunnel to this value, not their own vllm.port -- those two
	// only happened to match by convention (both defaulting to 8100) until a node
	// configured a non-default port (e.g. to run alongside another instance),
	// at which point dispatch to it was rejected by the receiving allowlist check
	// in setupStreams. Zero (peers on a pre-fix build) means "unknown, assume 8100".
	VLLMPort int `json:"vllm_port,omitempty"`

	// Engine is which engine holds this machine's GPU: "vllm", "comfy", or "to_comfy"/"to_vllm"
	// while switching. Empty means the node takes no part in engine switching (older builds, or
	// comfy disabled) and is always a vLLM machine. Dispatchers count machines by this field to
	// enforce the cap on how many may run ComfyUI, and never send text to a non-vLLM machine.
	Engine          string `json:"engine,omitempty"`
	ComfyCapable    bool   `json:"comfy_capable,omitempty"`
	ComfyWarm       bool   `json:"comfy_warm,omitempty"`
	ComfyActive     int    `json:"comfy_active,omitempty"`
	// ComfyIdleSec is how long a comfy machine has had no job; a text request may reclaim it
	// once this reaches comfy.reclaim_idle_sec.
	ComfyIdleSec int `json:"comfy_idle_sec,omitempty"`
	ComfyBridgePort int    `json:"comfy_bridge_port,omitempty"`

	KVCacheUsage   float64 `json:"kv_cache_usage"`
	ActiveRequests int     `json:"active_requests"`
	PrefillSpeed   float64 `json:"prefill_speed"`
	GenSpeed       float64 `json:"gen_speed"`
	AvgTTFT        float64 `json:"avg_ttft"`

	TotalTokens   int64 `json:"total_tokens,omitempty"`
	InTokens      int64 `json:"in_tokens,omitempty"`
	OutTokens     int64 `json:"out_tokens,omitempty"`
	TotalRequests int64 `json:"total_requests,omitempty"`

	GPUTemp       int     `json:"gpu_temp"`
	GPUUtil       int     `json:"gpu_util"`
	MemUtil       int     `json:"mem_util"`
	VRAMUsed      int     `json:"vram_used"`
	VRAMTotal     int     `json:"vram_total"`
	PowerDraw     float64 `json:"power_draw"`
	PowerLimit    float64 `json:"power_limit"`
	FanSpeed      int     `json:"fan_speed"`
	DriverVersion string  `json:"driver_version"`

	// GPUs and Performance are hub-only fields, populated server-side (from Summary via
	// parseSummaryGPUs) when scoring peers; a plain client leaves them at zero value.
	GPUs        []GPUEntry `json:"gpus,omitempty"`
	Performance int        `json:"Performance,omitempty"`
}

type discoveryNotifee struct {
	n *NetworkNode
}

func (d *discoveryNotifee) HandlePeerFound(pi peer.AddrInfo) {
	d.n.app.TUI.AddLog("[INFO]", fmt.Sprintf("mDNS peer discovered: %s", pi.ID))
	d.n.host.Connect(context.Background(), pi)
}

// NetworkNode manages the libp2p Host, Kademlia DHT, PubSub, and peer connectivity.
type NetworkNode struct {
	app           *App
	host          host.Host
	activeProxies sync.Map
	cancel        context.CancelFunc
	seedAddrs     []peer.AddrInfo // bootstrap/hub seeds; also usable as Circuit Relay hops
}

func NewNetworkNode(app *App) *NetworkNode {
	return &NetworkNode{app: app}
}

// Host returns the underlying libp2p host, used by app.go to start hub-mode services
// that need to share this node's connection.
func (n *NetworkNode) Host() host.Host {
	return n.host
}

// resolveSeedAddrs parses P2P.ServerAddresses (preferred, may list several hub seeds) and
// P2P.ServerAddress (single legacy field, kept for backward compatibility) into AddrInfo
// values, de-duplicating by raw string. The result is only an entry point: once a node
// reaches any one seed, DHT discovery finds the rest of the mesh, so no single seed is a
// runtime dependency.
func (n *NetworkNode) resolveSeedAddrs() ([]peer.AddrInfo, error) {
	var raw []string
	raw = append(raw, n.app.Config.P2P.ServerAddresses...)
	if n.app.Config.P2P.ServerAddress != "" {
		raw = append(raw, n.app.Config.P2P.ServerAddress)
	}

	var infos []peer.AddrInfo
	seen := make(map[string]bool)
	for _, s := range raw {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		maddr, err := multiaddr.NewMultiaddr(s)
		if err != nil {
			return nil, fmt.Errorf("invalid server address %q: %v", s, err)
		}
		info, err := peer.AddrInfoFromP2pAddr(maddr)
		if err != nil {
			return nil, err
		}
		infos = append(infos, *info)
	}
	return infos, nil
}

func (n *NetworkNode) Start(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	n.cancel = cancel

	seedAddrs, err := n.resolveSeedAddrs()
	if err != nil {
		return err
	}
	n.seedAddrs = seedAddrs
	if len(seedAddrs) == 0 && !n.app.Config.ServerMode.Enabled {
		// A plain client always needs at least one bootstrap seed to join the mesh.
		// A hub-mode node may start with none: it simply becomes a root seed for others.
		return fmt.Errorf("p2p.server_address(es) is empty in config.json")
	}

	keyFile, err := os.Open("swarm.key")
	if err != nil {
		return fmt.Errorf("failed to open swarm.key: %v", err)
	}
	psk, err := pnet.DecodeV1PSK(keyFile)
	keyFile.Close()
	if err != nil {
		return fmt.Errorf("failed to parse swarm.key: %v", err)
	}

	// Peer addresses are ephemeral, rediscoverable information (via bootstrap seeds, the
	// Kademlia DHT, and GossipSub, which every peer re-announces over every ~3s) -- there is
	// no need to persist them across restarts, and doing so previously made this node's
	// biggest source of continuous disk writes (every peer connect/gossip update touched
	// Badger's on-disk value log). A restart now starts with an empty peerstore and
	// reconverges within a few gossip cycles, the same way PeerCache's hub-side state does
	// (see peer_cache.go). This also drops an entire class of Badger corruption-recovery
	// code that only existed because the old backend could get its on-disk state wedged.
	pstore, err := pstoremem.NewPeerstore()
	if err != nil {
		return err
	}

	// Use a persisted Ed25519 identity so the PeerID stays stable across restarts. This
	// matters most for hub-mode nodes, which other clients may configure as a long-lived
	// bootstrap seed, but a stable identity is harmless (and generally useful) for plain
	// clients too.
	identity := loadOrGenerateIdentity("identity.key")

	// An operator-declared announce address overrides self-discovery: see
	// P2PConfig.AnnounceAddr for why a containerized/port-forwarded node cannot work this
	// out for itself. It is folded into the single address factory below rather than added
	// as a second libp2p.AddrsFactory option -- libp2p permits only one and errors with
	// "cannot specify multiple address factories" if given two.
	var announce multiaddr.Multiaddr
	if raw := strings.TrimSpace(n.app.Config.P2P.AnnounceAddr); raw != "" {
		a, err := multiaddr.NewMultiaddr(raw)
		if err != nil {
			return fmt.Errorf("invalid p2p.announce_addr %q: %v", raw, err)
		}
		announce = a
	}

	addrsFactory := filterAdvertisedAddrs
	if announce != nil {
		addrsFactory = func(addrs []multiaddr.Multiaddr) []multiaddr.Multiaddr {
			// Keep the discovered addresses too: they remain valid for same-LAN peers,
			// and the announced one is only known-better for peers coming from outside.
			return append([]multiaddr.Multiaddr{announce}, filterAdvertisedAddrs(addrs)...)
		}
	}

	opts := []libp2p.Option{
		libp2p.Peerstore(pstore),
		libp2p.PrivateNetwork(psk),
		libp2p.Identity(identity),
		libp2p.EnableRelay(),
		libp2p.EnableHolePunching(),
		libp2p.NATPortMap(),
		libp2p.ResourceManager(&network.NullResourceManager{}),
		// Without this, libp2p's identify protocol advertises the raw, unfiltered
		// host.Addrs() list to every peer that connects to us -- on a machine with virtual
		// adapters (Docker bridges, VPN tunnels, ...) that list can and did include
		// loopback and Docker-bridge-gateway addresses, which is what every peer's
		// Peerstore().Addrs() then held for us, and what NewStream() then tried (and
		// failed) to dial. selectBestAddr's fix to our own gossip payload only cleaned up
		// a cosmetic display field; THIS is what actually governs dialability. See
		// filterAdvertisedAddrs for the filtering logic (shared with selectBestAddr).
		libp2p.AddrsFactory(addrsFactory),
	}

	if announce != nil && n.app.Config.P2P.BehindNAT != nil && *n.app.Config.P2P.BehindNAT {
		return fmt.Errorf("p2p.announce_addr and p2p.behind_nat are mutually exclusive: " +
			"announce_addr asserts this node is publicly reachable, behind_nat asserts it is not")
	}

	// nil means auto-detect, which is the default: see P2PConfig.BehindNAT for why this
	// should not be something a home contributor has to configure by hand.
	behindNAT, reason := false, ""
	switch {
	case announce != nil:
		// announce_addr already asserts public reachability below; never also force private.
	case n.app.Config.P2P.BehindNAT != nil:
		behindNAT = *n.app.Config.P2P.BehindNAT
		reason = "set in config"
	default:
		behindNAT = hasNoPublicInterfaceAddr()
		reason = "auto-detected: no public address on any local interface"
	}

	if announce != nil {
		// Asserting reachability is what actually lets a relay behind Docker start its
		// Circuit Relay service at all -- libp2p keeps that service switched off while it
		// believes it is private, which a containerized relay always concludes on its own.
		opts = append(opts, libp2p.ForceReachabilityPublic())
		n.app.TUI.AddLog("[INFO]", fmt.Sprintf("Announcing self as %s (reachability asserted public)", announce))
	} else if behindNAT {
		// Skips AutoNAT's multi-probe ambient detection, which otherwise leaves this node
		// unroutable from outside its LAN for minutes after every start (see
		// P2PConfig.BehindNAT). Forcing reachability emits the reachability event
		// immediately, so AutoRelay requests its circuit reservation right away.
		opts = append(opts, libp2p.ForceReachabilityPrivate())
		n.app.TUI.AddLog("[INFO]", fmt.Sprintf("behind NAT (%s): requesting a relay reservation immediately instead of waiting for AutoNAT", reason))
	}

	if len(seedAddrs) > 0 {
		opts = append(opts, libp2p.EnableAutoRelay(autorelay.WithStaticRelays(seedAddrs)))
	}

	if n.app.Config.ServerMode.Enabled {
		// Hub mode: listen on a fixed port so other nodes can dial in, and offer Circuit
		// Relay v2 service. Whether this node is actually reachable as a relay depends on
		// its real network position (a NAT'd hub simply won't be dialable, which is a safe
		// no-op); this is a static, Tailscale-like approximation rather than a dynamic
		// AutoNAT-driven election.
		listenPort := n.app.Config.ServerMode.P2PPort
		if listenPort <= 0 {
			listenPort = 50004
		}
		res := relay.DefaultResources()
		res.MaxReservations = 1024
		res.MaxCircuits = 1024
		res.BufferSize = 1073741824
		res.Limit = nil

		// ForceReachabilityPublic() used to be set here unconditionally for every
		// server_mode.enabled node. That's wrong for a hub sitting on a private LAN
		// (e.g. a NAT'd GPU box that only *also* happens to run hub services): forcing
		// "public" tells the AutoRelay subsystem this node believes it's already
		// dialable and doesn't need a relay reservation, so it never asks the static
		// relay from EnableAutoRelay above for one. Peers that can't route to its
		// private IP directly then have no path to it at all -- direct dial times out
		// AND the circuit relay attempt fails with NO_RESERVATION, because no
		// reservation was ever requested. Removing the override lets libp2p's own
		// AutoNAT reachability detection decide honestly instead of us asserting it.
		opts = append(opts,
			libp2p.ListenAddrStrings(fmt.Sprintf("/ip4/0.0.0.0/tcp/%d", listenPort)),
			libp2p.EnableRelayService(relay.WithResources(res)),
		)
	} else {
		opts = append(opts, libp2p.ListenAddrStrings("/ip4/0.0.0.0/tcp/0"))
	}

	h, err := libp2p.New(opts...)
	if err != nil {
		return err
	}
	n.host = h

	if n.app.Config.ServerMode.Enabled && n.app.ServerProxy != nil {
		n.app.ServerProxy.host = h
	}

	n.setupStreams()
	go n.keepAlive(seedAddrs)

	mdnsService := mdns.NewMdnsService(h, "my-gpu-discovery-service", &discoveryNotifee{n: n})
	if err := mdnsService.Start(); err != nil {
		return err
	}

	n.app.TUI.AddLog("[INFO]", fmt.Sprintf("P2P Node started successfully, ID: %s", h.ID()))

	kademlia, err := dht.New(ctx, h, dht.Mode(dht.ModeServer))
	if err != nil {
		return err
	}
	n.bootstrapNode(ctx, kademlia, seedAddrs)

	ps, err := pubsub.NewGossipSub(ctx, h)
	if err != nil {
		return err
	}
	topic, err := ps.Join(TopicGPUUpdates)
	if err != nil {
		return err
	}
	sub, err := topic.Subscribe()
	if err != nil {
		return err
	}

	go n.gossipPublisher(ctx, topic)
	go n.gossipSubscriber(ctx, sub)

	StartLocalDispatcher(n.app, h)

	// Hub-mode extras: track connect/disconnect events into the local peers.db and run
	// the periodic health-check ping loop.
	if n.app.Config.ServerMode.Enabled && n.app.DB != nil {
		h.Network().Notify(&ConnNotifee{app: n.app})
		go startServerPingLoop(ctx, n.app, h)
	}

	return nil
}

func (n *NetworkNode) setupStreams() {
	n.host.SetStreamHandler(GPUProtocolID, func(s network.Stream) {
		defer s.Close()
		buf := make([]byte, 1024)
		nRead, err := s.Read(buf)
		if err != nil {
			return
		}
		res := fmt.Sprintf("ACK: %s", string(buf[:nRead]))
		s.Write([]byte(res))

		// Deliberately no longer touches st.requests/successCount. This protocol carries
		// health-check pings only (the hub pings every peer every check_interval_sec,
		// default 30s), so counting them made "requests" a function of swarm size and
		// uptime rather than of work performed. On a long-lived relay it dwarfed everything
		// else -- 830,247 "requests" alongside 0 tokens, which is simply what months of
		// ping traffic looks like once it is mistaken for API traffic. Inference requests
		// are counted where they are actually served: proxyToLocalVLLMDirect for this
		// node's own gateway, and the ProxyProtocolID handler below for work forwarded in
		// from peers.
	})

	n.host.SetStreamHandler(ProxyProtocolID, func(s network.Stream) {
		defer s.Close()

		var targetPort uint16
		if err := binary.Read(s, binary.BigEndian, &targetPort); err != nil {
			n.app.TUI.AddLog("[ERROR]", fmt.Sprintf("Proxy stream target port read error: %v", err))
			return
		}

		// The mooncake-proxy tunnel exists solely to forward vLLM inference
		// requests and Mooncake KV-transfer bootstrap calls between peers.
		// Any peer that can open a libp2p stream to this node controls
		// targetPort, so without an allowlist a malicious/modified peer
		// could redirect the raw HTTP request to any localhost service
		// (e.g. Ray's unauthenticated dashboard/job-submission API on
		// 8275), turning this into a remote code execution pivot across
		// the whole swarm.
		allowedPorts := map[uint16]bool{
			uint16(n.app.Config.VLLM.Port):                  true,
			uint16(n.app.Config.VLLM.MooncakeBootstrapPort): true,
		}
		// The comfy bridge accepts one fixed job format and runs only the operator's own
		// workflow template, so allowing it does not reopen the any-local-service pivot the
		// allowlist exists to close. It is only listed when ComfyUI is enabled on this node.
		if n.app.Comfy != nil {
			allowedPorts[uint16(n.app.Config.Comfy.BridgePort)] = true
		}
		if !allowedPorts[targetPort] {
			// Logged through both channels deliberately: TUI.AddLog is an in-memory
			// ring buffer (lost on restart, not visible outside the dashboard),
			// while logError goes to stdout/slog so `docker logs`/the host's log
			// driver retains a durable, restart-surviving audit trail of rejected
			// proxy-tunnel attempts and which peer made them.
			msg := fmt.Sprintf("Rejected proxy stream from %s to disallowed local port %d", s.Conn().RemotePeer(), targetPort)
			n.app.TUI.AddLog("[WARN]", msg)
			logError("[security] %s", msg)
			errResp := &http.Response{
				StatusCode: http.StatusForbidden,
				Body:       io.NopCloser(strings.NewReader(fmt.Sprintf("target port %d is not allowed", targetPort))),
			}
			errResp.Write(s)
			return
		}

		req, err := http.ReadRequest(bufio.NewReader(s))
		if err != nil {
			return
		}

		req.URL.Scheme = "http"
		req.URL.Host = fmt.Sprintf("127.0.0.1:%d", targetPort)
		req.RequestURI = ""

		// Inference work forwarded in from a peer is real work this node performs, and it was
		// previously invisible in the stats: tokens still showed up (sys.go scrapes them from
		// vLLM's own Prometheus counters, which do not care who asked) but the request count
		// did not, because nothing on this path ever touched Stats. A node doing nothing but
		// serving forwarded requests therefore reported tokens against zero requests -- e.g.
		// 26,686 tokens / 0 requests / 0 success on a live node.
		//
		// Only inference counts: the same tunnel also carries Mooncake KV-transfer bootstrap
		// calls (allowlisted on MooncakeBootstrapPort above), which are internal cache
		// plumbing rather than API requests, and vLLM's own /health and /v1/models probes.
		isInference := targetPort == uint16(n.app.Config.VLLM.Port) && strings.Contains(req.URL.Path, "/completions")
		// Text arriving over the tunnel must not land on a machine whose GPU now belongs to
		// ComfyUI (vLLM is asleep there), and while it is in flight the machine must not
		// switch. EnterText does both; 503 makes the sender try another machine.
		if isInference {
			if !n.app.Comfy.EnterText() {
				errResp := &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Body:       io.NopCloser(strings.NewReader("this machine is running ComfyUI; text is served by other machines")),
				}
				errResp.Write(s)
				return
			}
			defer n.app.Comfy.ExitText()
		}

		if isInference {
			n.app.TUI.UpdateStats(func(st *Stats) {
				st.requests++
				st.decode++
			})
		}

		// A workflow job can legitimately run longer than a chat completion, so the bridge
		// gets the job timeout plus slack instead of the 60s used for vLLM calls.
		reqTimeout := 60 * time.Second
		if n.app.Comfy != nil && targetPort == uint16(n.app.Config.Comfy.BridgePort) {
			// job time + a possible engine switch (ComfyUI start-up) + the cap check.
			reqTimeout = time.Duration(n.app.Config.Comfy.TimeoutSec+n.app.Config.Comfy.StartupTimeoutSec+30) * time.Second
		}
		client := &http.Client{Timeout: reqTimeout}
		resp, err := client.Do(req)
		if err != nil {
			if isInference {
				n.app.TUI.UpdateStats(func(st *Stats) { st.errorCount++ })
			}
			errResp := &http.Response{
				StatusCode: http.StatusBadGateway,
				Body:       io.NopCloser(strings.NewReader(fmt.Sprintf("Failed to reach local port %d: %v", targetPort, err))),
			}
			errResp.Write(s)
			return
		}
		defer resp.Body.Close()

		if isInference {
			n.app.TUI.UpdateStats(func(st *Stats) {
				if resp.StatusCode == http.StatusOK {
					st.successCount++
				} else {
					st.errorCount++
				}
			})
		}

		resp.Write(s)
	})

	// Serves this node's hub API to peers over libp2p. See HubAPIProtocolID for why the hub
	// API moved off plain HTTP. Requests are framed as ordinary HTTP so the very same
	// http.ServeMux that answers local callers answers peers too -- no duplicate routing, and
	// no second definition of the wire format to keep in sync.
	n.host.SetStreamHandler(HubAPIProtocolID, func(s network.Stream) {
		defer s.Close()
		_ = s.SetDeadline(time.Now().Add(30 * time.Second))

		req, err := http.ReadRequest(bufio.NewReader(s))
		if err != nil {
			return
		}

		mux := n.app.HubMux
		if mux == nil {
			// Reached a node that is not running in hub mode. Answer rather than hanging up,
			// so the caller can log something actionable instead of a bare stream error.
			(&http.Response{
				StatusCode: http.StatusNotFound,
				ProtoMajor: 1, ProtoMinor: 1,
				Body: io.NopCloser(strings.NewReader(`{"error":"hub mode is not enabled on this node"}`)),
			}).Write(s)
			return
		}

		// Only the read-only hub API is reachable this way. The debug endpoints mutate cluster
		// state (reset_stats wipes every peer's contribution totals), and while swarm
		// membership is a real trust boundary it is a much weaker one than "an operator with
		// access to this machine" -- every node holds the same swarm.key, so exposing them
		// here would let any node, or anyone who obtained the key, wipe the whole cluster's
		// history remotely. They stay local-HTTP only.
		if !strings.HasPrefix(req.URL.Path, "/hub/api/") || strings.HasPrefix(req.URL.Path, "/hub/api/debug/") {
			(&http.Response{
				StatusCode: http.StatusForbidden,
				ProtoMajor: 1, ProtoMinor: 1,
				Body: io.NopCloser(strings.NewReader(`{"error":"path not served over libp2p"}`)),
			}).Write(s)
			return
		}

		rec := &streamResponseWriter{header: http.Header{}, body: &bytes.Buffer{}}
		mux.ServeHTTP(rec, req)
		if rec.code == 0 {
			rec.code = http.StatusOK
		}
		(&http.Response{
			StatusCode:    rec.code,
			ProtoMajor:    1,
			ProtoMinor:    1,
			Header:        rec.header,
			Body:          io.NopCloser(rec.body),
			ContentLength: int64(rec.body.Len()),
		}).Write(s)
	})
}

// streamResponseWriter buffers a handler's output so it can be written back as a single
// http.Response over a libp2p stream. Buffering (rather than writing through) is deliberate:
// http.Response.Write needs ContentLength up front to avoid chunked encoding, and hub API
// responses are small JSON documents where holding one in memory costs nothing.
type streamResponseWriter struct {
	header http.Header
	body   *bytes.Buffer
	code   int
}

func (w *streamResponseWriter) Header() http.Header       { return w.header }
func (w *streamResponseWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.body.Write(b)
}
func (w *streamResponseWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}

// FetchHubAPI requests one hub API path from a hub peer over libp2p and returns the raw JSON.
// Seeds are tried in configured order and the first that answers wins, matching how
// resolveSeedAddrs treats them: an entry point, not a runtime single point of failure.
func (n *NetworkNode) FetchHubAPI(ctx context.Context, path string) ([]byte, error) {
	seeds, err := n.resolveSeedAddrs()
	if err != nil {
		return nil, err
	}
	if len(seeds) == 0 {
		return nil, fmt.Errorf("no hub seed configured (p2p.server_address / server_addresses)")
	}

	var lastErr error
	for _, seed := range seeds {
		if seed.ID == n.host.ID() {
			// We are the hub: answer from our own mux instead of dialling ourselves.
			if n.app.HubMux == nil {
				lastErr = fmt.Errorf("hub mode not enabled locally")
				continue
			}
			req, err := http.NewRequestWithContext(ctx, "GET", "http://localhost"+path, nil)
			if err != nil {
				return nil, err
			}
			rec := &streamResponseWriter{header: http.Header{}, body: &bytes.Buffer{}}
			n.app.HubMux.ServeHTTP(rec, req)
			return rec.body.Bytes(), nil
		}

		body, err := n.fetchHubAPIFromPeer(ctx, seed.ID, path)
		if err != nil {
			lastErr = err
			continue
		}
		return body, nil
	}
	return nil, lastErr
}

func (n *NetworkNode) fetchHubAPIFromPeer(ctx context.Context, pid peer.ID, path string) ([]byte, error) {
	stream, err := n.host.NewStream(ctx, pid, HubAPIProtocolID)
	if err != nil {
		return nil, fmt.Errorf("open hub-api stream to %s: %w", pid.String()[:8], err)
	}
	defer stream.Close()
	_ = stream.SetDeadline(time.Now().Add(15 * time.Second))

	req, err := http.NewRequest("GET", "http://hub"+path, nil)
	if err != nil {
		return nil, err
	}
	if err := req.Write(stream); err != nil {
		return nil, err
	}

	resp, err := http.ReadResponse(bufio.NewReader(stream), req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("hub returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return body, nil
}

// bootstrapNode joins the Kademlia DHT and connects to every configured seed address.
func (n *NetworkNode) bootstrapNode(ctx context.Context, kademlia *dht.IpfsDHT, seedAddrs []peer.AddrInfo) {
	if err := kademlia.Bootstrap(ctx); err != nil {
		n.app.TUI.AddLog("[ERROR]", fmt.Sprintf("DHT Bootstrap failed: %v", err))
	}

	for _, addrInfo := range seedAddrs {
		if err := n.host.Connect(ctx, addrInfo); err != nil {
			n.app.TUI.AddLog("[WARN]", fmt.Sprintf("Failed to connect to Bootstrap node %s: %v", addrInfo.ID, err))
		} else {
			n.app.TUI.AddLog("[INFO]", fmt.Sprintf("Connected to Bootstrap node %s and joined DHT", addrInfo.ID))
		}
	}
}

// keepAlive periodically re-dials any configured seed that is not currently connected.
// keepAlive periodically repairs this node's own connections in the background, so a
// dropped connection (network blip, a peer or relay restarting, ...) is already fixed by
// the time a real request needs it, instead of that request being the first thing to
// discover the problem and fail. Previously this only covered the bootstrap/relay seeds --
// a connection to an ordinary peer that dropped was never proactively redialed at all, so
// recovering it required either a fresh gossip broadcast happening to arrive or a live
// dispatch attempt to trigger a dial (which is the request the operator was already waiting
// on), and in practice that meant an operator restarting the node by hand to "fix" it.
//
// Peers come from TUI.GetPeers(), which already only returns peers seen via gossip in the
// last 90s -- so a genuinely offline peer naturally ages out of this loop on its own within
// that window rather than being redialed forever, no separate bookkeeping needed. Connect
// failures for ordinary peers are deliberately NOT logged (unlike the seed case, this can be
// many peers every cycle, and most transient failures are routine/expected -- logging all of
// them would flood the 300-line ring buffer and bury the WARN/PROXY lines that actually need
// attention, a problem already hit once today with unrelated high-frequency log lines). A
// successful reconnect IS logged: that's the actionable "self-healing just happened" signal.
func (n *NetworkNode) keepAlive(seedAddrs []peer.AddrInfo) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for range ticker.C {
		for _, addrInfo := range seedAddrs {
			if n.host.Network().Connectedness(addrInfo.ID) != network.Connected {
				n.clearDialBackoff(addrInfo.ID)
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				if err := n.host.Connect(ctx, addrInfo); err != nil {
					n.app.TUI.AddLog("[WARN]", fmt.Sprintf("Reconnecting to Bootstrap node %s failed: %v", addrInfo.ID, err))
				} else {
					n.app.TUI.AddLog("[INFO]", fmt.Sprintf("Reconnected to Bootstrap node %s", addrInfo.ID))
				}
				cancel()
			}
		}

		for id, info := range n.app.TUI.GetPeers() {
			pid, err := peer.Decode(id)
			if err != nil || pid == n.host.ID() {
				continue
			}
			if n.host.Network().Connectedness(pid) == network.Connected {
				continue
			}
			n.clearDialBackoff(pid)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err = n.host.Connect(ctx, peer.AddrInfo{ID: pid})
			cancel()
			if err == nil {
				n.app.TUI.AddLog("[INFO]", fmt.Sprintf("Reconnected to peer %s (%s)", id[:8], info.Summary))
			}
		}
	}
}

// hasNoPublicInterfaceAddr reports whether this machine has no public IP address on any
// local interface, i.e. it cannot be dialed directly from the internet and must go through a
// relay. That is the ordinary situation for a home or office machine: its interfaces carry
// only RFC1918 addresses (192.168.x, 10.x, 172.16-31.x) and the router holds the public one.
//
// Deliberately reads interfaces rather than host.Addrs(): this has to be decided *before*
// libp2p.New, because forcing reachability is a construction-time option, and the whole
// point is to avoid waiting for the host to work it out at runtime.
//
// A NAT'd machine with a port-forward is genuinely reachable yet still has no public
// interface address, so it is detected as NAT'd here. That errs the safe way -- it would use
// a relay it does not strictly need, which works, just with an extra hop -- and an operator
// in that position sets announce_addr, which takes precedence over this entirely. Loopback
// and link-local addresses are ignored; they say nothing about external reachability.
func hasNoPublicInterfaceAddr() bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		// Can't tell. Assume not NAT'd and let libp2p's own detection decide, rather than
		// forcing a relay path onto a node that may not need one.
		return false
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		default:
			continue
		}
		if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
			continue
		}
		if !ip.IsPrivate() {
			return false // a genuinely public address exists
		}
	}
	return true
}

// clearDialBackoff drops libp2p's dial-backoff record for one peer, so the reconnect
// attempt that follows actually dials instead of being refused offline.
//
// libp2p backs a peer off after its addresses all fail, for BackoffBase + tries^2 seconds
// (quadratic, capped at 5 minutes), and only clears that record on a *successful* dial.
// While it's in effect, Connect() returns "dial backoff" immediately without touching the
// network -- so a peer that hit a rough patch stays locked out for minutes after the
// network itself has recovered, and the retry loop above cannot heal it, because every
// attempt is refused before it reaches the wire. That is exactly why restarting a node
// "fixed" connectivity during debugging: a restart builds a fresh Swarm whose backoff
// table is empty. This does the same thing without the restart.
//
// Deliberately bounded rather than blanket-disabling backoff: it only runs from the 15s
// keepAlive loop, only for peers that are currently disconnected, and (for the ordinary-peer
// case) only for peers that broadcast gossip within the last 90s -- i.e. peers with recent
// positive proof of life, which are precisely the ones a dial-failure backoff is a false
// positive for. A genuinely dead peer stops gossiping and ages out of that set, so it
// returns to being backed off normally instead of being redialed forever.
func (n *NetworkNode) clearDialBackoff(pid peer.ID) {
	// Network() is a *swarm.Swarm for any host libp2p.New builds, but that isn't part of
	// the network.Network interface contract -- fail soft rather than panicking a node if a
	// future libp2p version returns something else.
	if sw, ok := n.host.Network().(*swarm.Swarm); ok {
		sw.Backoff().Clear(pid)
	}
}

// generateVIP derives a deterministic loopback "virtual IP" from a peer ID: every node in
// the swarm computes the exact same value for the same peer ID (pure function of the ID
// string, nothing machine-specific), so it works as a swarm-wide symbolic alias -- "dial
// this address" means the same thing on any node that has also learned about that peer,
// each running its own local tunnel behind that same address. It is NOT a real network path:
// see startLocalProxyForPeer for what a connection to it actually does.
func generateVIP(peerID string) string {
	hash := sha256.Sum256([]byte(peerID))

	// Uses the whole 127.0.0.0/8 loopback block (three free octets) plus the full
	// unprivileged port range, rather than only the last octet and 254 ports. This is the
	// same trick cryptocurrency addresses rely on: collisions aren't eliminated -- they
	// can't be, since every node in the swarm must independently compute the identical VIP
	// for a given peer with no central allocator, which forces this to stay a pure,
	// coordination-free function of the peer ID -- but the output space is widened far
	// enough that the birthday-bound probability becomes astronomically small instead of
	// merely small.
	//
	// Old space: 254 x 254 = 64,516 (50% collision risk by ~300 nodes, per the birthday
	// bound n ~ sqrt(space)). New space: 256^3 x 64,512 =~ 1.08 x 10^12 (50% risk not
	// reached until ~1.2 million nodes -- for scale, that is roughly the same regime the
	// 128-bit random component of a UUIDv4 operates in).
	ip2, ip3, ip4 := hash[0], hash[1], hash[2]
	// 127.0.0.1 is excluded: every node's own gateway/vLLM/web listeners already live
	// there, so a VIP landing on it would silently collide with real local services
	// instead of just another VIP's listener.
	if ip2 == 0 && ip3 == 0 && ip4 == 1 {
		ip4 = 2
	}
	port := 1024 + int(binary.BigEndian.Uint16(hash[3:5]))%(65536-1024)
	return fmt.Sprintf("127.%d.%d.%d:%d", ip2, ip3, ip4, port)
}

// startLocalProxyForPeer gives external, non-libp2p-aware local processes -- concretely,
// vLLM's own Mooncake KV-transfer connector, configured with kv_role "kv_both" -- a plain
// dialable host:port for a given remote peer, without needing to know that peer's real
// network address or speak libp2p themselves. It is NOT an alternate network path: whether
// the underlying libp2p connection to that peer succeeds still depends on exactly the same
// reachability/relay conditions as any other stream this node opens. This is purely a local
// convenience wrapper around calls this codebase already makes directly elsewhere.
//
// The listener is a plain net/http reverse proxy onto this node's own OpenAI-gateway
// /mooncake_kv/ endpoint (handleKVTunnel in proxy.go), which already correctly proxies
// arbitrary HTTP requests to a peer's local port over a libp2p ProxyProtocolID stream
// (including HTTP keep-alive, multiple requests per connection, etc. -- net/http/httputil
// handles that for free). Earlier this tunneled a single connection directly into
// GPUProtocolID with a raw io.Copy pipe; that handler only exchanges one HTTP request/
// response per libp2p stream and then closes it (see setupStreams), so a persistent local
// TCP connection making more than one request over its lifetime -- normal HTTP/Mooncake
// client behavior -- would break after the first exchange. Routing through the existing
// /mooncake_kv/ handler via a real reverse proxy avoids reimplementing (and
// re-mismatching) that request/response framing a second time.
func (n *NetworkNode) startLocalProxyForPeer(targetPeerID string) (string, error) {
	vip := generateVIP(targetPeerID)
	if _, loaded := n.activeProxies.LoadOrStore(targetPeerID, vip); loaded {
		return vip, nil
	}

	listener, err := net.Listen("tcp", vip)
	if err != nil {
		n.activeProxies.Delete(targetPeerID)
		return "", err
	}

	n.app.TUI.AddLog("[INFO]", fmt.Sprintf("Created local VIP proxy for peer %s -> %s", targetPeerID[:8], vip))

	gatewayPort := n.app.Config.ProxyPort
	mooncakePort := n.app.Config.VLLM.MooncakeBootstrapPort
	pathPrefix := fmt.Sprintf("/mooncake_kv/%s/%d", targetPeerID, mooncakePort)

	target := &url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", gatewayPort)}
	rp := httputil.NewSingleHostReverseProxy(target)
	baseDirector := rp.Director
	rp.Director = func(req *http.Request) {
		baseDirector(req)
		req.URL.Path = pathPrefix + req.URL.Path
		req.Host = target.Host
	}
	rp.ErrorLog = nil // avoid stdlib's default os.Stderr logging fighting the TUI's alt-screen

	srv := &http.Server{Handler: rp}
	go func() {
		if err := srv.Serve(listener); err != nil && err != http.ErrServerClosed {
			n.app.TUI.AddLog("[WARN]", fmt.Sprintf("VIP proxy for peer %s stopped: %v", targetPeerID[:8], err))
		}
	}()

	return vip, nil
}

// filterAdvertisedAddrs decides which of this host's addresses are worth telling anyone
// about -- used both as the libp2p.AddrsFactory (governs what the identify protocol
// advertises to every connecting peer, and what host.Addrs() itself returns) and by
// selectBestAddr (picks one for our own gossip payload's display field). host.Addrs()
// enumerates every address libp2p believes it's listening on, in whatever order its
// internal interface enumeration happens to produce -- on a machine with virtual adapters
// (Docker bridges, VPN tunnels, Hyper-V/VirtualBox switches, ...) that order has no relation
// to which address is actually useful to a remote peer, and blindly trusting it was observed
// advertising loopback (127.0.0.1) and Docker bridge gateways (172.17.0.1, 172.18.0.2) --
// each meaningless outside the machine/container that owns it, and exactly the "virtual IP"
// a peer dialing us would fail against.
//
// Loopback/link-local/unspecified addresses are never useful to a remote peer and are
// dropped outright. Everything else is kept (a private-range address is still genuinely
// useful to a same-LAN peer, so it isn't discarded, only deprioritized) with public
// addresses sorted first, since those are the ones most likely to work for a peer outside
// our own network. If filtering would leave nothing at all (e.g. a machine that is
// legitimately loopback-only), the original list is returned unfiltered rather than
// advertising no address at all.
func filterAdvertisedAddrs(addrs []multiaddr.Multiaddr) []multiaddr.Multiaddr {
	var public, private []multiaddr.Multiaddr
	for _, a := range addrs {
		ipStr, err := a.ValueForProtocol(multiaddr.P_IP4)
		if err != nil {
			ipStr, err = a.ValueForProtocol(multiaddr.P_IP6)
		}
		if err != nil {
			// Not an IP-based address at all (e.g. /p2p-circuit) -- keep it as-is,
			// sorted after direct addresses; it's not a virtual-IP candidate.
			private = append(private, a)
			continue
		}
		ip := net.ParseIP(ipStr)
		if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
			continue
		}
		if ip.IsPrivate() {
			private = append(private, a)
		} else {
			public = append(public, a)
		}
	}
	filtered := append(public, private...)
	if len(filtered) == 0 {
		return addrs
	}
	return filtered
}

// selectBestAddr picks the single multiaddr this node advertises to the swarm as its own
// contact address in our own gossip payload (GPUInfo.Addr) -- a cosmetic display field
// separate from (but filtered the same way as) what libp2p's identify protocol actually
// advertises for dialing; see filterAdvertisedAddrs.
func selectBestAddr(addrs []multiaddr.Multiaddr) multiaddr.Multiaddr {
	filtered := filterAdvertisedAddrs(addrs)
	if len(filtered) == 0 {
		return nil
	}
	return filtered[0]
}

func (n *NetworkNode) gossipPublisher(ctx context.Context, topic *pubsub.Topic) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// An operator-configured announce address wins outright over anything derived
			// from host.Addrs(). It cannot be selected by ordering alone: libp2p sorts the
			// address list after applying AddrsFactory (addrsManager.applyAddrsFactory),
			// so the announce address does not stay at the front where selectBestAddr
			// would find it. That matters beyond cosmetics -- gossipSubscriber feeds this
			// exact field into peers' Peerstores for peers they only know via gossip, so
			// publishing the container-internal address here is what left them holding an
			// address nothing could dial.
			var addr string
			if raw := strings.TrimSpace(n.app.Config.P2P.AnnounceAddr); raw != "" {
				addr = fmt.Sprintf("%s/p2p/%s", raw, n.host.ID().String())
			} else if best := selectBestAddr(n.host.Addrs()); best != nil {
				addr = fmt.Sprintf("%s/p2p/%s", best.String(), n.host.ID().String())
			}

			summary := "No GPU Detected"
			if n.app.Sys != nil {
				sums := n.app.Sys.GetGPUModelSummary()
				if len(sums) > 0 {
					summary = sums[0]
				}
			}

			if n.app != nil && n.app.TUI != nil {
				n.app.TUI.UpdateStats(func(st *Stats) {
					st.peers = len(n.host.Network().Peers())
					st.gpuSummary = summary
				})
			}

			var vm VLLMMetrics
			if n.app.Sys != nil {
				vm = n.app.Sys.GetMetrics()
			}

			var tele GPUTelemetry
			if n.app.Sys != nil {
				tele = n.app.Sys.GetGPUTelemetry()
			}

			var localStats map[string]interface{}
			if n.app != nil && n.app.TUI != nil {
				localStats = n.app.TUI.GetLocalStats()
			}

			totTok, _ := localStats["total_tokens"].(int64)
			inTok, _ := localStats["in_tokens"].(int64)
			outTok, _ := localStats["out_tokens"].(int64)
			totReq, _ := localStats["total_requests"].(int64)

			// Relay-only nodes advertise themselves so peers exclude them when choosing
			// where to dispatch inference; they contribute relaying, not GPU capacity.
			role := RoleInference
			if n.app.Config.ServerMode.RelayOnly {
				role = RoleRelay
			}

			info := GPUInfo{
				NodeID:        n.host.ID().String(),
				Addr:          addr,
				Role:          role,
				Status:        "idle",
				Timestamp:     time.Now().Unix(),
				Summary:       summary,
				// A plain, directly-dialable host:port -- not a URL with an embedded path --
				// because this value is handed straight to vLLM's own Mooncake KV-transfer
				// connector (as "mooncake_peer" in proxy.go's P/D-separated dispatch), an
				// external process that dials it as an ordinary socket and knows nothing
				// about this project's /mooncake_kv/ URL scheme. generateVIP(our own ID) is
				// deterministic, so every other node that learns about us (via this same
				// gossip broadcast) independently starts its own local tunnel behind the
				// identical address -- see startLocalProxyForPeer.
				BootstrapAddr: fmt.Sprintf("http://%s", generateVIP(n.host.ID().String())),
				EngineID:      n.host.ID().String(),
				VLLMPort:      n.app.Config.VLLM.Port,

				Engine:          n.app.Comfy.Engine(),
				ComfyCapable:    n.app.Comfy.Capable(),
				ComfyWarm:       n.app.Comfy.Warm(),
				ComfyActive:     n.app.Comfy.ActiveJobs(),
				ComfyIdleSec:    int(n.app.Comfy.IdleFor().Seconds()),
				ComfyBridgePort: comfyBridgePort(n.app),

				KVCacheUsage:   vm.KVCacheUsage,
				ActiveRequests: vm.ActiveRequests,
				PrefillSpeed:   vm.PrefillSpeed,
				GenSpeed:       vm.GenSpeed,
				AvgTTFT:        vm.AvgTTFT,

				TotalTokens:   totTok,
				InTokens:      inTok,
				OutTokens:     outTok,
				TotalRequests: totReq,

				GPUTemp:       tele.GPUTemp,
				GPUUtil:       tele.GPUUtil,
				MemUtil:       tele.MemUtil,
				VRAMUsed:      tele.VRAMUsed,
				VRAMTotal:     tele.VRAMTotal,
				PowerDraw:     tele.PowerDraw,
				PowerLimit:    tele.PowerLimit,
				FanSpeed:      tele.FanSpeed,
				DriverVersion: tele.DriverVersion,
			}

			// gossipSubscriber deliberately skips messages ReceivedFrom == our own ID (self-
			// echo suppression is correct at the network layer -- there's no reason to
			// receive our own packet back), but that had the side effect of this node never
			// appearing in its own /api/peers, /hub/api/peers, /hub/api/leaderboard, etc. --
			// every list only ever showed OTHER peers, never "me". We already built the exact
			// same GPUInfo the subscriber would process had this arrived from the network, so
			// just feed it through the same two paths directly instead of round-tripping
			// through gossip to see ourselves.
			if n.app != nil && n.app.TUI != nil {
				n.app.TUI.RecordPeerInfo(info)
			}
			if n.app.Config.ServerMode.Enabled && n.app.DB != nil {
				serverProcessGossipMessage(info, n.app)
			}

			data, err := json.Marshal(info)
			if err != nil {
				continue
			}
			topic.Publish(ctx, data)
		}
	}
}

func (n *NetworkNode) gossipSubscriber(ctx context.Context, sub *pubsub.Subscription) {
	for {
		msg, err := sub.Next(ctx)
		if err != nil {
			return
		}
		if msg.ReceivedFrom == n.host.ID() {
			continue
		}

		var info GPUInfo
		if err := json.Unmarshal(msg.Data, &info); err != nil {
			continue
		}

		n.app.TUI.RecordPeerInfo(info)
		// A bind failure here (almost always the VIP address already in use) previously left
		// no trace anywhere: startLocalProxyForPeer's error was discarded, so this node would
		// silently have no local tunnel for that peer, and only surface as an opaque
		// connection-refused from vLLM's Mooncake connector during P/D-split KV transfer, with
		// nothing in the logs pointing back here. Once bound, activeProxies short-circuits
		// every later call to a no-op, so only a genuinely stuck peer re-logs on each gossip
		// (~3s) -- acceptable, since with the widened VIP space (see generateVIP) that should
		// now be rare enough to be worth seeing rather than something to rate-limit.
		if _, err := n.startLocalProxyForPeer(info.NodeID); err != nil {
			n.app.TUI.AddLog("[WARN]", fmt.Sprintf("VIP proxy bind failed for peer %s: %v", info.NodeID[:8], err))
		}

		// GossipSub relays a peer's identity+address to nodes it has no direct libp2p
		// connection to (that's the whole point of gossip flooding across relay hops),
		// but the libp2p host's own Peerstore is only populated by actual connections --
		// it never learns about peers this way on its own. Without this, NewStream() to
		// a gossip-only-known peer fails with "no addresses" even though the peer is
		// reachable, which silently breaks remote dispatch for any node that only knows
		// its swarm-mates through gossip (e.g. everything behind a relay/NAT).
		if info.Addr != "" {
			if maddr, err := multiaddr.NewMultiaddr(info.Addr); err == nil {
				if addrInfo, err := peer.AddrInfoFromP2pAddr(maddr); err == nil && addrInfo.ID != n.host.ID() {
					n.host.Peerstore().AddAddrs(addrInfo.ID, addrInfo.Addrs, peerstore.TempAddrTTL)

					// The peer's self-reported address is frequently a private-LAN address
					// (e.g. its own 10.x.x.x) that is only dialable from inside that same
					// LAN -- gossip floods across the whole swarm regardless of network
					// boundary, so most recipients cannot reach it directly. Also register a
					// Circuit Relay v2 hop through each known bootstrap/hub seed (already a
					// live connection, and already configured as a static relay for this
					// host's own reachability via EnableAutoRelay), so the swarm dialer has
					// a real fallback path instead of failing outright with "all dials
					// failed" for every peer that isn't on the local network.
					for _, seed := range n.seedAddrs {
						if seed.ID == addrInfo.ID || seed.ID == n.host.ID() {
							continue
						}
						circuit, cErr := multiaddr.NewMultiaddr("/p2p/" + seed.ID.String() + "/p2p-circuit")
						if cErr == nil {
							n.host.Peerstore().AddAddrs(addrInfo.ID, []multiaddr.Multiaddr{circuit}, peerstore.TempAddrTTL)
						}
					}
				}
			}
		}

		// Hub mode: also persist the broadcast into the local peers.db. Because every
		// hub subscribes to this same network-wide topic, each one converges to the same
		// view independently -- no hub-to-hub replication is needed.
		if n.app.Config.ServerMode.Enabled && n.app.DB != nil {
			serverProcessGossipMessage(info, n.app)
		}

		// Deliberately worded "peer's GPU", not bare "GPU:" -- a relay-only node runs no
		// GPU workload of its own, but every peer's telemetry broadcast still flows through
		// this same log line, so its System Logs fill up with "GPU: Quadro RTX 4000..." at
		// gossip frequency (every ~3s per peer). A user who chose relay-only specifically to
		// avoid GPU usage and then sees "GPU" scrolling through their own node's log reads
		// that as "it's running on GPU after all" -- this node's process/GPU-utilization
		// telemetry says otherwise, but a log line is what people actually watch.
		n.app.TUI.AddLog("[GOSSIP]", fmt.Sprintf("Received broadcast from %s (peer's GPU: %s)", info.NodeID[:8], info.Summary))
	}
}

func (n *NetworkNode) Stop() {
	if n.cancel != nil {
		n.cancel()
	}
	if n.host != nil {
		n.host.Close()
	}
}
