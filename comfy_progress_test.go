package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const streamJob = `{"model":"comfyui10s","stream":true,"messages":[{"role":"user","content":"a cat"}]}`

func streamCall(n *testNode, path, body string) (int, string) {
	rec := httptest.NewRecorder()
	n.d.handleProxyRequest(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return rec.Code, rec.Body.String()
}

// inOrder fails unless every part appears in s after the previous one.
func inOrder(t *testing.T, s string, parts ...string) {
	t.Helper()
	rest := s
	for _, p := range parts {
		i := strings.Index(rest, p)
		if i < 0 {
			t.Fatalf("missing (or out of order) %q in:\n%s", p, s)
		}
		rest = rest[i+len(p):]
	}
}

func TestProgressWhileSwitchingAndRunning(t *testing.T) {
	a := newTestNode(t, true, 200*time.Millisecond, nil)
	b := newTestNode(t, true, 0, nil)
	mesh(t, a, b)
	a.app.Comfy.settle = 150 * time.Millisecond
	a.d.progressEvery = 40 * time.Millisecond
	// b is busy with text, so the job must switch a itself.
	a.see(t, b, func(i *GPUInfo) { i.ActiveRequests = 3 })

	code, out := streamCall(a, "/v1/chat/completions", streamJob)
	if code != http.StatusOK {
		t.Fatalf("code %d: %s", code, out)
	}
	inOrder(t, out, "已收到請求", "啟動中 3/3", "啟動完畢，工作流運行中", "仍在進行：ComfyUI 已啟動完畢", "完成（生成耗時", "data:image/", `"finish_reason":"stop"`, "data: [DONE]")
}

func TestProgressFromPeer(t *testing.T) {
	a := newTestNode(t, false, 0, nil) // gateway without ComfyUI
	b := newTestNode(t, true, 300*time.Millisecond, nil)
	b.makeComfy(time.Minute)
	a.see(t, b, nil)
	a.d.progressEvery = 40 * time.Millisecond

	_, out := streamCall(a, "/v1/chat/completions", streamJob)
	inOrder(t, out, "已收到請求", "啟動完畢，工作流運行中", "仍在進行", "完成（生成耗時", "data: [DONE]")
}

func TestProgressQueuedThenErrorInsideStream(t *testing.T) {
	a := newTestNode(t, false, 0, func(c *ClientConfig) { c.Comfy.QueueWaitSec = 1 })
	a.d.progressEvery = 100 * time.Millisecond

	code, out := streamCall(a, "/v1/chat/completions", streamJob)
	if code != http.StatusOK {
		t.Fatalf("a started stream keeps 200, got %d", code)
	}
	inOrder(t, out, "排隊中", "仍在進行：排隊中", "ComfyUI 工作流失敗", `"error"`, "data: [DONE]")
}

func TestProgressOnCompletionsAndNotWithoutStream(t *testing.T) {
	a := newTestNode(t, true, 0, nil)
	a.makeComfy(time.Minute)
	a.d.progressEvery = 40 * time.Millisecond

	_, out := streamCall(a, "/v1/completions", `{"model":"comfyui10s","stream":true,"prompt":"a cat"}`)
	inOrder(t, out, `"text":"已收到請求`, "data:image/", "data: [DONE]")

	code, out := streamCall(a, "/v1/chat/completions", `{"model":"comfyui10s","messages":[{"role":"user","content":"a cat"}]}`)
	if code != http.StatusOK || strings.Contains(out, "已收到請求") || strings.Contains(out, "data: {") {
		t.Fatalf("a non-streaming reply must stay a single JSON document: %d %.200s", code, out)
	}
}
