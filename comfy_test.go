// Copyright 2026 LHU CSIE DCLAB (yuanyi) Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
)

// ---- pure logic ------------------------------------------------------------------------

func TestComfyAllowanceRoundsDown(t *testing.T) {
	want := map[int]int{0: 0, 1: 0, 2: 1, 3: 1, 4: 2, 5: 2, 6: 3, 7: 3, 10: 5}
	for n, w := range want {
		if got := comfyAllowance(n, 0.5); got != w {
			t.Errorf("N=%d: allowance %d, want %d", n, got, w)
		}
	}
	// The ratio can be lowered, never raised past one half.
	if got := comfyAllowance(10, 0.2); got != 2 {
		t.Errorf("ratio 0.2 of 10 = %d, want 2", got)
	}
	if got := comfyAllowance(10, 0.9); got != 5 {
		t.Errorf("ratio 0.9 must be clamped to half, got %d", got)
	}
}

func TestClusterCounts(t *testing.T) {
	peers := map[string]GPUInfo{
		"p1":    {Summary: "gpu", Engine: EngineComfy},
		"p2":    {Summary: "gpu", Engine: EngineVLLM},
		"p3":    {Summary: "gpu"}, // old build: no Engine field -> a vLLM machine
		"relay": {Summary: "gpu", Role: RoleRelay, Engine: EngineComfy},
		"nogpu": {Summary: "No GPU Detected", Engine: EngineComfy},
		"p4":    {Summary: "gpu", Engine: EngineToVLLM, ComfyWarm: true},
	}
	n, members := clusterCounts("me", EngineVLLM, false, peers)
	if n != 5 { // me, p1, p2, p3, p4 (relay and no-GPU are not machines)
		t.Fatalf("N = %d, want 5", n)
	}
	if len(members) != 2 { // p1 (comfy) and p4 (still releasing counts until it is back)
		t.Fatalf("comfy members = %+v", members)
	}
	n, members = clusterCounts("me", EngineToComfy, false, peers)
	if n != 5 || len(members) != 3 {
		t.Fatalf("self switching must count: n=%d members=%d", n, len(members))
	}
}

func TestLosesCapTieBreakIsDeterministic(t *testing.T) {
	set := []comfyMember{{ID: "c"}, {ID: "a", Keep: false}, {ID: "z", Keep: true}, {ID: "b"}}
	// allowance 2: z (has work) and then a (lowest id) stay; b and c give way.
	losers := map[string]bool{}
	for _, id := range []string{"a", "b", "c", "z"} {
		if losesCapTieBreak(id, set, 2) {
			losers[id] = true
		}
	}
	if len(losers) != 2 || !losers["b"] || !losers["c"] {
		t.Fatalf("losers = %v, want exactly b and c", losers)
	}
	if losesCapTieBreak("a", set, 4) {
		t.Fatal("nobody loses when everyone fits")
	}
	if !losesCapTieBreak("a", set, 0) {
		t.Fatal("allowance 0: everyone loses")
	}
}

func TestRankComfyCands(t *testing.T) {
	in := []comfyCand{
		{PeerID: "e", Engine: EngineVLLM},                         // idle vLLM -> switch (tier 2)
		{PeerID: "0-textbusy", Engine: EngineVLLM, TextActive: 3}, // serving text: NEVER a candidate
		{PeerID: "c-cold", Engine: EngineComfy},                   // comfy, idle, cold
		{PeerID: "b-warm", Engine: EngineComfy, Warm: true},
		{PeerID: "d-running", Engine: EngineComfy, Warm: true, Active: 1},
		{PeerID: "f-switching", Engine: EngineToComfy},
		{PeerID: "g-releasing", Engine: EngineToVLLM},
		{Local: true, Engine: EngineComfy},                    // cold, local
		{PeerID: "a-warm", Engine: EngineComfy, Warm: true},   // same tier as b-warm
		{PeerID: "h-justsent", Engine: EngineVLLM, Active: 1}, // reserved: treated as busy
	}
	names := func(cs []comfyCand) string {
		var out []string
		for _, c := range cs {
			if c.Local {
				out = append(out, "local")
			} else {
				out = append(out, c.PeerID)
			}
		}
		return strings.Join(out, ",")
	}
	if got := names(rankComfyCands(in, true)); got != "a-warm,b-warm,local,c-cold,e" {
		t.Fatalf("under the cap: %s", got)
	}
	// At the cap no machine may be switched; machines already on ComfyUI still serve.
	if got := names(rankComfyCands(in, false)); got != "a-warm,b-warm,local,c-cold" {
		t.Fatalf("at the cap: %s", got)
	}
	// Local wins only inside a tier: a warm remote beats a cold local.
	r := rankComfyCands([]comfyCand{{Local: true, Engine: EngineComfy}, {PeerID: "x", Engine: EngineComfy, Warm: true}}, true)
	if r[0].Local {
		t.Fatal("warm remote must beat cold local")
	}
	r = rankComfyCands([]comfyCand{{PeerID: "x", Engine: EngineComfy, Warm: true}, {Local: true, Engine: EngineComfy, Warm: true}}, true)
	if !r[0].Local {
		t.Fatal("local must win a tie within a tier")
	}
}

func TestTextOrderingAndRoles(t *testing.T) {
	if !servesText("") || !servesText(EngineVLLM) || servesText(EngineComfy) || servesText(EngineToComfy) || servesText(EngineToVLLM) {
		t.Fatal("only vllm (or unset) machines serve text")
	}
	peers := map[string]GPUInfo{"busy": {ActiveRequests: 2}, "idle1": {}, "idle2": {}}
	got := orderPeersForText([]string{"busy", "idle1", "idle2"}, peers)
	if strings.Join(got, ",") != "idle1,idle2,busy" {
		t.Fatalf("order = %v", got)
	}
	seen := map[string]bool{}
	for attempt := 1; attempt <= 2; attempt++ {
		seen[pickTextPeer(got, 2, 7, attempt)] = true
	}
	if len(seen) != 2 || !seen["idle1"] || !seen["idle2"] {
		t.Fatalf("attempts 1-2 should cover both idle peers, got %v", seen)
	}
	if pickTextPeer(got, 2, 7, 3) != "busy" {
		t.Fatal("attempt 3 should fall to the busy one")
	}
	if pickTextPeer(got, 0, 3, 1) == "" {
		t.Fatal("no idle peer: plain rotation")
	}
	if !anyPeerHasComfy(map[string]GPUInfo{"x": {ComfyCapable: true}}) || anyPeerHasComfy(peers) {
		t.Fatal("anyPeerHasComfy")
	}
}

