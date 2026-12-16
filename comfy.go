// Copyright 2026 LHU CSIE DCLAB (yuanyi) Authors.
// SPDX-License-Identifier: Apache-2.0
//
// comfy.go -- ComfyUI workflow jobs: the fake model, running a job, the bridge peers call, and
// choosing a machine. The engine roles and the switching rules are in engine.go.
//
//   - A request whose "model" equals comfy.model_name (default "comfyui10s") is a workflow job;
//     every other model name goes to vLLM exactly as before.
//   - Each machine runs one engine at a time. Workflow jobs go to a machine that is already in
//     the comfy role and idle (warm first); only if there is none is an idle vLLM machine
//     switched, and only while that keeps ComfyUI at or below max_ratio of the swarm.
//   - If every candidate is busy the job waits (up to queue_wait_sec). Nothing running is ever
//     interrupted, in either direction.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// ComfyJob is the request body of POST /comfy/run on the bridge.
type ComfyJob struct {
	ID       string `json:"job_id,omitempty"` // lets the gateway match /comfy/status to its job
	Prompt   string `json:"prompt"`
	Negative string `json:"negative,omitempty"`
	Seed     *int64 `json:"seed,omitempty"`
}

// ComfyImage is one produced image, inlined so the job needs no follow-up fetch.
type ComfyImage struct {
	Filename string `json:"filename"`
	MIME     string `json:"mime"`
	B64      string `json:"b64_json"`
}

// ComfyResult is the response body of POST /comfy/run.
type ComfyResult struct {
	PromptID string       `json:"prompt_id"`
	Seconds  float64      `json:"seconds"`
	NodeID   string       `json:"node_id,omitempty"`
	Switched bool         `json:"switched,omitempty"` // this job had to switch the machine first
	Images   []ComfyImage `json:"images"`
}

// ComfyManager owns this node's engine role, its ComfyUI, and the bridge.
type ComfyManager struct {
	app *App
	cfg ComfyConfig

	client *http.Client
	vllm   VLLMControl
	ctx    context.Context

	// mu guards role, textInflight and cmd. role changes only while text is not inside.
	mu           sync.Mutex
	role         string
	textInflight int
	cmd          *exec.Cmd

	ready   atomic.Bool
	active  atomic.Int32
	warm    atomic.Bool
	lastJob atomic.Int64 // unix nanos of the last finished job
	// comfySince is when the machine last entered the comfy role (unix nanos).
	comfySince atomic.Int64

	// slot admits one job OR one switch at a time. Refusing instead of queueing lets the
	// dispatcher send the job to another machine.
	slot chan struct{}

	stage comfyStage // what the job in the slot is doing, for progress reporting

	settle     time.Duration // wait for gossip before verifying the cap (3s gossip interval)
	retryEvery time.Duration // how often to retry waking vLLM after a failure
}

// NewComfyManager returns nil when ComfyUI is disabled, so call sites must nil-check; a nil
// manager reads as "this node takes no part in engine switching" and every method is nil-safe.
func NewComfyManager(app *App) *ComfyManager {
	// A relay-only node has no GPU, so it never runs ComfyUI (it can still dispatch jobs).
	if app == nil || app.Config == nil || !app.Config.Comfy.Enabled || app.Config.ServerMode.RelayOnly {
		return nil
	}
	return &ComfyManager{
		app:        app,
		cfg:        app.Config.Comfy,
		client:     &http.Client{},
		vllm:       newHTTPVLLMControl(app.Config.VLLM.Port),
		role:       EngineVLLM,
		slot:       make(chan struct{}, 1),
		settle:     4 * time.Second,
		retryEvery: 10 * time.Second,
	}
}

func (m *ComfyManager) baseURL() string { return fmt.Sprintf("http://127.0.0.1:%d", m.cfg.Port) }

// comfyBridgePort is the port advertised in gossip; 0 when this node has no ComfyUI.
func comfyBridgePort(app *App) int {
	if app == nil || app.Comfy == nil {
		return 0
	}
	return app.Config.Comfy.BridgePort
}

// Start launches the readiness watcher, the optional idle-revert loop and the bridge. It does
// NOT start ComfyUI: that happens only when this machine is switched to the comfy role.
func (m *ComfyManager) Start(ctx context.Context) {
	if m == nil {
		return
	}
	m.ctx = ctx
	go m.watchReady(ctx)
	go m.idleRevertLoop(ctx)
	go m.serveBridge(ctx)
}

