// Copyright 2026 LHU CSIE DCLAB (yuanyi) Authors.
// SPDX-License-Identifier: Apache-2.0
//
// engine.go -- which engine a machine is running right now, and how it switches.
//
// The cluster is split by MACHINE, not by memory. A machine's GPU belongs to exactly one engine
// at a time:
//
//	vllm   the default. Serves text (and P/D). Every node starts here.
//	comfy  vLLM is asleep (weights offloaded, KV cache dropped), ComfyUI holds the GPU.
//
// With N GPU machines in the swarm at most floor(N * comfy.max_ratio) of them (default one half)
// may be in the comfy role; the rest stay vLLM, so text always has at least half the machines.
// A machine switches only when it is idle, and only when a workflow job needs it; after the job
// it STAYS comfy (nothing is unloaded), so the next workflow user starts instantly. Nothing
// here ever interrupts a running job of either kind.
//
// Switching uses vLLM's own sleep mode (POST /sleep, POST /wake_up), which frees the GPU in
// seconds without killing the server; see docs/zh_tw/COMFYUI.md.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Values of GPUInfo.Engine. The empty string means "this node does not take part in engine
// switching" (older builds, or comfy disabled); such a node is always a vLLM machine.
const (
	EngineVLLM    = "vllm"
	EngineComfy   = "comfy"
	EngineToComfy = "to_comfy" // vLLM going to sleep / ComfyUI starting
	EngineToVLLM  = "to_vllm"  // ComfyUI being released / vLLM waking
)

var (
	// ErrComfyBusy: this machine is running (or switching for) another job. Try another.
	ErrComfyBusy = errors.New("comfyui busy")
	// ErrComfyNotReady: ComfyUI is not answering.
	ErrComfyNotReady = errors.New("comfyui not ready")
	// ErrComfyCap: switching this machine would put more than the allowed share of the cluster
	// on ComfyUI.
	ErrComfyCap = errors.New("comfyui machine cap reached")
	// ErrTextBusy: this machine is serving text, so it must not be switched.
	ErrTextBusy = errors.New("machine busy with text")
)

// retryElsewhere is true for "this machine cannot take the job now, another might".
func retryElsewhere(err error) bool {
	return errors.Is(err, ErrComfyBusy) || errors.Is(err, ErrComfyNotReady) ||
		errors.Is(err, ErrComfyCap) || errors.Is(err, ErrTextBusy)
}

// servesText reports whether a machine in this role can answer text requests.
func servesText(engine string) bool { return engine == "" || engine == EngineVLLM }

// peerServesText is servesText for a gossiped peer.
func peerServesText(p GPUInfo) bool { return servesText(p.Engine) }

// isComfyish is true while a machine holds, or is moving to or from, the ComfyUI role. Those
// machines count against the cap: a machine that is still releasing ComfyUI is not yet free.
func isComfyish(engine string) bool {
	return engine == EngineComfy || engine == EngineToComfy || engine == EngineToVLLM
}

// comfyAllowance is how many machines may be ComfyUI out of n, rounding DOWN so the cap is
// never exceeded: n=1 -> 0, 2 -> 1, 3 -> 1, 4 -> 2, 5 -> 2.
func comfyAllowance(n int, ratio float64) int {
	if n <= 0 || ratio <= 0 {
		return 0
	}
	if ratio > 0.5 {
		ratio = 0.5
	}
	return int(math.Floor(float64(n)*ratio + 1e-9))
}

// comfyMember is one machine currently counted against the cap.
type comfyMember struct {
	ID   string
	Keep bool // has a job or warm models: it should win a tie against a fresh switcher
}

// clusterCounts counts the GPU machines this node knows about (itself included) and which of
// them are in the comfy role. Relay-only nodes and nodes without a GPU are not machines for
// this purpose. selfEngine may be "" for a node without ComfyUI support.
func clusterCounts(selfID, selfEngine string, selfKeep bool, peers map[string]GPUInfo) (n int, members []comfyMember) {
	n = 1
	if isComfyish(selfEngine) {
		members = append(members, comfyMember{ID: selfID, Keep: selfKeep})
	}
	for id, p := range peers {
		if id == selfID || p.NodeID == selfID || p.Role == RoleRelay || p.Summary == "No GPU Detected" {
			continue
		}
		n++
		if isComfyish(p.Engine) {
			members = append(members, comfyMember{ID: id, Keep: p.ComfyWarm || p.ComfyActive > 0})
		}
	}
	return n, members
}