func TestRenderWorkflow(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "w.json")
	os.WriteFile(p, []byte(`{"1":{"class_type":"X","inputs":{"text":"a {{prompt}} b","neg":"{{negative}}","seed":"{{seed}}","ckpt":"{{ckpt}}","n":[1,"{{prompt}}"]}}}`), 0o644)
	seed := int64(42)
	wf, err := renderWorkflow(p, ComfyJob{Prompt: `cat "quoted"`, Negative: "blur", Seed: &seed}, "m.safetensors")
	if err != nil {
		t.Fatal(err)
	}
	in := wf["1"].(map[string]any)["inputs"].(map[string]any)
	if in["text"] != `a cat "quoted" b` || in["neg"] != "blur" || in["ckpt"] != "m.safetensors" {
		t.Fatalf("inputs = %v", in)
	}
	if n, ok := in["seed"].(int64); !ok || n != 42 {
		t.Fatalf("seed must be a number, got %T %v", in["seed"], in["seed"])
	}
	if in["n"].([]any)[1] != `cat "quoted"` {
		t.Fatalf("nested replacement failed: %v", in["n"])
	}
	if _, err := json.Marshal(wf); err != nil {
		t.Fatal(err)
	}
	a, _ := renderWorkflow(p, ComfyJob{Prompt: "x"}, "")
	b, _ := renderWorkflow(p, ComfyJob{Prompt: "x"}, "")
	if a["1"].(map[string]any)["inputs"].(map[string]any)["seed"] == b["1"].(map[string]any)["inputs"].(map[string]any)["seed"] {
		t.Fatal("random seeds should differ")
	}
	if _, err := renderWorkflow(filepath.Join(dir, "missing.json"), ComfyJob{}, ""); err == nil {
		t.Fatal("missing template must error")
	}
}

func TestLastUserText(t *testing.T) {
	cases := []struct{ body, want string }{
		{`{"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"x"},{"role":"user","content":" last "}]}`, "last"},
		{`{"messages":[{"role":"user","content":[{"type":"text","text":"a"},{"type":"image_url"},{"type":"text","text":"b"}]}]}`, "a\nb"},
		{`{"prompt":"plain"}`, "plain"},
		{`{"messages":[{"role":"system","content":"s"}]}`, ""},
	}
	for _, c := range cases {
		var m map[string]any
		json.Unmarshal([]byte(c.body), &m)
		if got := lastUserText(m); got != c.want {
			t.Errorf("%s -> %q, want %q", c.body, got, c.want)
		}
	}
}

func TestComfyConfigDefaults(t *testing.T) {
	cfg := &ClientConfig{WebPort: 50007, ProxyPort: 50006}
	cfg.VLLM = VLLMConfig{Port: 8100, MooncakeBootstrapPort: 8998, GpuMemoryUtilization: 0.9}
	cfg.Comfy = ComfyConfig{Enabled: true, MaxRatio: 0.9}
	applyComfyDefaults(cfg)
	if cfg.Comfy.MaxRatio != 0.5 {
		t.Fatalf("max_ratio = %v, must be clamped to 0.5", cfg.Comfy.MaxRatio)
	}
	if cfg.VLLM.GpuMemoryUtilization != 0.9 {
		t.Fatal("one engine per machine: vLLM keeps its full memory budget")
	}
	if cfg.Comfy.ModelName != "comfyui10s" || cfg.Comfy.Port != 8188 || cfg.Comfy.BridgePort != 50009 ||
		cfg.Comfy.SleepLevel != 1 || cfg.Comfy.QueueWaitSec != 60 {
		t.Fatalf("defaults = %+v", cfg.Comfy)
	}
	cfg.Comfy.MaxRatio = 0.25
	cfg.Comfy.SleepLevel = 7
	applyComfyDefaults(cfg)
	if cfg.Comfy.MaxRatio != 0.25 || cfg.Comfy.SleepLevel != 1 {
		t.Fatalf("lower ratio is kept, bad sleep level reset: %+v", cfg.Comfy)
	}
	cfg.Comfy.Port = 8100 // collides with vLLM
	applyComfyDefaults(cfg)
	if cfg.Comfy.Port == cfg.VLLM.Port {
		t.Fatal("comfy port must not collide with vLLM's")
	}
}

func TestVLLMSleepFlagsOnlyWhenEnabled(t *testing.T) {
	cfg := &ClientConfig{}
	if env, args := vllmSleepFlags(cfg); env != nil || args != nil {
		t.Fatal("comfy disabled: vLLM command line must not change")
	}
	cfg.Comfy.Enabled = true
	env, args := vllmSleepFlags(cfg)
	if len(env) != 1 || env[0] != "VLLM_SERVER_DEV_MODE=1" || len(args) != 1 || args[0] != "--enable-sleep-mode" {
		t.Fatalf("env=%v args=%v", env, args)
	}
}

func TestShippedConfigsParseAndComfyIsOffByDefault(t *testing.T) {
	cfg, err := LoadOrCreateConfig("config.json")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Comfy.Enabled {
		t.Fatal("comfy must be opt-in")
	}
	if cfg.VLLM.GpuMemoryUtilization != 0.75 {
		t.Fatalf("existing vLLM budget changed: %v", cfg.VLLM.GpuMemoryUtilization)
	}
	if NewComfyManager(NewApp(cfg)) != nil {
		t.Fatal("no manager expected while disabled")
	}
	cfg, err = LoadOrCreateConfig(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Comfy.Enabled || cfg.Comfy.ModelName != "comfyui10s" || cfg.Comfy.MaxRatio != 0.5 || cfg.VLLM.GpuMemoryUtilization != 0.9 {
		t.Fatalf("default config comfy=%+v util=%v", cfg.Comfy, cfg.VLLM.GpuMemoryUtilization)
	}
}

func TestTextGate(t *testing.T) {
	var nilMgr *ComfyManager
	if !nilMgr.EnterText() || !nilMgr.TextAllowed() || nilMgr.Engine() != "" || nilMgr.Capable() {
		t.Fatal("nil manager must behave like a plain vLLM node")
	}
	nilMgr.ExitText()

	n := newTestNode(t, true, 0, nil)
	m := n.app.Comfy
	if !m.EnterText() || !m.EnterText() || m.TextInflight() != 2 {
		t.Fatal("vllm role admits text")
	}
	m.ExitText()
	m.ExitText()
	m.ExitText() // extra exit must not go negative
	if m.TextInflight() != 0 {
		t.Fatalf("inflight = %d", m.TextInflight())
	}
	m.setRole(EngineComfy)
	if m.EnterText() || m.TextAllowed() {
		t.Fatal("comfy role must refuse text")
	}
}

// ---- fakes -----------------------------------------------------------------------------

// fakeVLLM records sleep/wake calls and can be told to fail.
type fakeVLLM struct {
	mu       sync.Mutex
	sleeps   int
	wakes    int
	sleepErr error
	wakeFail int // fail this many wake calls first
}

func (f *fakeVLLM) Sleep(ctx context.Context, level int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sleepErr != nil {
		return f.sleepErr
	}
	f.sleeps++
	return nil
}

func (f *fakeVLLM) Wake(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.wakeFail > 0 {
		f.wakeFail--
		return errors.New("wake failed")
	}
	f.wakes++
	return nil
}

func (f *fakeVLLM) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sleeps, f.wakes
}