// Stop ends the ComfyUI process this agent started (never one it merely talks to).
func (m *ComfyManager) Stop() {
	if m == nil {
		return
	}
	m.mu.Lock()
	cmd := m.cmd
	m.cmd = nil
	m.mu.Unlock()
	if cmd != nil {
		if err := killProcessTree(cmd); err != nil {
			fmt.Printf("warning: could not fully terminate ComfyUI process tree: %v\n", err)
		}
	}
}

func (m *ComfyManager) log(level, msg string) {
	if m.app != nil && m.app.TUI != nil {
		m.app.TUI.AddLog(level, msg)
	}
}

// ---------------------------------------------------------------------------------------
// Workflow rendering
// ---------------------------------------------------------------------------------------

// renderWorkflow loads the template and fills placeholders. A string that is exactly
// "{{seed}}" becomes a JSON number; "{{prompt}}", "{{negative}}" and "{{ckpt}}" are replaced
// inside any string. The file is re-read on each job so edits apply without a restart.
func renderWorkflow(path string, job ComfyJob, ckpt string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("讀取工作流模板失敗: %w", err)
	}
	var tmpl map[string]any
	if err := json.Unmarshal(raw, &tmpl); err != nil {
		return nil, fmt.Errorf("工作流模板不是合法 JSON: %w", err)
	}
	if len(tmpl) == 0 {
		return nil, errors.New("工作流模板是空的")
	}
	var seed int64
	if job.Seed != nil {
		seed = *job.Seed
	} else {
		n, err := rand.Int(rand.Reader, big.NewInt(1<<53))
		if err != nil {
			return nil, err
		}
		seed = n.Int64()
	}
	repl := strings.NewReplacer(
		"{{prompt}}", job.Prompt,
		"{{negative}}", job.Negative,
		"{{ckpt}}", ckpt,
		"{{seed}}", strconv.FormatInt(seed, 10),
	)
	var walk func(v any) any
	walk = func(v any) any {
		switch t := v.(type) {
		case map[string]any:
			for k, x := range t {
				t[k] = walk(x)
			}
			return t
		case []any:
			for i, x := range t {
				t[i] = walk(x)
			}
			return t
		case string:
			if t == "{{seed}}" {
				return seed
			}
			return repl.Replace(t)
		default:
			return v
		}
	}
	return walk(tmpl).(map[string]any), nil
}

// ---------------------------------------------------------------------------------------
// Running a job on this node
// ---------------------------------------------------------------------------------------

// Run executes one job on this machine, switching it from vLLM to ComfyUI first if needed (and
// allowed). It never queues: a machine already running a job or a switch returns ErrComfyBusy
// at once so the dispatcher can use another one.
func (m *ComfyManager) Run(ctx context.Context, job ComfyJob) (*ComfyResult, error) {
	if m == nil {
		return nil, ErrComfyNotReady
	}
	select {
	case m.slot <- struct{}{}:
	default:
		return nil, ErrComfyBusy
	}
	defer func() { <-m.slot }()
	m.stage.begin(job.ID)
	defer m.stage.begin("")

	switched := false
	switch m.Engine() {
	case EngineVLLM:
		if err := m.convertToComfy(ctx); err != nil {
			return nil, err
		}
		switched = true
	case EngineComfy:
		if !m.ready.Load() { // ComfyUI died while we held the role: bring it back
			m.stage.set(StageStartingComfy)
			if err := m.startComfy(); err != nil {
				return nil, err
			}
			if err := m.waitReady(ctx, time.Duration(m.cfg.StartupTimeoutSec)*time.Second); err != nil {
				return nil, err
			}
		}
	default:
		return nil, ErrComfyBusy // mid-switch
	}

	m.stage.set(StageRunning)
	m.active.Add(1)
	defer func() {
		m.active.Add(-1)
		m.lastJob.Store(time.Now().UnixNano())
	}()

	wf, err := renderWorkflow(m.cfg.WorkflowPath, job, m.cfg.Checkpoint)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(m.cfg.TimeoutSec)*time.Second)
	defer cancel()

	start := time.Now()
	body, _ := json.Marshal(map[string]any{"prompt": wf, "client_id": "yuanyi"})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, m.baseURL()+"/prompt", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("送出工作流失敗: %w", err)
	}
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// ComfyUI validates the graph on submit and explains what is wrong (missing model,
		// unknown node type...). Pass that through: it is the most useful thing to show.
		return nil, fmt.Errorf("ComfyUI 拒絕工作流 (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	var sub struct {
		PromptID string `json:"prompt_id"`
	}
	if err := json.Unmarshal(respBody, &sub); err != nil || sub.PromptID == "" {
		return nil, fmt.Errorf("ComfyUI 回應無 prompt_id: %s", strings.TrimSpace(string(respBody)))
	}

	hist, err := m.waitHistory(ctx, sub.PromptID)
	if err != nil {
		return nil, err
	}
	imgs, err := m.collectImages(ctx, hist)
	if err != nil {
		return nil, err
	}
	if len(imgs) == 0 {
		return nil, errors.New("工作流完成但沒有輸出圖片（模板需要 SaveImage 或 PreviewImage 節點）")
	}
	// The engine now holds its models in VRAM; leave them there for the next user.
	m.warm.Store(true)
	return &ComfyResult{PromptID: sub.PromptID, Seconds: time.Since(start).Seconds(), Switched: switched, Images: imgs}, nil
}