// losesCapTieBreak decides, deterministically and identically on every node, which machines
// must give up their comfy role when concurrent switches pushed the count past the allowance.
// Machines that already hold a job or warm models are kept first, then lower IDs. Every node
// evaluates the same rule over (nearly) the same gossip, so exactly the same machines lose.
func losesCapTieBreak(selfID string, members []comfyMember, allowance int) bool {
	sorted := append([]comfyMember(nil), members...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Keep != sorted[j].Keep {
			return sorted[i].Keep
		}
		return sorted[i].ID < sorted[j].ID
	})
	for i, m := range sorted {
		if m.ID == selfID {
			return i >= allowance
		}
	}
	return false
}

// ---------------------------------------------------------------------------------------
// vLLM sleep control
// ---------------------------------------------------------------------------------------

// VLLMControl puts the local vLLM to sleep and wakes it. It is an interface so the switching
// logic can be tested without a GPU.
type VLLMControl interface {
	Sleep(ctx context.Context, level int) error
	Wake(ctx context.Context) error
}

// httpVLLMControl drives vLLM's dev-mode endpoints. They exist only when vLLM was started with
// --enable-sleep-mode and VLLM_SERVER_DEV_MODE=1 (runner.go adds both when comfy.enabled).
type httpVLLMControl struct {
	base   string
	client *http.Client
}

func newHTTPVLLMControl(port int) *httpVLLMControl {
	if port <= 0 {
		port = 8100
	}
	return &httpVLLMControl{base: fmt.Sprintf("http://127.0.0.1:%d", port), client: &http.Client{Timeout: 5 * time.Minute}}
}