// fakeComfy implements the ComfyUI endpoints the agent uses.
type fakeComfy struct {
	srv      *httptest.Server
	port     int
	jobs     atomic.Int32
	delay    time.Duration
	down     atomic.Bool // /system_stats answers 500: ComfyUI "never comes up"
	failNext atomic.Bool
	mu       sync.Mutex
	started  map[string]time.Time
	lastBody map[string]any
}

func newFakeComfy(t *testing.T, delay time.Duration) *fakeComfy {
	f := &fakeComfy{delay: delay, started: map[string]time.Time{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/system_stats", func(w http.ResponseWriter, r *http.Request) {
		if f.down.Load() {
			w.WriteHeader(500)
			return
		}
		w.Write([]byte("{}"))
	})
	mux.HandleFunc("/free", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("{}")) })
	mux.HandleFunc("/prompt", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if f.failNext.Swap(false) {
			w.WriteHeader(400)
			w.Write([]byte(`{"error":{"message":"Value not in list: ckpt_name"}}`))
			return
		}
		id := fmt.Sprintf("job-%d", f.jobs.Add(1))
		f.mu.Lock()
		f.started[id] = time.Now()
		f.lastBody = body
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"prompt_id": id})
	})
	mux.HandleFunc("/history/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/history/")
		f.mu.Lock()
		st, ok := f.started[id]
		f.mu.Unlock()
		if !ok || time.Since(st) < f.delay {
			w.Write([]byte("{}"))
			return
		}
		fmt.Fprintf(w, `{%q:{"status":{"status_str":"success","completed":true},"outputs":{"7":{"images":[{"filename":"%s.png","subfolder":"","type":"output"}]}}}}`, id, id)
	})
	mux.HandleFunc("/view", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte("\x89PNG-fake-" + r.URL.Query().Get("filename")))
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	u, _ := url.Parse(f.srv.URL)
	f.port, _ = strconv.Atoi(u.Port())
	return f
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func waitListening(t *testing.T, port int) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			c.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("port %d never listened", port)
}

// testNode is one machine: an App, a real libp2p host, a dispatcher, a fake vLLM (both its
// sleep control and, optionally, its HTTP port) and a fake ComfyUI.
type testNode struct {
	app    *App
	host   host.Host
	d      *LocalDispatcher
	fake   *fakeComfy // ComfyUI
	vllm   *fakeVLLM  // sleep control
	textHT *httptest.Server
	texts  atomic.Int32 // text requests that reached this machine's vLLM port
}

func newTestNode(t *testing.T, withComfy bool, fakeDelay time.Duration, tweak func(*ClientConfig)) *testNode {
	t.Helper()
	dir := t.TempDir()
	wf := filepath.Join(dir, "wf.json")
	os.WriteFile(wf, []byte(`{"2":{"class_type":"CLIPTextEncode","inputs":{"text":"{{prompt}}"}},"5":{"class_type":"KSampler","inputs":{"seed":"{{seed}}"}}}`), 0o644)

	n := &testNode{vllm: &fakeVLLM{}}
	// A fake vLLM HTTP server on this machine's vLLM port, so text can really cross the tunnel.
	n.textHT = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.texts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hello from vllm"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	t.Cleanup(n.textHT.Close)
	u, _ := url.Parse(n.textHT.URL)
	vport, _ := strconv.Atoi(u.Port())

	cfg := &ClientConfig{WebPort: 50007, ProxyPort: 50006}
	cfg.VLLM = VLLMConfig{Port: vport, MooncakeBootstrapPort: 8998, GpuMemoryUtilization: 0.9}
	cfg.Comfy = ComfyConfig{WorkflowPath: wf, TimeoutSec: 4, StartupTimeoutSec: 2, QueueWaitSec: 1, BridgePort: freePort(t), Manage: false}
	if withComfy {
		n.fake = newFakeComfy(t, fakeDelay)
		cfg.Comfy.Enabled = true
		cfg.Comfy.Port = n.fake.port
	}
	if tweak != nil {
		tweak(cfg)
	}
	applyComfyDefaults(cfg)

	n.app = NewApp(cfg)
	h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"), libp2p.DisableRelay())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	n.host = h
	n.app.P2P.host = h
	n.app.P2P.setupStreams() // the real tunnel handler, allowlist and text gate included
	n.d = &LocalDispatcher{app: n.app, host: h, topology: ClusterTopologyResponse{IsPDTogether: true}}

	if withComfy {
		m := n.app.Comfy
		m.vllm = n.vllm
		m.settle = 60 * time.Millisecond
		m.retryEvery = 40 * time.Millisecond
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		m.ctx = ctx
		go m.serveBridge(ctx)
		waitListening(t, cfg.Comfy.BridgePort)
	}
	return n
}

// info is what this machine would gossip right now.
func (n *testNode) info() GPUInfo {
	m := n.app.Comfy
	return GPUInfo{
		NodeID: n.host.ID().String(), Summary: "test gpu", Status: "idle",
		Engine: m.Engine(), ComfyCapable: m.Capable(), ComfyWarm: m.Warm(), ComfyActive: m.ActiveJobs(),
		ComfyIdleSec:    int(m.IdleFor().Seconds()),
		ComfyBridgePort: comfyBridgePort(n.app), VLLMPort: n.app.Config.VLLM.Port,
	}
}

// see makes a learn b's current state (optionally overridden) and connects the hosts.
func (a *testNode) see(t *testing.T, b *testNode, override func(*GPUInfo)) {
	t.Helper()
	if err := a.host.Connect(context.Background(), peer.AddrInfo{ID: b.host.ID(), Addrs: b.host.Addrs()}); err != nil {
		t.Fatal(err)
	}
	i := b.info()
	if override != nil {
		override(&i)
	}
	a.app.TUI.RecordPeerInfo(i)
}

// mesh makes every node learn every other node's current state, like a round of gossip.
func mesh(t *testing.T, nodes ...*testNode) {
	t.Helper()
	for _, a := range nodes {
		for _, b := range nodes {
			if a != b {
				a.see(t, b, nil)
			}
		}
	}
}

type comfyResp struct {
	Code     int
	Content  string
	NodeID   string
	Err      string
	Took     time.Duration
	Switched bool
}