type comfyHistoryEntry struct {
	Status struct {
		StatusStr string `json:"status_str"`
		Completed bool   `json:"completed"`
	} `json:"status"`
	Outputs map[string]struct {
		Images []struct {
			Filename  string `json:"filename"`
			Subfolder string `json:"subfolder"`
			Type      string `json:"type"`
		} `json:"images"`
	} `json:"outputs"`
}

func (m *ComfyManager) waitHistory(ctx context.Context, id string) (*comfyHistoryEntry, error) {
	t := time.NewTicker(300 * time.Millisecond)
	defer t.Stop()
	for {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, m.baseURL()+"/history/"+url.PathEscape(id), nil)
		if resp, err := m.client.Do(req); err == nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
			resp.Body.Close()
			var all map[string]comfyHistoryEntry
			if resp.StatusCode == http.StatusOK && json.Unmarshal(b, &all) == nil {
				if e, ok := all[id]; ok {
					if e.Status.StatusStr == "error" {
						return nil, errors.New("ComfyUI 執行工作流時發生錯誤（請查看 ComfyUI 日誌）")
					}
					if e.Status.Completed || len(e.Outputs) > 0 {
						return &e, nil
					}
				}
			}
		} else if ctx.Err() != nil {
			return nil, fmt.Errorf("等待工作流逾時: %w", ctx.Err())
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("等待工作流逾時: %w", ctx.Err())
		case <-t.C:
		}
	}
}

func (m *ComfyManager) collectImages(ctx context.Context, e *comfyHistoryEntry) ([]ComfyImage, error) {
	ids := make([]string, 0, len(e.Outputs))
	for id := range e.Outputs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []ComfyImage
	for _, id := range ids {
		for _, im := range e.Outputs[id].Images {
			q := url.Values{"filename": {im.Filename}, "subfolder": {im.Subfolder}, "type": {im.Type}}
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, m.baseURL()+"/view?"+q.Encode(), nil)
			resp, err := m.client.Do(req)
			if err != nil {
				return nil, fmt.Errorf("取回圖片失敗: %w", err)
			}
			data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
			resp.Body.Close()
			if err != nil || resp.StatusCode != http.StatusOK {
				return nil, fmt.Errorf("取回圖片失敗 (HTTP %d): %v", resp.StatusCode, err)
			}
			mime := resp.Header.Get("Content-Type")
			if mime == "" {
				mime = http.DetectContentType(data)
			}
			out = append(out, ComfyImage{Filename: im.Filename, MIME: mime, B64: base64.StdEncoding.EncodeToString(data)})
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------------------
// Bridge: lets a peer run a whole job on this node with ONE request over the proxy tunnel
// ---------------------------------------------------------------------------------------

func (m *ComfyManager) bridgeMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/comfy/run", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSONError(w, "Only POST allowed", http.StatusMethodNotAllowed)
			return
		}
		var job ComfyJob
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&job); err != nil || strings.TrimSpace(job.Prompt) == "" {
			writeJSONError(w, "Invalid job: prompt required", http.StatusBadRequest)
			return
		}
		res, err := m.Run(r.Context(), job)
		switch {
		case err != nil && retryElsewhere(err):
			// 503 + a stable message: the caller reads this as "try another machine".
			writeJSONError(w, err.Error(), http.StatusServiceUnavailable)
		case err != nil:
			writeJSONError(w, err.Error(), http.StatusBadGateway)
		default:
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(res)
		}
	})
	mux.HandleFunc("/comfy/release", func(w http.ResponseWriter, r *http.Request) {
		// A text request asks this machine to give its GPU back to vLLM. Idempotent: 200 means
		// "vLLM is serving here now"; 503 means "not reclaimable right now".
		if r.Method != http.MethodPost {
			writeJSONError(w, "Only POST allowed", http.StatusMethodNotAllowed)
			return
		}
		err := m.ReleaseForText(time.Duration(m.cfg.ReclaimIdleSec) * time.Second)
		switch {
		case err != nil && retryElsewhere(err):
			writeJSONError(w, err.Error(), http.StatusServiceUnavailable)
		case err != nil:
			writeJSONError(w, err.Error(), http.StatusBadGateway)
		default:
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"engine": m.Engine()})
		}
	})
	mux.HandleFunc("/comfy/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		jobID, stage, sec := m.stage.get()
		json.NewEncoder(w).Encode(map[string]any{"engine": m.Engine(), "warm": m.Warm(), "active": m.ActiveJobs(),
			"job_id": jobID, "stage": stage, "stage_sec": sec})
	})
	return mux
}