func (c *httpVLLMControl) post(ctx context.Context, path string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("vLLM %s -> HTTP %d: %s (vLLM 需以 --enable-sleep-mode 與 VLLM_SERVER_DEV_MODE=1 啟動)",
			path, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func (c *httpVLLMControl) Sleep(ctx context.Context, level int) error {
	return c.post(ctx, "/sleep?level="+strconv.Itoa(level))
}
func (c *httpVLLMControl) Wake(ctx context.Context) error { return c.post(ctx, "/wake_up") }

// ---------------------------------------------------------------------------------------
// The engine state machine
// ---------------------------------------------------------------------------------------

// Engine reports this node's role for gossip. Nil-safe: a node without ComfyUI returns "".
func (m *ComfyManager) Engine() string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.role
}

// Capable reports whether this node can take the comfy role at all.
func (m *ComfyManager) Capable() bool { return m != nil }

// Warm reports whether this machine is in the comfy role and has finished a job (its models
// are still loaded).
func (m *ComfyManager) Warm() bool { return m != nil && m.warm.Load() }

// ActiveJobs is the number of workflow jobs running here (0 or 1).
func (m *ComfyManager) ActiveJobs() int {
	if m == nil {
		return 0
	}
	return int(m.active.Load())
}

// EnterText admits one text request to the local vLLM, or refuses when this machine is not in
// the vLLM role. While any text request is inside, the machine cannot be switched -- this is
// what guarantees a workflow never interrupts text. Nil-safe: without ComfyUI always admits.
func (m *ComfyManager) EnterText() bool {
	if m == nil {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.role != EngineVLLM {
		return false
	}
	m.textInflight++
	return true
}

// ExitText pairs with a successful EnterText.
func (m *ComfyManager) ExitText() {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.textInflight > 0 {
		m.textInflight--
	}
	m.mu.Unlock()
}

// TextAllowed is true when this machine currently serves text.
func (m *ComfyManager) TextAllowed() bool {
	if m == nil {
		return true
	}
	return servesText(m.Engine())
}

// TextInflight is the number of text requests currently admitted.
func (m *ComfyManager) TextInflight() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.textInflight
}

func (m *ComfyManager) selfID() string {
	if m.app != nil && m.app.P2P != nil && m.app.P2P.host != nil {
		return m.app.P2P.host.ID().String()
	}
	return "self"
}

func (m *ComfyManager) peers() map[string]GPUInfo {
	if m.app == nil || m.app.TUI == nil {
		return nil
	}
	return m.app.TUI.GetPeers()
}

func (m *ComfyManager) localVLLMActive() int {
	if m.app != nil && m.app.Sys != nil {
		return m.app.Sys.GetMetrics().ActiveRequests
	}
	return 0
}

func (m *ComfyManager) setRole(r string) {
	m.mu.Lock()
	m.role = r
	m.mu.Unlock()
	if r == EngineComfy {
		// A machine that has only just become ComfyUI counts as "just used": it is not
		// reclaimed for text until it has been idle for a while.
		m.comfySince.Store(time.Now().UnixNano())
	}
}

// IdleFor is how long this machine has been in the comfy role without a job (0 in any other
// role, or while a job runs).
func (m *ComfyManager) IdleFor() time.Duration {
	if m == nil || m.Engine() != EngineComfy || m.active.Load() > 0 {
		return 0
	}
	last := m.comfySince.Load()
	if j := m.lastJob.Load(); j > last {
		last = j
	}
	if last == 0 {
		return 0
	}
	return time.Since(time.Unix(0, last))
}

// convertToComfy moves this machine vllm -> comfy. The caller holds the job slot, so at most
// one switch or job runs here. Any failure rolls back to vLLM and leaves the machine as it was.
func (m *ComfyManager) convertToComfy(ctx context.Context) error {
	ratio := m.cfg.MaxRatio
	n, members := clusterCounts(m.selfID(), EngineVLLM, false, m.peers())
	if len(members)+1 > comfyAllowance(n, ratio) {
		return fmt.Errorf("%w: %d machines in swarm allow %d on ComfyUI, %d already are",
			ErrComfyCap, n, comfyAllowance(n, ratio), len(members))
	}

	// The role flips under the same lock text requests use to enter, so no text request can
	// slip in between "idle" and "switching".
	m.mu.Lock()
	if m.role != EngineVLLM {
		m.mu.Unlock()
		return ErrComfyBusy
	}
	if m.textInflight > 0 || m.localVLLMActive() > 0 {
		m.mu.Unlock()
		return ErrTextBusy
	}
	m.role = EngineToComfy
	m.mu.Unlock()
	m.log("[ENGINE]", "vLLM → ComfyUI：休眠 vLLM、啟動 ComfyUI")

	rollback := func(cause error) error {
		m.stopComfy()
		m.ready.Store(false)
		m.warm.Store(false)
		m.restoreVLLM()
		return cause
	}

	m.stage.set(StageSleepingVLLM)
	if err := m.vllm.Sleep(ctx, m.cfg.SleepLevel); err != nil {
		// Whatever state vLLM is in now, ask it to wake; restoreVLLM retries until it does.
		return rollback(fmt.Errorf("vLLM 休眠失敗: %w", err))
	}
	m.stage.set(StageStartingComfy)
	if err := m.startComfy(); err != nil {
		return rollback(fmt.Errorf("啟動 ComfyUI 失敗: %w", err))
	}
	if err := m.waitReady(ctx, time.Duration(m.cfg.StartupTimeoutSec)*time.Second); err != nil {
		return rollback(fmt.Errorf("等待 ComfyUI 就緒失敗: %w", err))
	}

	// Two machines may have switched within one gossip interval (3s) and so both passed the
	// check above. Wait for gossip to catch up, then re-count; the machines that lose the
	// deterministic tie-break go back to vLLM before taking any job.
	m.stage.set(StageCheckingCap)
	select {
	case <-time.After(m.settle):
	case <-ctx.Done():
		return rollback(ctx.Err())
	}
	n, members = clusterCounts(m.selfID(), EngineToComfy, false, m.peers())
	if allowed := comfyAllowance(n, ratio); len(members) > allowed && losesCapTieBreak(m.selfID(), members, allowed) {
		return rollback(fmt.Errorf("%w: 與其他機器同時切換，依規則讓出", ErrComfyCap))
	}

	m.setRole(EngineComfy)
	m.log("[ENGINE]", "本機已切換為 ComfyUI 角色，保持載入以供下一位使用者")
	return nil
}

// restoreVLLM wakes vLLM and returns the machine to the vLLM role. While it cannot, the role
// stays to_vllm: the machine advertises that it cannot serve text instead of pretending, and
// keeps retrying in the background.
func (m *ComfyManager) restoreVLLM() {
	m.setRole(EngineToVLLM)
	try := func() bool {
		ctx, cancel := context.WithTimeout(m.baseCtx(), 2*time.Minute)
		defer cancel()
		if err := m.vllm.Wake(ctx); err != nil {
			m.log("[ENGINE]", fmt.Sprintf("喚醒 vLLM 失敗，稍後重試: %v", err))
			return false
		}
		return true
	}
	if try() {
		m.setRole(EngineVLLM)
		return
	}
	go func() {
		for {
			select {
			case <-m.baseCtx().Done():
				return
			case <-time.After(m.retryEvery):
			}
			if try() {
				m.setRole(EngineVLLM)
				m.log("[ENGINE]", "vLLM 已恢復")
				return
			}
		}
	}()
}

// switchBack releases ComfyUI and wakes vLLM. The caller holds the job slot and has already
// checked the machine is in the comfy role with no job running.
func (m *ComfyManager) switchBack() {
	m.mu.Lock()
	m.role = EngineToVLLM
	m.mu.Unlock()
	m.stopComfy()
	m.ready.Store(false)
	m.warm.Store(false)
	m.restoreVLLM()
}

// ConvertToVLLM returns an idle comfy machine to the vLLM role. It refuses while a job runs.
func (m *ComfyManager) ConvertToVLLM() error {
	if m == nil {
		return nil
	}
	select {
	case m.slot <- struct{}{}:
	default:
		return ErrComfyBusy
	}
	defer func() { <-m.slot }()
	if m.Engine() != EngineComfy {
		return nil
	}
	m.switchBack()
	return nil
}

// ReleaseForText is how a text request reclaims this machine. It succeeds only when the machine
// is in the comfy role, has no job, and has been idle for at least minIdle -- a machine that
// just finished work is left warm for the next workflow user. It returns only once vLLM is
// serving again; if vLLM could not be woken it says so (and keeps retrying in the background),
// so the caller can fall back to another machine instead of waiting on a dead one.
func (m *ComfyManager) ReleaseForText(minIdle time.Duration) error {
	if m == nil {
		return ErrComfyNotReady
	}
	select {
	case m.slot <- struct{}{}:
	default:
		return ErrComfyBusy // a job or a switch is in progress
	}
	defer func() { <-m.slot }()
	switch m.Engine() {
	case EngineVLLM:
		return nil // already serving text
	case EngineComfy:
	default:
		return ErrComfyBusy // mid-switch
	}
	if m.active.Load() > 0 || m.IdleFor() < minIdle {
		return ErrComfyBusy
	}
	m.log("[ENGINE]", "文字請求需要空閒機器：ComfyUI → vLLM")
	m.switchBack()
	if m.Engine() != EngineVLLM {
		return fmt.Errorf("%w: vLLM 尚未恢復", ErrComfyNotReady)
	}
	return nil
}

// idleRevertLoop is optional (comfy.idle_revert_sec > 0): a comfy machine that has been idle
// that long goes back to vLLM. Off by default, because the point is to stay ready.
func (m *ComfyManager) idleRevertLoop(ctx context.Context) {
	if m.cfg.IdleRevertSec <= 0 {
		return
	}
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		last := time.Unix(0, m.lastJob.Load())
		if m.Engine() == EngineComfy && m.active.Load() == 0 && time.Since(last) > time.Duration(m.cfg.IdleRevertSec)*time.Second {
			m.log("[ENGINE]", "ComfyUI 閒置逾時，切回 vLLM")
			m.ConvertToVLLM()
		}
	}
}

