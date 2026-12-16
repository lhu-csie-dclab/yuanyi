package main

// Progress reporting for workflow requests. Switching a machine to ComfyUI takes long enough
// that a silent connection looks dead, so streaming clients are told what is happening.
//
// The machine running the job records its stage; the gateway reads it (directly for itself,
// through /comfy/status for a peer). Polling keeps the libp2p tunnel unchanged: it carries one
// request and one response per stream and buffers the response.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const (
	StageSleepingVLLM  = "sleeping_vllm"
	StageStartingComfy = "starting_comfyui"
	StageCheckingCap   = "checking_cap"
	StageRunning       = "running"
)

// comfyStage is what a node is doing for the job that holds its slot.
type comfyStage struct {
	mu    sync.Mutex
	jobID string
	name  string
	since time.Time
}

func (s *comfyStage) begin(jobID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobID, s.name, s.since = jobID, "", time.Now()
}

func (s *comfyStage) set(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.name, s.since = name, time.Now()
}

func (s *comfyStage) get() (jobID, name string, sec int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.name == "" {
		return s.jobID, "", 0
	}
	return s.jobID, s.name, int(time.Since(s.since).Seconds())
}

// comfyTracker tells the gateway where its job currently is. A nil tracker ignores everything.
type comfyTracker struct {
	mu         sync.Mutex
	jobID      string
	peerID     string
	local      bool
	bridgePort int
}

func (t *comfyTracker) assign(peerID string, local bool, bridgePort int) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.peerID, t.local, t.bridgePort = peerID, local, bridgePort
}

func (t *comfyTracker) queued() { t.assign("", false, 0) }

func (t *comfyTracker) where() (peerID string, local bool, bridgePort int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.peerID, t.local, t.bridgePort
}

// comfyStageOf returns the stage of this request's job, or "queued" while no machine has it.
// An empty stage means the chosen machine has not reported one for this job (yet).
func (d *LocalDispatcher) comfyStageOf(ctx context.Context, t *comfyTracker) string {
	peerID, local, port := t.where()
	switch {
	case local:
		if m := d.app.Comfy; m != nil {
			if id, name, _ := m.stage.get(); id == t.jobID {
				return name
			}
		}
		return ""
	case peerID == "":
		return "queued"
	}
	code, data, err := d.bridgePost(ctx, peerID, port, "/comfy/status", nil, 3*time.Second)
	if err != nil || code != http.StatusOK {
		return ""
	}
	var st struct {
		JobID string `json:"job_id"`
		Stage string `json:"stage"`
	}
	if json.Unmarshal(data, &st) != nil || st.JobID != t.jobID {
		return ""
	}
	return st.Stage
}

func comfyStageText(stage string) string {
	switch stage {
	case "queued":
		return "排隊中：目前沒有空閒的機器，等待中"
	case StageSleepingVLLM:
		return "啟動中 1/3：暫停 vLLM、釋放 GPU"
	case StageStartingComfy:
		return "啟動中 2/3：啟動 ComfyUI"
	case StageCheckingCap:
		return "啟動中 3/3：確認叢集 ComfyUI 台數"
	case StageRunning:
		return "ComfyUI 已啟動完畢，工作流運行中"
	default:
		return "處理中"
	}
}

// waitWithProgress runs the job and calls report on every stage change, and at least once per
// interval so that neither the user nor an idle-timeout sees a silent connection.
func (d *LocalDispatcher) waitWithProgress(ctx context.Context, job ComfyJob, report func(line string)) (*ComfyResult, error) {
	interval := time.Duration(d.app.Config.Comfy.ProgressIntervalSec) * time.Second
	poll := time.Second
	if d.progressEvery > 0 { // tests
		interval, poll = d.progressEvery, d.progressEvery/4
	}

	t := &comfyTracker{jobID: job.ID}
	type outcome struct {
		res *ComfyResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := d.dispatchComfy(ctx, job, t)
		done <- outcome{res, err}
	}()

	start := time.Now()
	report("已收到請求，正在尋找可用的機器")
	last, lastAt := "", time.Now()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		select {
		case o := <-done:
			return o.res, o.err
		case <-ticker.C:
		}
		stage := d.comfyStageOf(ctx, t)
		changed := stage != "" && stage != last
		if !changed && time.Since(lastAt) < interval {
			continue
		}
		if stage != "" {
			last = stage
		}
		lastAt = time.Now()
		line := comfyStageText(last)
		if !changed {
			line = "仍在進行：" + line
		}
		report(fmt.Sprintf("%s（已 %d 秒）", line, int(time.Since(start).Seconds())))
	}
}