func (m *ComfyManager) serveBridge(ctx context.Context) {
	// Loopback only: remote peers arrive through the libp2p proxy tunnel, which dials 127.0.0.1.
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(m.cfg.BridgePort))
	srv := &http.Server{Addr: addr, Handler: m.bridgeMux()}
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	m.log("[COMFY]", fmt.Sprintf("Comfy bridge 監聽 %s", addr))
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		m.log("[ERROR]", fmt.Sprintf("Comfy bridge 啟動失敗: %v", err))
	}
}

// ---------------------------------------------------------------------------------------
// Choosing a machine
// ---------------------------------------------------------------------------------------

// comfyCand is one machine that could run a workflow, as seen by a dispatcher.
type comfyCand struct {
	PeerID     string // "" for this node
	Local      bool
	Engine     string
	Warm       bool
	Active     int // workflow jobs running there
	TextActive int // text requests running or waiting there
	BridgePort int
}

// tier ranks a candidate; lower is better, -1 means "cannot take a job now". allowSwitch says
// whether the swarm is still under its ComfyUI cap, i.e. whether one more vLLM machine may be
// switched.
//
//	0  already comfy, idle, models loaded      -> starts instantly
//	1  already comfy, idle, models not loaded  -> must load models
//	2  vLLM machine with NO text running       -> must be switched first (slow, allowed only
//	                                              under the cap); never one that is serving text
func (c comfyCand) tier(allowSwitch bool) int {
	switch c.Engine {
	case EngineComfy:
		switch {
		case c.Active > 0:
			return -1
		case c.Warm:
			return 0
		default:
			return 1
		}
	case EngineVLLM:
		if allowSwitch && c.TextActive == 0 && c.Active == 0 {
			return 2
		}
	}
	return -1
}

// rankComfyCands orders usable candidates best-first, preferring this node on ties (no network
// hop) and otherwise a stable PeerID order. Candidates that cannot take a job now are dropped.
func rankComfyCands(in []comfyCand, allowSwitch bool) []comfyCand {
	out := make([]comfyCand, 0, len(in))
	for _, c := range in {
		if c.tier(allowSwitch) >= 0 {
			out = append(out, c)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		ti, tj := out[i].tier(allowSwitch), out[j].tier(allowSwitch)
		if ti != tj {
			return ti < tj
		}
		if out[i].Local != out[j].Local {
			return out[i].Local
		}
		return out[i].PeerID < out[j].PeerID
	})
	return out
}

// reservedRecently reports whether a job was sent to peerID so recently that gossip cannot
// have caught up (gossip runs every 3s). It lives on the dispatcher, not the ComfyManager, so
// nodes without a ComfyUI of their own can still dispatch. The peer's bridge stays the
// authority: it answers 503 if two dispatchers raced anyway.
func (d *LocalDispatcher) reservedRecently(peerID string) bool {
	v, ok := d.comfyReserved.Load(peerID)
	if !ok {
		return false
	}
	if time.Since(v.(time.Time)) > 4*time.Second {
		d.comfyReserved.Delete(peerID)
		return false
	}
	return true
}