// ---------------------------------------------------------------------------------------
// ComfyUI process
// ---------------------------------------------------------------------------------------

func (m *ComfyManager) baseCtx() context.Context {
	if m.ctx != nil {
		return m.ctx
	}
	return context.Background()
}

// startComfy launches ComfyUI (manage=true) or just confirms there is an external one to use.
func (m *ComfyManager) startComfy() error {
	if !m.cfg.Manage {
		return nil
	}
	if m.cfg.Dir == "" {
		return errors.New("comfy.manage 為 true 但 comfy.dir 未設定")
	}
	mainPy := filepath.Join(m.cfg.Dir, "main.py")
	if _, err := os.Stat(mainPy); err != nil {
		return fmt.Errorf("找不到 %s: %w", mainPy, err)
	}
	py := m.cfg.Python
	if py == "" {
		py = "python3"
	}
	// argv only, never a shell. The process must outlive the request that triggered the switch,
	// so it is bound to the agent's context, not the request's.
	cmd := exec.CommandContext(m.baseCtx(), py, "main.py", "--listen", "127.0.0.1", "--port", strconv.Itoa(m.cfg.Port))
	cmd.Dir = m.cfg.Dir
	prepareProcessTree(cmd)
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		return err
	}
	if err := superviseProcessTree(cmd); err != nil {
		m.log("[COMFY]", fmt.Sprintf("無法納管 ComfyUI 行程樹: %v", err))
	}
	m.mu.Lock()
	m.cmd = cmd
	m.mu.Unlock()
	pipe := func(r io.Reader) {
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			if n > 0 && m.app != nil && m.app.TUI != nil {
				for _, line := range strings.Split(strings.TrimRight(string(buf[:n]), "\n"), "\n") {
					m.app.TUI.AddVLLMLog("[comfy] " + line)
				}
			}
			if err != nil {
				return
			}
		}
	}
	go pipe(stdout)
	go pipe(stderr)
	go func() {
		cmd.Wait()
		m.mu.Lock()
		if m.cmd == cmd {
			m.cmd = nil
		}
		m.mu.Unlock()
		m.ready.Store(false)
	}()
	return nil
}