func (n *testNode) call(t *testing.T, body string) comfyResp {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	rec := httptest.NewRecorder()
	start := time.Now()
	n.d.handleProxyRequest(rec, req)
	out := comfyResp{Code: rec.Code, Took: time.Since(start)}
	var j struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Comfy struct {
			NodeID   string `json:"node_id"`
			Switched bool   `json:"switched"`
		} `json:"comfyui"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	json.Unmarshal(rec.Body.Bytes(), &j)
	if len(j.Choices) > 0 {
		out.Content = j.Choices[0].Message.Content
	}
	out.NodeID, out.Err, out.Switched = j.Comfy.NodeID, j.Error.Message, j.Comfy.Switched
	return out
}

const comfyBody = `{"model":"comfyui10s","messages":[{"role":"user","content":"a red cat"}]}`
const textBody = `{"model":"Qwen3-4B-AWQ","messages":[{"role":"user","content":"hi"}]}`

func requireEngine(t *testing.T, n *testNode, want string) {
	t.Helper()
	if got := n.app.Comfy.Engine(); got != want {
		t.Fatalf("engine = %q, want %q", got, want)
	}
}

// ---- one machine: the state machine ----------------------------------------------------

func TestSwitchOnFirstJobThenStayComfy(t *testing.T) {
	x := newTestNode(t, true, 0, nil)
	y := newTestNode(t, false, 0, nil) // second machine, so N=2 and one may run ComfyUI
	x.see(t, y, nil)
	m := x.app.Comfy
	requireEngine(t, x, EngineVLLM)

	res, err := m.Run(context.Background(), ComfyJob{Prompt: "one"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Switched {
		t.Fatal("first job must switch the machine")
	}
	requireEngine(t, x, EngineComfy)
	if s, _ := x.vllm.counts(); s != 1 {
		t.Fatalf("vLLM slept %d times", s)
	}
	if !m.Warm() {
		t.Fatal("machine must be warm after a job")
	}

	// The next user on the same machine: no switching, models still loaded.
	res, err = m.Run(context.Background(), ComfyJob{Prompt: "two"})
	if err != nil || res.Switched {
		t.Fatalf("second job: err=%v switched=%v", err, res != nil && res.Switched)
	}
	if s, w := x.vllm.counts(); s != 1 || w != 0 {
		t.Fatalf("sleep/wake = %d/%d: the machine must stay as it is", s, w)
	}
	requireEngine(t, x, EngineComfy)
	if m.EnterText() {
		t.Fatal("a comfy machine must refuse text")
	}
}

func TestSecondJobRefusedWhileOneRuns(t *testing.T) {
	x := newTestNode(t, true, 300*time.Millisecond, nil)
	y := newTestNode(t, false, 0, nil)
	x.see(t, y, nil)
	m := x.app.Comfy

	errc := make(chan error, 1)
	go func() { _, err := m.Run(context.Background(), ComfyJob{Prompt: "one"}); errc <- err }()
	deadline := time.Now().Add(3 * time.Second)
	for m.ActiveJobs() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("job never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := m.Run(context.Background(), ComfyJob{Prompt: "two"}); !errors.Is(err, ErrComfyBusy) {
		t.Fatalf("second concurrent job: %v, want ErrComfyBusy (never queue behind a running job)", err)
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if err := m.ConvertToVLLM(); err != nil {
		t.Fatal(err)
	}
}

func TestNeverSwitchesWhileTextRunning(t *testing.T) {
	x := newTestNode(t, true, 0, nil)
	y := newTestNode(t, false, 0, nil)
	x.see(t, y, nil)
	m := x.app.Comfy
	if !m.EnterText() { // a text request is in flight on this machine
		t.Fatal("EnterText")
	}
	_, err := m.Run(context.Background(), ComfyJob{Prompt: "x"})
	if !errors.Is(err, ErrTextBusy) {
		t.Fatalf("err = %v, want ErrTextBusy", err)
	}
	requireEngine(t, x, EngineVLLM)
	if s, _ := x.vllm.counts(); s != 0 {
		t.Fatal("vLLM must not be put to sleep while text is running")
	}
	m.ExitText()
	if _, err := m.Run(context.Background(), ComfyJob{Prompt: "x"}); err != nil {
		t.Fatalf("once text is done the switch is allowed: %v", err)
	}
}

func TestCapStopsSwitching(t *testing.T) {
	t.Run("one machine can never run ComfyUI", func(t *testing.T) {
		x := newTestNode(t, true, 0, nil)
		_, err := x.app.Comfy.Run(context.Background(), ComfyJob{Prompt: "x"})
		if !errors.Is(err, ErrComfyCap) {
			t.Fatalf("N=1: err = %v, want ErrComfyCap", err)
		}
		requireEngine(t, x, EngineVLLM)
	})
	t.Run("two machines, one already comfy", func(t *testing.T) {
		x := newTestNode(t, true, 0, nil)
		y := newTestNode(t, true, 0, nil)
		y.app.Comfy.setRole(EngineComfy)
		x.see(t, y, nil)
		_, err := x.app.Comfy.Run(context.Background(), ComfyJob{Prompt: "x"})
		if !errors.Is(err, ErrComfyCap) {
			t.Fatalf("err = %v, want ErrComfyCap (half of 2 is 1)", err)
		}
		if s, _ := x.vllm.counts(); s != 0 {
			t.Fatal("no sleep when over the cap")
		}
	})
	t.Run("five machines allow two", func(t *testing.T) {
		x := newTestNode(t, true, 0, nil)
		var others []*testNode
		for i := 0; i < 4; i++ {
			others = append(others, newTestNode(t, false, 0, nil))
		}
		for i, o := range others {
			eng := EngineVLLM
			if i == 0 {
				eng = EngineComfy
			}
			x.see(t, o, func(g *GPUInfo) { g.Engine = eng })
		}
		if _, err := x.app.Comfy.Run(context.Background(), ComfyJob{Prompt: "x"}); err != nil {
			t.Fatalf("N=5, 1 already comfy: second is allowed: %v", err)
		}
		// A third would be 3 of 5.
		z := newTestNode(t, true, 0, nil)
		for _, o := range others {
			z.see(t, o, func(g *GPUInfo) { g.Engine = EngineComfy })
		}
		z.see(t, x, nil)
		if _, err := z.app.Comfy.Run(context.Background(), ComfyJob{Prompt: "x"}); !errors.Is(err, ErrComfyCap) {
			t.Fatalf("over the cap: %v", err)
		}
	})
}

func TestSwitchRollsBackOnFailure(t *testing.T) {
	t.Run("vLLM refuses to sleep", func(t *testing.T) {
		x := newTestNode(t, true, 0, nil)
		y := newTestNode(t, false, 0, nil)
		x.see(t, y, nil)
		x.vllm.sleepErr = errors.New("sleep mode not enabled")
		_, err := x.app.Comfy.Run(context.Background(), ComfyJob{Prompt: "x"})
		if err == nil || !strings.Contains(err.Error(), "休眠失敗") {
			t.Fatalf("err = %v", err)
		}
		requireEngine(t, x, EngineVLLM)
		if !x.app.Comfy.EnterText() {
			t.Fatal("machine must serve text again after a failed switch")
		}
	})
	t.Run("ComfyUI never comes up", func(t *testing.T) {
		x := newTestNode(t, true, 0, func(c *ClientConfig) { c.Comfy.StartupTimeoutSec = 1 })
		y := newTestNode(t, false, 0, nil)
		x.see(t, y, nil)
		x.fake.down.Store(true)
		_, err := x.app.Comfy.Run(context.Background(), ComfyJob{Prompt: "x"})
		if err == nil {
			t.Fatal("expected failure")
		}
		requireEngine(t, x, EngineVLLM)
		if s, w := x.vllm.counts(); s != 1 || w != 1 {
			t.Fatalf("sleep/wake = %d/%d: vLLM must be woken after the failed switch", s, w)
		}
	})
}

func TestWakeFailureIsNotHiddenAndRetries(t *testing.T) {
	x := newTestNode(t, true, 0, func(c *ClientConfig) { c.Comfy.StartupTimeoutSec = 1 })
	y := newTestNode(t, false, 0, nil)
	x.see(t, y, nil)
	x.fake.down.Store(true)
	x.vllm.wakeFail = 2
	x.app.Comfy.Run(context.Background(), ComfyJob{Prompt: "x"})
	// vLLM could not be woken yet: the machine must say so instead of claiming to serve text.
	if got := x.app.Comfy.Engine(); got != EngineToVLLM {
		t.Fatalf("engine = %q, want to_vllm while vLLM is not back", got)
	}
	if x.app.Comfy.EnterText() {
		t.Fatal("must not admit text while vLLM is still asleep")
	}
	deadline := time.Now().Add(3 * time.Second)
	for x.app.Comfy.Engine() != EngineVLLM {
		if time.Now().After(deadline) {
			t.Fatal("never recovered")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, w := x.vllm.counts(); w != 1 {
		t.Fatalf("wakes = %d", w)
	}
}

func TestConvertBackToVLLM(t *testing.T) {
	x := newTestNode(t, true, 0, nil)
	y := newTestNode(t, false, 0, nil)
	x.see(t, y, nil)
	if _, err := x.app.Comfy.Run(context.Background(), ComfyJob{Prompt: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := x.app.Comfy.ConvertToVLLM(); err != nil {
		t.Fatal(err)
	}
	requireEngine(t, x, EngineVLLM)
	if x.app.Comfy.Warm() {
		t.Fatal("no longer warm after releasing ComfyUI")
	}
	if _, w := x.vllm.counts(); w != 1 {
		t.Fatalf("wakes = %d", w)
	}
	if !x.app.Comfy.EnterText() {
		t.Fatal("serves text again")
	}
}

func TestSimultaneousSwitchesRespectTheCap(t *testing.T) {
	// Two machines are told to switch within one gossip interval, before either sees the other.
	// With N=2 only one may stay on ComfyUI: the other must give the GPU back to vLLM.
	a := newTestNode(t, true, 200*time.Millisecond, nil)
	b := newTestNode(t, true, 200*time.Millisecond, nil)
	for _, n := range []*testNode{a, b} {
		n.app.Comfy.settle = 400 * time.Millisecond
	}
	mesh(t, a, b) // both see the other as an idle vLLM machine

	go func() { // gossip catches up while they are still switching
		time.Sleep(150 * time.Millisecond)
		mesh(t, a, b)
	}()
	ra, rb := make(chan error, 1), make(chan error, 1)
	go func() { _, err := a.app.Comfy.Run(context.Background(), ComfyJob{Prompt: "a"}); ra <- err }()
	go func() { _, err := b.app.Comfy.Run(context.Background(), ComfyJob{Prompt: "b"}); rb <- err }()
	errs := []error{<-ra, <-rb}

	winners := 0
	for i, n := range []*testNode{a, b} {
		if n.app.Comfy.Engine() == EngineComfy {
			winners++
			if errs[i] != nil {
				t.Errorf("winner failed its job: %v", errs[i])
			}
		} else {
			requireEngine(t, n, EngineVLLM)
			if !errors.Is(errs[i], ErrComfyCap) {
				t.Errorf("loser err = %v, want ErrComfyCap", errs[i])
			}
			if _, w := n.vllm.counts(); w != 1 {
				t.Errorf("loser must wake vLLM again (wakes=%d)", w)
			}
		}
	}
	if winners != 1 {
		t.Fatalf("%d machines ended on ComfyUI, the cap allows exactly 1", winners)
	}
}

// ---- gateway ---------------------------------------------------------------------------

func TestGatewayJobSwitchesThenServes(t *testing.T) {
	x := newTestNode(t, true, 0, nil)
	y := newTestNode(t, false, 0, nil)
	x.see(t, y, nil)

	r := x.call(t, comfyBody)
	if r.Code != 200 || !strings.HasPrefix(r.Content, "![job-1.png](data:image/png;base64,") {
		t.Fatalf("resp = %+v", r)
	}
	if r.NodeID != x.host.ID().String() {
		t.Fatalf("ran on %s", r.NodeID)
	}
	if !r.Switched {
		t.Fatal("the response must say this job had to switch the machine")
	}
	x.fake.mu.Lock()
	sent, _ := json.Marshal(x.fake.lastBody)
	x.fake.mu.Unlock()
	if !strings.Contains(string(sent), "a red cat") || strings.Contains(string(sent), "{{") {
		t.Fatalf("workflow sent to ComfyUI = %s", sent)
	}
	requireEngine(t, x, EngineComfy)

	if r := x.call(t, `{"model":"comfyui10s","messages":[{"role":"system","content":"s"}]}`); r.Code != 400 {
		t.Fatalf("no user prompt: code %d", r.Code)
	}
	x.fake.failNext.Store(true)
	r = x.call(t, comfyBody)
	if r.Code != 502 || !strings.Contains(r.Err, "Value not in list") {
		t.Fatalf("rejected workflow must report ComfyUI's reason: %+v", r)
	}
}

func TestGatewayStreamAndCompletionsShapes(t *testing.T) {
	x := newTestNode(t, true, 0, nil)
	y := newTestNode(t, false, 0, nil)
	x.see(t, y, nil)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"comfyui10s","stream":true,"messages":[{"role":"user","content":"x"}]}`))
	rec := httptest.NewRecorder()
	x.d.handleProxyRequest(rec, req)
	body := rec.Body.String()
	if rec.Header().Get("Content-Type") != "text/event-stream" || !strings.Contains(body, "chat.completion.chunk") ||
		!strings.HasSuffix(strings.TrimSpace(body), "data: [DONE]") {
		t.Fatalf("stream = %q", body)
	}
	req = httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"comfyui10s","prompt":"x"}`))
	rec = httptest.NewRecorder()
	x.d.handleProxyRequest(rec, req)
	if !strings.Contains(rec.Body.String(), `"object":"text_completion"`) {
		t.Fatalf("completions = %s", rec.Body.String())
	}
}

// ---- several real libp2p machines -------------------------------------------------------

func TestJobSwitchesAnIdleRemoteMachineOverTunnel(t *testing.T) {
	a := newTestNode(t, false, 0, nil) // gateway only
	b := newTestNode(t, true, 0, nil)
	mesh(t, a, b)

	r := a.call(t, comfyBody)
	if r.Code != 200 || r.NodeID != b.host.ID().String() {
		t.Fatalf("resp = %+v (want b)", r)
	}
	requireEngine(t, b, EngineComfy)
	if s, _ := b.vllm.counts(); s != 1 || b.fake.jobs.Load() != 1 {
		t.Fatalf("sleeps=%d jobs=%d", s, b.fake.jobs.Load())
	}
	if !strings.Contains(r.Content, "data:image/png;base64,") {
		t.Fatal("image must come back through the tunnel")
	}

	// The next user finds the machine already set up: no second switch.
	mesh(t, a, b)
	r = a.call(t, comfyBody)
	if r.Code != 200 || r.NodeID != b.host.ID().String() {
		t.Fatalf("resp = %+v", r)
	}
	if s, _ := b.vllm.counts(); s != 1 {
		t.Fatalf("sleeps = %d, second user must not trigger another switch", s)
	}
}

func TestWarmComfyMachineBeatsSwitchingAnother(t *testing.T) {
	a := newTestNode(t, false, 0, nil)
	b := newTestNode(t, true, 0, nil)
	c := newTestNode(t, true, 0, nil)
	d := newTestNode(t, false, 0, nil)
	mesh(t, a, b, c, d)
	if _, err := b.app.Comfy.Run(context.Background(), ComfyJob{Prompt: "warm up"}); err != nil {
		t.Fatal(err)
	}
	mesh(t, a, b, c, d)
	r := a.call(t, comfyBody)
	if r.Code != 200 || r.NodeID != b.host.ID().String() {
		t.Fatalf("resp = %+v (want the warm comfy machine)", r)
	}
	if s, _ := c.vllm.counts(); s != 0 {
		t.Fatal("an idle vLLM machine must be left alone while a warm comfy machine is free")
	}
}

func TestMachineServingTextIsNeverSwitched(t *testing.T) {
	a := newTestNode(t, false, 0, nil)
	b := newTestNode(t, true, 0, nil)
	mesh(t, a, b)
	a.see(t, b, func(g *GPUInfo) { g.ActiveRequests = 2 }) // b is generating text
	r := a.call(t, comfyBody)
	if r.Code != 503 {
		t.Fatalf("resp = %+v, want 503 (nothing idle; must not switch the busy machine)", r)
	}
	if s, _ := b.vllm.counts(); s != 0 {
		t.Fatal("a machine with text running was put to sleep")
	}
	requireEngine(t, b, EngineVLLM)
}

func TestCapBlocksExtraSwitchAndJobWaitsForTheBusyOne(t *testing.T) {
	// N=3 -> one ComfyUI machine. It is busy; the third machine is idle but may NOT be switched.
	a := newTestNode(t, false, 0, nil)
	b := newTestNode(t, true, 0, nil)
	c := newTestNode(t, true, 0, nil)
	b.app.Comfy.setRole(EngineComfy)
	b.app.Comfy.ready.Store(true)
	mesh(t, a, b, c)
	a.see(t, b, func(g *GPUInfo) { g.ComfyActive = 1 })

	go func() { // b's job ends while the request is waiting in the queue
		time.Sleep(500 * time.Millisecond)
		a.see(t, b, func(g *GPUInfo) { g.ComfyActive = 0 })
	}()
	r := a.call(t, comfyBody)
	if r.Code != 200 || r.NodeID != b.host.ID().String() {
		t.Fatalf("resp = %+v (want it to wait for b, not switch c)", r)
	}
	if r.Took < 400*time.Millisecond {
		t.Fatalf("took %v: it should have waited for the busy machine", r.Took)
	}
	if s, _ := c.vllm.counts(); s != 0 {
		t.Fatal("the cap was ignored: c was switched")
	}
}

func TestNoCapacityTimesOutWithService503(t *testing.T) {
	a := newTestNode(t, false, 0, nil)
	r := a.call(t, comfyBody)
	if r.Code != 503 || !strings.Contains(r.Err, "沒有可用") {
		t.Fatalf("resp = %+v", r)
	}
	if r.Took < 900*time.Millisecond {
		t.Fatalf("returned after %v; should have queued for queue_wait_sec", r.Took)
	}
}

func TestBusyBridgeAnswersBusyAndDispatcherMovesOn(t *testing.T) {
	// N=5 -> up to two ComfyUI machines. slow and fast are both already on ComfyUI.
	a := newTestNode(t, false, 0, nil)
	slow := newTestNode(t, true, 1500*time.Millisecond, nil)
	fast := newTestNode(t, true, 0, nil)
	f1 := newTestNode(t, false, 0, nil)
	f2 := newTestNode(t, false, 0, nil)
	for _, n := range []*testNode{slow, fast} {
		n.app.Comfy.setRole(EngineComfy)
		n.app.Comfy.ready.Store(true)
	}
	slow.app.Comfy.warm.Store(true) // stale gossip will rank it first
	mesh(t, a, slow, fast, f1, f2)
	go slow.app.Comfy.Run(context.Background(), ComfyJob{Prompt: "hog"})
	for slow.app.Comfy.ActiveJobs() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	// a's view still says slow is idle and warm.
	_, err := a.d.runOnPeer(context.Background(), comfyCand{PeerID: slow.host.ID().String(), BridgePort: slow.app.Config.Comfy.BridgePort}, ComfyJob{Prompt: "x"}, 3*time.Second)
	if !errors.Is(err, ErrComfyBusy) {
		t.Fatalf("busy bridge must answer 503 -> ErrComfyBusy, got %v", err)
	}
	r := a.call(t, comfyBody)
	if r.Code != 200 || r.NodeID != fast.host.ID().String() {
		t.Fatalf("resp = %+v (want the dispatcher to move on to fast)", r)
	}
}

// rawTunnel sends an HTTP request through a's libp2p tunnel to b's local port and returns the
// status code, exactly as a peer's dispatcher would.
func rawTunnel(t *testing.T, a, b *testNode, port int, path string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := a.host.NewStream(ctx, b.host.ID(), ProxyProtocolID)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	binary.Write(s, binary.BigEndian, uint16(port))
	req, _ := http.NewRequest(http.MethodPost, path, strings.NewReader(textBody))
	req.Host = fmt.Sprintf("127.0.0.1:%d", port)
	req.Header.Set("Content-Type", "application/json")
	if err := req.Write(s); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(s), req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

func TestTunnelGateAndAllowlist(t *testing.T) {
	a := newTestNode(t, false, 0, nil)
	b := newTestNode(t, true, 0, nil)
	mesh(t, a, b)

	if code := rawTunnel(t, a, b, b.app.Config.VLLM.Port, "/v1/chat/completions"); code != 200 || b.texts.Load() != 1 {
		t.Fatalf("vLLM role: code=%d texts=%d", code, b.texts.Load())
	}
	b.app.Comfy.setRole(EngineComfy)
	if code := rawTunnel(t, a, b, b.app.Config.VLLM.Port, "/v1/chat/completions"); code != 503 {
		t.Fatalf("comfy role must refuse tunnelled text, got %d", code)
	}
	if b.texts.Load() != 1 {
		t.Fatal("text reached a machine whose vLLM is asleep")
	}
	// ComfyUI's own port is never reachable through the tunnel; only the narrow bridge is.
	if code := rawTunnel(t, a, b, b.fake.port, "/prompt"); code != 403 {
		t.Fatalf("raw ComfyUI port must be 403, got %d", code)
	}
	if code := rawTunnel(t, a, b, b.app.Config.Comfy.BridgePort, "/comfy/status"); code == 403 {
		t.Fatal("bridge port must be allowed")
	}
}

func TestTextAvoidsComfyMachinesAndPrefersIdleOnes(t *testing.T) {
	a := newTestNode(t, false, 0, nil)
	comfyM := newTestNode(t, true, 0, nil)
	busy := newTestNode(t, true, 0, nil)
	idle := newTestNode(t, true, 0, nil)
	comfyM.app.Comfy.setRole(EngineComfy)
	mesh(t, a, comfyM, busy, idle)
	a.see(t, busy, func(g *GPUInfo) { g.ActiveRequests = 5 })

	for i := 0; i < 3; i++ {
		r := a.call(t, textBody)
		if r.Code != 200 {
			t.Fatalf("text request %d: %+v", i, r)
		}
	}
	if comfyM.texts.Load() != 0 {
		t.Fatal("text was sent to a machine running ComfyUI")
	}
	if idle.texts.Load() != 3 || busy.texts.Load() != 0 {
		t.Fatalf("idle got %d, busy got %d: idle machines must be preferred", idle.texts.Load(), busy.texts.Load())
	}
}

func TestTextOnAComfyGatewayGoesToAVLLMMachine(t *testing.T) {
	// The user talks to a machine that is itself running ComfyUI: its own vLLM is asleep, so
	// the text must be answered by another machine instead of failing.
	g := newTestNode(t, true, 0, nil)
	v := newTestNode(t, true, 0, nil)
	g.app.Comfy.setRole(EngineComfy)
	g.d.vllmReady.Store(true) // the health checker would report vLLM "up" even while asleep
	mesh(t, g, v)
	r := g.call(t, textBody)
	if r.Code != 200 || v.texts.Load() != 1 || g.texts.Load() != 0 {
		t.Fatalf("resp=%+v v=%d g=%d", r, v.texts.Load(), g.texts.Load())
	}
}

func TestTextRunningLocallyBlocksSwitchUntilDone(t *testing.T) {
	// A text request is in flight while a workflow job targets the same machine.
	x := newTestNode(t, true, 0, nil)
	y := newTestNode(t, false, 0, nil)
	x.see(t, y, nil)
	x.d.vllmReady.Store(true)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.Write([]byte(`{"choices":[]}`))
	}))
	defer slow.Close()
	// Registered AFTER slow.Close so it runs BEFORE it: Close waits for in-flight requests, so a
	// failed assertion must release the fake vLLM first or the test would deadlock.
	defer unblock()
	u, _ := url.Parse(slow.URL)
	x.app.Config.VLLM.Port, _ = strconv.Atoi(u.Port())

	done := make(chan comfyResp, 1)
	go func() { done <- x.call(t, textBody) }()
	for x.app.Comfy.TextInflight() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := x.app.Comfy.Run(context.Background(), ComfyJob{Prompt: "x"}); !errors.Is(err, ErrTextBusy) {
		t.Fatalf("err = %v: a workflow must not switch a machine mid text request", err)
	}
	unblock()
	if r := <-done; r.Code != 200 {
		t.Fatalf("the text request must complete untouched: %+v", r)
	}
	if s, _ := x.vllm.counts(); s != 0 {
		t.Fatal("vLLM was slept under a running text request")
	}
}

func TestTextPathUnchangedWithoutComfy(t *testing.T) {
	n := newTestNode(t, false, 0, nil)
	r := n.call(t, textBody)
	if r.Code != 502 { // no vLLM ready and no peers: the original behaviour
		t.Fatalf("code = %d", r.Code)
	}
}

func TestDispatcherEnforcesTheCapFromItsOwnView(t *testing.T) {
	// c's own view is incomplete (it has not heard of b yet), so c alone would happily switch.
	// a knows the whole swarm: 3 machines, 1 allowed, b already has it and is busy. a must not
	// even ask c -- the job waits for b instead.
	a := newTestNode(t, false, 0, nil)
	b := newTestNode(t, true, 0, nil)
	c := newTestNode(t, true, 0, nil)
	d := newTestNode(t, false, 0, nil)
	b.app.Comfy.setRole(EngineComfy)
	b.app.Comfy.ready.Store(true)
	a.see(t, b, func(g *GPUInfo) { g.ComfyActive = 1 }) // busy
	a.see(t, c, nil)
	c.see(t, a, nil)
	c.see(t, d, nil) // c: N=3 (c, a, d), nobody on ComfyUI -> it believes a switch is allowed

	r := a.call(t, comfyBody)
	if r.Code != 503 {
		t.Fatalf("resp = %+v, want 503 (busy b is the only ComfyUI machine the cap allows)", r)
	}
	if s, _ := c.vllm.counts(); s != 0 {
		t.Fatal("the dispatcher asked c to switch although the swarm is already at its cap")
	}
}

// ---- text reclaims an idle ComfyUI machine ------------------------------------------------

// makeComfy puts n in the comfy role as if it had been idle for the given time.
func (n *testNode) makeComfy(idle time.Duration) {
	m := n.app.Comfy
	m.setRole(EngineComfy)
	m.ready.Store(true)
	m.warm.Store(true)
	m.comfySince.Store(time.Now().Add(-idle).UnixNano())
	m.lastJob.Store(0) // forget any earlier job: the machine has been idle for exactly `idle`
}

func TestReclaimDefaults(t *testing.T) {
	cfg := &ClientConfig{WebPort: 50007, ProxyPort: 50006}
	cfg.VLLM = VLLMConfig{Port: 8100, MooncakeBootstrapPort: 8998}
	applyComfyDefaults(cfg)
	if !cfg.Comfy.reclaimEnabled() || cfg.Comfy.ReclaimIdleSec != 30 || cfg.Comfy.ReclaimTimeoutSec != 30 {
		t.Fatalf("defaults = %+v", cfg.Comfy)
	}
	off := false
	cfg.Comfy.ReclaimForText = &off
	applyComfyDefaults(cfg)
	if cfg.Comfy.reclaimEnabled() {
		t.Fatal("explicit false must be honoured")
	}
}

func TestReleaseForTextRules(t *testing.T) {
	x := newTestNode(t, true, 300*time.Millisecond, nil)
	m := x.app.Comfy
	min := 30 * time.Second

	if err := m.ReleaseForText(min); err != nil {
		t.Fatalf("already vLLM must be a no-op success: %v", err)
	}
	if _, w := x.vllm.counts(); w != 0 {
		t.Fatal("no wake for a machine that already serves text")
	}

	x.makeComfy(5 * time.Second) // used 5s ago: still warm for the next workflow user
	if err := m.ReleaseForText(min); !errors.Is(err, ErrComfyBusy) {
		t.Fatalf("recently used machine: %v, want ErrComfyBusy", err)
	}
	requireEngine(t, x, EngineComfy)

	x.makeComfy(time.Hour)
	errc := make(chan error, 1)
	go func() { _, err := m.Run(context.Background(), ComfyJob{Prompt: "x"}); errc <- err }()
	for m.ActiveJobs() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if err := m.ReleaseForText(0); !errors.Is(err, ErrComfyBusy) {
		t.Fatalf("running job: %v, want ErrComfyBusy (never interrupt a job)", err)
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	requireEngine(t, x, EngineComfy)

	x.makeComfy(time.Hour)
	if err := m.ReleaseForText(min); err != nil {
		t.Fatal(err)
	}
	requireEngine(t, x, EngineVLLM)
	if _, w := x.vllm.counts(); w != 1 || m.Warm() {
		t.Fatalf("wakes=%d warm=%v", w, m.Warm())
	}
	if !m.EnterText() {
		t.Fatal("serves text after release")
	}
	m.ExitText()
}

func TestReleaseForTextReportsWakeFailure(t *testing.T) {
	x := newTestNode(t, true, 0, nil)
	x.makeComfy(time.Hour)
	x.vllm.wakeFail = 1000 // never wakes within this test
	err := x.app.Comfy.ReleaseForText(time.Second)
	if !errors.Is(err, ErrComfyNotReady) {
		t.Fatalf("err = %v: a failed wake must be reported so the caller falls back", err)
	}
	requireEngine(t, x, EngineToVLLM)
}

func TestTextReclaimsIdleComfyMachineWhenAllVLLMBusy(t *testing.T) {
	a := newTestNode(t, false, 0, nil)
	v := newTestNode(t, true, 0, nil)
	c := newTestNode(t, true, 0, nil)
	c.makeComfy(time.Hour)
	mesh(t, a, v, c)
	a.see(t, v, func(g *GPUInfo) { g.ActiveRequests = 3 }) // the only vLLM machine is busy

	r := a.call(t, textBody)
	if r.Code != 200 {
		t.Fatalf("resp = %+v", r)
	}
	if c.texts.Load() != 1 || v.texts.Load() != 0 {
		t.Fatalf("c served %d, v served %d: the reclaimed idle machine must take the request", c.texts.Load(), v.texts.Load())
	}
	requireEngine(t, c, EngineVLLM)
	if _, w := c.vllm.counts(); w != 1 {
		t.Fatalf("wakes = %d", w)
	}
}

func TestIdleVLLMMachineIsPreferredOverReclaiming(t *testing.T) {
	a := newTestNode(t, false, 0, nil)
	v := newTestNode(t, true, 0, nil) // idle vLLM machine
	c := newTestNode(t, true, 0, nil)
	c.makeComfy(time.Hour)
	mesh(t, a, v, c)

	if r := a.call(t, textBody); r.Code != 200 {
		t.Fatalf("resp = %+v", r)
	}
	if v.texts.Load() != 1 || c.texts.Load() != 0 {
		t.Fatalf("v=%d c=%d", v.texts.Load(), c.texts.Load())
	}
	requireEngine(t, c, EngineComfy)
	if _, w := c.vllm.counts(); w != 0 {
		t.Fatal("a ComfyUI machine was reclaimed although an idle vLLM machine existed")
	}
}

func TestRecentlyUsedComfyMachineIsNotReclaimed(t *testing.T) {
	a := newTestNode(t, false, 0, nil)
	v := newTestNode(t, true, 0, nil)
	c := newTestNode(t, true, 0, nil)
	c.makeComfy(5 * time.Second) // idle only 5s, threshold is 30s
	mesh(t, a, v, c)
	a.see(t, v, func(g *GPUInfo) { g.ActiveRequests = 3 })

	r := a.call(t, textBody)
	if r.Code != 200 || v.texts.Load() != 1 || c.texts.Load() != 0 {
		t.Fatalf("resp=%+v v=%d c=%d: text must queue on the busy vLLM machine", r, v.texts.Load(), c.texts.Load())
	}
	requireEngine(t, c, EngineComfy)
}

func TestReclaimNeverInterruptsAJobEvenWithStaleGossip(t *testing.T) {
	a := newTestNode(t, false, 0, nil)
	v := newTestNode(t, true, 0, nil)
	c := newTestNode(t, true, 800*time.Millisecond, nil)
	c.makeComfy(time.Hour)
	mesh(t, a, v, c) // a believes c is idle for an hour
	a.see(t, v, func(g *GPUInfo) { g.ActiveRequests = 3 })
	done := make(chan error, 1)
	go func() { _, err := c.app.Comfy.Run(context.Background(), ComfyJob{Prompt: "long"}); done <- err }()
	for c.app.Comfy.ActiveJobs() == 0 {
		time.Sleep(10 * time.Millisecond)
	}

	r := a.call(t, textBody) // c answers 503 busy; the text falls back to v
	if r.Code != 200 || v.texts.Load() != 1 || c.texts.Load() != 0 {
		t.Fatalf("resp=%+v v=%d c=%d", r, v.texts.Load(), c.texts.Load())
	}
	if err := <-done; err != nil {
		t.Fatalf("the workflow job must finish untouched: %v", err)
	}
	if _, w := c.vllm.counts(); w != 0 {
		t.Fatal("c was woken under a running job")
	}
}

func TestGatewayReclaimsItself(t *testing.T) {
	g := newTestNode(t, true, 0, nil)
	v := newTestNode(t, true, 0, nil)
	g.makeComfy(time.Hour)
	g.d.vllmReady.Store(true)
	mesh(t, g, v)
	g.see(t, v, func(i *GPUInfo) { i.ActiveRequests = 3 })

	r := g.call(t, textBody)
	if r.Code != 200 || g.texts.Load() != 1 || v.texts.Load() != 0 {
		t.Fatalf("resp=%+v g=%d v=%d", r, g.texts.Load(), v.texts.Load())
	}
	requireEngine(t, g, EngineVLLM)
}

func TestReclaimCanBeDisabled(t *testing.T) {
	off := false
	a := newTestNode(t, false, 0, func(c *ClientConfig) { c.Comfy.ReclaimForText = &off })
	v := newTestNode(t, true, 0, nil)
	c := newTestNode(t, true, 0, nil)
	c.makeComfy(time.Hour)
	mesh(t, a, v, c)
	a.see(t, v, func(g *GPUInfo) { g.ActiveRequests = 3 })
	r := a.call(t, textBody)
	if r.Code != 200 || v.texts.Load() != 1 || c.texts.Load() != 0 {
		t.Fatalf("resp=%+v v=%d c=%d", r, v.texts.Load(), c.texts.Load())
	}
	requireEngine(t, c, EngineComfy)
}

func TestOnlyOneReclaimInFlightPerGateway(t *testing.T) {
	a := newTestNode(t, false, 0, nil)
	c := newTestNode(t, true, 0, nil)
	c.makeComfy(time.Hour)
	mesh(t, a, c)
	a.d.reclaiming.Store(true) // another request on this gateway is already switching one
	if id, local := a.d.reclaimForText(context.Background(), a.app.TUI.GetPeers()); id != "" || local {
		t.Fatalf("a burst of text must not flip a second machine (got %q %v)", id, local)
	}
	requireEngine(t, c, EngineComfy)
}