func (d *LocalDispatcher) reserve(peerID string) { d.comfyReserved.Store(peerID, time.Now()) }

// localTextActive is how much text work this node's own vLLM is doing.
func (d *LocalDispatcher) localTextActive() int {
	n := d.app.Comfy.TextInflight()
	if d.localBusy.Load() {
		n++
	}
	if d.app.Sys != nil {
		n += d.app.Sys.GetMetrics().ActiveRequests
	}
	return n
}

// comfyView snapshots the swarm for one dispatch decision: the candidates, and how many GPU
// machines exist / are already on ComfyUI (for the cap). A peer we just sent a job to counts as
// busy and as comfy even if gossip has not said so yet.
func (d *LocalDispatcher) comfyView() (cands []comfyCand, n, comfyish int) {
	self := d.host.ID().String()
	m := d.app.Comfy
	n = 1
	if m != nil {
		eng := m.Engine()
		if isComfyish(eng) {
			comfyish++
		}
		cands = append(cands, comfyCand{Local: true, Engine: eng, Warm: m.Warm(), Active: m.ActiveJobs(), TextActive: d.localTextActive()})
	}
	for _, p := range d.app.TUI.GetPeers() {
		if p.NodeID == "" || p.NodeID == self || p.Role == RoleRelay || p.Summary == "No GPU Detected" {
			continue
		}
		n++
		eng := p.Engine
		reserved := d.reservedRecently(p.NodeID)
		if isComfyish(eng) || (reserved && servesText(eng)) {
			comfyish++
		}
		if !p.ComfyCapable || p.ComfyBridgePort <= 0 {
			continue
		}
		c := comfyCand{PeerID: p.NodeID, Engine: eng, Warm: p.ComfyWarm, Active: p.ComfyActive, TextActive: p.ActiveRequests, BridgePort: p.ComfyBridgePort}
		if reserved {
			c.Active = 1 // we just sent it work; treat as busy until gossip confirms
		}
		cands = append(cands, c)
	}
	return cands, n, comfyish
}