// stopComfy releases the GPU held by ComfyUI: kills the process this agent started, or asks an
// external ComfyUI to drop its models.
func (m *ComfyManager) stopComfy() {
	m.mu.Lock()
	cmd := m.cmd
	m.cmd = nil
	m.mu.Unlock()
	if cmd != nil {
		if err := killProcessTree(cmd); err != nil {
			m.log("[COMFY]", fmt.Sprintf("無法完全終止 ComfyUI 行程樹: %v", err))
		}
		return
	}
	if !m.cfg.Manage {
		ctx, cancel := context.WithTimeout(m.baseCtx(), 10*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, m.baseURL()+"/free",
			strings.NewReader(`{"unload_models":true,"free_memory":true}`))
		req.Header.Set("Content-Type", "application/json")
		if resp, err := m.client.Do(req); err == nil {
			resp.Body.Close()
		}
	}
}

// waitReady polls ComfyUI's /system_stats until it answers.
func (m *ComfyManager) waitReady(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	hc := &http.Client{Timeout: 3 * time.Second}
	for {
		if resp, err := hc.Get(m.baseURL() + "/system_stats"); err == nil {
			ok := resp.StatusCode == http.StatusOK
			resp.Body.Close()
			if ok {
				m.ready.Store(true)
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%v 內 ComfyUI 沒有回應", timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// watchReady keeps ready/warm honest while this machine is in the comfy role: if ComfyUI dies,
// warm is cleared so the node never advertises models that are gone.
func (m *ComfyManager) watchReady(ctx context.Context) {
	hc := &http.Client{Timeout: 3 * time.Second}
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if m.Engine() != EngineComfy {
			continue
		}
		ok := false
		if resp, err := hc.Get(m.baseURL() + "/system_stats"); err == nil {
			ok = resp.StatusCode == http.StatusOK
			resp.Body.Close()
		}
		if was := m.ready.Swap(ok); was && !ok {
			m.warm.Store(false)
			m.log("[COMFY]", "ComfyUI 無回應")
		}
	}
}

// vllmSleepFlags are what runner.go must add to the vLLM command line for switching to work.
func vllmSleepFlags(cfg *ClientConfig) (env []string, args []string) {
	if cfg == nil || !cfg.Comfy.Enabled {
		return nil, nil
	}
	return []string{"VLLM_SERVER_DEV_MODE=1"}, []string{"--enable-sleep-mode"}
}