// bridgePost POSTs body to a peer's bridge through the proxy tunnel and returns the status and
// response body. One request, one response.
func (d *LocalDispatcher) bridgePost(ctx context.Context, peerID string, port int, path string, body []byte, timeout time.Duration) (int, []byte, error) {
	pid, err := peer.Decode(peerID)
	if err != nil {
		return 0, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stream, err := d.host.NewStream(ctx, pid, ProxyProtocolID)
	if err != nil {
		return 0, nil, fmt.Errorf("連線遠端節點失敗: %w", err)
	}
	defer stream.Close()
	if dl, ok := ctx.Deadline(); ok {
		stream.SetDeadline(dl)
	}
	if err := binary.Write(stream, binary.BigEndian, uint16(port)); err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Host = fmt.Sprintf("127.0.0.1:%d", port)
	if err := req.Write(stream); err != nil {
		return 0, nil, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(stream), req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, data, nil
}

// runOnPeer runs a job on a peer's bridge.
func (d *LocalDispatcher) runOnPeer(ctx context.Context, c comfyCand, job ComfyJob, timeout time.Duration) (*ComfyResult, error) {
	body, _ := json.Marshal(job)
	code, data, err := d.bridgePost(ctx, c.PeerID, c.BridgePort, "/comfy/run", body, timeout)
	if err != nil {
		return nil, err
	}
	if code == http.StatusServiceUnavailable {
		return nil, fmt.Errorf("%w: %s", ErrComfyBusy, extractErrMessage(data))
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("遠端節點回傳 %d: %s", code, extractErrMessage(data))
	}
	var res ComfyResult
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, err
	}
	res.NodeID = c.PeerID
	return &res, nil
}

// noIdleTextMachine is true when no machine that serves text is idle right now: this node's own
// vLLM is unusable or busy, and every peer that serves text has work in flight.
func (d *LocalDispatcher) noIdleTextMachine(textPeers []string, peers map[string]GPUInfo) bool {
	if d.localTextUsable() && d.localTextActive() == 0 {
		return false
	}
	for _, id := range textPeers {
		if peerIdleForText(peers[id]) {
			return false
		}
	}
	return true
}

// reclaimForText turns ONE idle comfy machine back into a vLLM machine so a text request has an
// idle machine to run on. It is the mirror of switching a vLLM machine for a workflow, with the
// same rules: never a machine with a job, only one that has been idle for reclaim_idle_sec, and
// only one switch in flight per gateway so a burst of text cannot flip the whole ComfyUI side.
//
// It returns where text can now go: local=true if this very node was flipped, or the peer ID of
// the flipped machine; both empty/false means nothing was reclaimed and the caller keeps its
// normal behaviour (queue on the busy vLLM machines).
func (d *LocalDispatcher) reclaimForText(ctx context.Context, peers map[string]GPUInfo) (peerID string, local bool) {
	cfg := d.app.Config.Comfy
	if !cfg.reclaimEnabled() {
		return "", false
	}
	if !d.reclaiming.CompareAndSwap(false, true) {
		return "", false
	}
	defer d.reclaiming.Store(false)

	minIdle := time.Duration(cfg.ReclaimIdleSec) * time.Second
	timeout := time.Duration(cfg.ReclaimTimeoutSec) * time.Second
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// This node first: no network hop.
	if m := d.app.Comfy; m != nil && m.Engine() == EngineComfy && m.ActiveJobs() == 0 && m.IdleFor() >= minIdle {
		if err := m.ReleaseForText(minIdle); err == nil {
			return "", true
		}
	}

	// Otherwise the peer that has been idle the longest.
	self := d.host.ID().String()
	var best GPUInfo
	for _, p := range peers {
		if p.NodeID == "" || p.NodeID == self || p.Role == RoleRelay || p.Summary == "No GPU Detected" {
			continue
		}
		if p.Engine != EngineComfy || p.ComfyActive > 0 || p.ComfyBridgePort <= 0 || d.reservedRecently(p.NodeID) {
			continue
		}
		if time.Duration(p.ComfyIdleSec)*time.Second < minIdle {
			continue
		}
		if best.NodeID == "" || p.ComfyIdleSec > best.ComfyIdleSec {
			best = p
		}
	}
	if best.NodeID == "" {
		return "", false
	}
	d.reserve(best.NodeID) // keep workflow jobs away while it switches
	defer d.comfyReserved.Delete(best.NodeID)
	d.app.TUI.AddLog("[COMFY]", fmt.Sprintf("文字請求沒有空閒機器，回收閒置的 ComfyUI 機器 %s..", best.NodeID[:8]))
	code, data, err := d.bridgePost(ctx, best.NodeID, best.ComfyBridgePort, "/comfy/release", nil, timeout)
	if err != nil || code != http.StatusOK {
		msg := ""
		if err != nil {
			msg = err.Error()
		} else {
			msg = fmt.Sprintf("HTTP %d %s", code, extractErrMessage(data))
		}
		d.app.TUI.AddLog("[WARN]", fmt.Sprintf("回收 %s.. 失敗，文字改由現有 vLLM 機器處理: %s", best.NodeID[:8], msg))
		return "", false
	}
	return best.NodeID, false
}

// dispatchComfy finds a machine and runs the job.
//
// Preference: a comfy machine that is idle and warm, then one that is idle but cold, then an
// idle vLLM machine to switch (only while the swarm is under its ComfyUI cap, and never one
// that is serving text). When nothing qualifies the job WAITS, up to queue_wait_sec, rather
// than switching a busy machine. A machine that answers "busy" is skipped for a moment and the
// next best is tried, so racing dispatchers cannot double-book a GPU.
func (d *LocalDispatcher) dispatchComfy(ctx context.Context, job ComfyJob, t *comfyTracker) (*ComfyResult, error) {
	m := d.app.Comfy
	cfg := d.app.Config.Comfy
	jobTimeout := time.Duration(cfg.TimeoutSec) * time.Second
	// A job that makes a machine switch also waits for ComfyUI to start and for the cap check.
	remoteTimeout := jobTimeout + time.Duration(cfg.StartupTimeoutSec)*time.Second + 20*time.Second
	giveUp := time.Now().Add(time.Duration(cfg.QueueWaitSec) * time.Second)
	skip := map[string]time.Time{}

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		all, n, comfyish := d.comfyView()
		allowSwitch := comfyish < comfyAllowance(n, cfg.MaxRatio)
		var cands []comfyCand
		for _, c := range all {
			if t, ok := skip[c.PeerID]; ok && time.Since(t) < 2*time.Second {
				continue
			}
			cands = append(cands, c)
		}
		for _, c := range rankComfyCands(cands, allowSwitch) {
			var res *ComfyResult
			var err error
			if c.Local {
				t.assign(d.host.ID().String(), true, 0)
				res, err = m.Run(ctx, job)
				if res != nil {
					res.NodeID = d.host.ID().String()
				}
			} else {
				d.reserve(c.PeerID)
				t.assign(c.PeerID, false, c.BridgePort)
				d.app.TUI.AddLog("[COMFY]", fmt.Sprintf("工作流派發到 %s.. (tier %d, 角色 %s)", c.PeerID[:8], c.tier(allowSwitch), c.Engine))
				res, err = d.runOnPeer(ctx, c, job, remoteTimeout)
				// The mark only bridges the gossip gap while the job is starting or running.
				// Once it is over the machine is free (and, after a success, warm), so the next
				// user must be able to pick it at once instead of waiting for the mark to expire.
				d.comfyReserved.Delete(c.PeerID)
			}
			if err == nil {
				return res, nil
			}
			t.queued()
			if retryElsewhere(err) {
				skip[c.PeerID] = time.Now()
				continue
			}
			if c.Local {
				// A real failure on this node (bad workflow, missing model): another machine
				// would fail the same way, so report it instead of hopping around.
				return nil, err
			}
			d.app.TUI.AddLog("[WARN]", fmt.Sprintf("遠端節點 %s.. 執行失敗，改試其他節點: %v", c.PeerID[:8], err))
			skip[c.PeerID] = time.Now()
		}
		if time.Now().After(giveUp) {
			return nil, errors.New("目前沒有可用的 ComfyUI 機器（忙碌中、已達 ComfyUI 台數上限，或沒有支援的機器）")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func extractErrMessage(b []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(b, &e) == nil && e.Error.Message != "" {
		return e.Error.Message
	}
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// lastUserText extracts the prompt from an OpenAI chat or completions body.
func lastUserText(req map[string]any) string {
	if msgs, ok := req["messages"].([]any); ok {
		for i := len(msgs) - 1; i >= 0; i-- {
			msg, _ := msgs[i].(map[string]any)
			if msg == nil || msg["role"] != "user" {
				continue
			}
			switch c := msg["content"].(type) {
			case string:
				return strings.TrimSpace(c)
			case []any:
				var parts []string
				for _, p := range c {
					if pm, ok := p.(map[string]any); ok && pm["type"] == "text" {
						if s, ok := pm["text"].(string); ok {
							parts = append(parts, s)
						}
					}
				}
				return strings.TrimSpace(strings.Join(parts, "\n"))
			}
		}
	}
	if p, ok := req["prompt"].(string); ok {
		return strings.TrimSpace(p)
	}
	return ""
}

// handleComfyRequest serves a request whose model is the fake workflow model.
func (d *LocalDispatcher) handleComfyRequest(w http.ResponseWriter, r *http.Request, req map[string]any) {
	prompt := lastUserText(req)
	if prompt == "" {
		writeJSONError(w, "需要提供 prompt：請在最後一則 user 訊息放入描述文字", http.StatusBadRequest)
		return
	}
	job := ComfyJob{Prompt: prompt}
	if n, ok := req["seed"].(float64); ok {
		s := int64(n)
		job.Seed = &s
	}
	if s, ok := req["negative_prompt"].(string); ok {
		job.Negative = s
	}

	job.ID = fmt.Sprintf("job-%d", time.Now().UnixNano())
	model, _ := req["model"].(string)
	now := time.Now().Unix()
	isChat := strings.Contains(r.URL.Path, "chat")
	stream, _ := req["stream"].(bool)
	w.Header().Set("Access-Control-Allow-Origin", "*")

	// A streaming response starts before the job does, so its HTTP status is always 200 and a
	// failure is reported inside the stream.
	id := "comfy-" + job.ID
	object := "chat.completion.chunk"
	if !isChat {
		object = "text_completion"
	}
	send := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	chunk := func(text string, finish any) map[string]any {
		choice := map[string]any{"index": 0, "finish_reason": finish}
		if isChat {
			delta := map[string]any{}
			if text != "" {
				delta = map[string]any{"role": "assistant", "content": text}
			}
			choice["delta"] = delta
		} else {
			choice["text"] = text
		}
		return map[string]any{"id": id, "object": object, "created": now, "model": model, "choices": []any{choice}}
	}

	var res *ComfyResult
	var err error
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no") // stop reverse proxies holding the progress back
		w.WriteHeader(http.StatusOK)
		res, err = d.waitWithProgress(r.Context(), job, func(line string) { send(chunk(line+"\n", nil)) })
	} else {
		res, err = d.dispatchComfy(r.Context(), job, nil)
	}
	if err != nil {
		d.app.TUI.UpdateStats(func(st *Stats) { st.requests++; st.errorCount++ })
		msg := "ComfyUI 工作流失敗: " + err.Error()
		if stream {
			last := chunk("\n"+msg+"\n", "stop")
			last["error"] = map[string]any{"message": msg}
			send(last)
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		code := http.StatusBadGateway
		if strings.Contains(err.Error(), "沒有可用") {
			code = http.StatusServiceUnavailable
		}
		writeJSONError(w, msg, code)
		return
	}
	d.app.TUI.UpdateStats(func(st *Stats) { st.requests++; st.successCount++ })

	var md strings.Builder
	for i, im := range res.Images {
		if i > 0 {
			md.WriteString("\n\n")
		}
		fmt.Fprintf(&md, "![%s](data:%s;base64,%s)", im.Filename, im.MIME, im.B64)
	}
	extra := map[string]any{"prompt_id": res.PromptID, "seconds": res.Seconds, "node_id": res.NodeID, "switched": res.Switched, "images": res.Images}

	if stream {
		send(chunk(fmt.Sprintf("完成（生成耗時 %.1f 秒）\n\n", res.Seconds)+md.String(), nil))
		last := chunk("", "stop")
		last["comfyui"] = extra
		send(last)
		fmt.Fprint(w, "data: [DONE]\n\n")
		return
	}

	id = "comfy-" + res.PromptID
	w.Header().Set("Content-Type", "application/json")
	var out map[string]any
	if isChat {
		out = map[string]any{"id": id, "object": "chat.completion", "created": now, "model": model,
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": md.String()}, "finish_reason": "stop"}}}
	} else {
		out = map[string]any{"id": id, "object": "text_completion", "created": now, "model": model,
			"choices": []any{map[string]any{"index": 0, "text": md.String(), "finish_reason": "stop"}}}
	}
	out["usage"] = map[string]int{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}
	out["comfyui"] = extra
	json.NewEncoder(w).Encode(out)
}

// peerIdleForText is true when a machine can take text work without waiting: its vLLM has no
// running or waiting requests.
func peerIdleForText(p GPUInfo) bool { return p.ActiveRequests == 0 }

// orderPeersForText puts idle machines first, keeping the original order inside each group so
// the caller's round-robin still spreads load. Only machines that serve text are passed in.
func orderPeersForText(ids []string, peers map[string]GPUInfo) []string {
	idle := make([]string, 0, len(ids))
	rest := make([]string, 0, len(ids))
	for _, id := range ids {
		if peerIdleForText(peers[id]) {
			idle = append(idle, id)
		} else {
			rest = append(rest, id)
		}
	}
	return append(idle, rest...)
}

// anyPeerHasComfy reports whether any known peer takes part in engine switching.
func anyPeerHasComfy(peers map[string]GPUInfo) bool {
	for _, p := range peers {
		if p.ComfyCapable {
			return true
		}
	}
	return false
}

// pickTextPeer chooses the target for one text attempt. peerIDs is already ordered idle-first
// with idleN idle entries. The first idleN attempts rotate (rr) inside the idle group so load
// still spreads; later attempts walk the busy remainder in order, so a failing idle peer is
// replaced by the next best instead of repeating.
func pickTextPeer(peerIDs []string, idleN, rr, attempt int) string {
	if idleN > 0 && attempt <= idleN {
		return peerIDs[(rr+attempt-1)%idleN]
	}
	rest := len(peerIDs) - idleN
	if rest <= 0 {
		return peerIDs[(rr+attempt-1)%len(peerIDs)]
	}
	return peerIDs[idleN+(attempt-idleN-1)%rest]
}
