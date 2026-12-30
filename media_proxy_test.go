// Copyright 2026 LHU CSIE DCLAB (yuanyi) Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/peerstore"
)

// fakeVideo is larger than any proxy buffer and is not valid UTF-8 or JSON.
var fakeVideo = bytes.Repeat([]byte{0x00, 0xff, 'm', 'p', '4'}, 200_000)

// fakeEngine mimics vLLM-Omni's per-process video store.
type fakeEngine struct {
	*httptest.Server
	mu      sync.Mutex
	jobs    map[string]string // id -> prompt
	creates int
}

func newFakeEngine(t *testing.T, name string) *fakeEngine {
	e := &fakeEngine{jobs: map[string]string{}}
	mux := http.NewServeMux()
	notFound := func(w http.ResponseWriter, detail string) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprintf(w, `{"detail":%q}`, detail)
	}
	mux.HandleFunc("POST /v1/videos", func(w http.ResponseWriter, r *http.Request) {
		file, _, err := r.FormFile("input_reference")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		data, _ := io.ReadAll(file)
		if !bytes.Equal(data, fakeVideo) {
			http.Error(w, "upload corrupted", http.StatusBadRequest)
			return
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		e.creates++
		id := fmt.Sprintf("video_%s_%d", name, e.creates)
		e.jobs[id] = r.FormValue("prompt")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		json.NewEncoder(w).Encode(map[string]string{"id": id, "auth": r.Header.Get("Authorization")})
	})
	mux.HandleFunc("/v1/videos/{id}/{rest...}", func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		prompt, ok := e.jobs[r.PathValue("id")]
		e.mu.Unlock()
		switch {
		case !ok:
			notFound(w, "Video not found")
		case prompt == "slow":
			notFound(w, "Generation is still in-progress")
		default:
			w.Header().Set("Content-Type", "video/mp4")
			w.Write(fakeVideo)
		}
	})
	mux.HandleFunc("/v1/videos/{id}", func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		id := r.PathValue("id")
		prompt, ok := e.jobs[id]
		if !ok {
			notFound(w, "Video not found")
			return
		}
		if r.Method == http.MethodDelete {
			delete(e.jobs, id)
		}
		if prompt == "fail" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		fmt.Fprintf(w, `{"id":%q,"method":%q}`, id, r.Method)
	})
	e.Server = httptest.NewServer(mux)
	t.Cleanup(e.Close)
	return e
}

func testApp(t *testing.T, engineURL string) *App {
	u, _ := url.Parse(engineURL)
	port, _ := strconv.Atoi(u.Port())
	app := &App{Config: &ClientConfig{}, PeerCache: NewPeerCache()}
	app.Config.VLLM.Port = port
	app.TUI = NewTUI(app)
	return app
}

func call(t *testing.T, method, url, contentType string, body io.Reader) (int, http.Header, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, url, body)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer k")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, data
}

func createVideo(t *testing.T, base, prompt string) string {
	t.Helper()
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	form.WriteField("prompt", prompt)
	part, _ := form.CreateFormFile("input_reference", "ref.mp4")
	part.Write(fakeVideo)
	form.Close()
	code, hdr, data := call(t, "POST", base+"/v1/videos", form.FormDataContentType(), &buf)
	if code != 200 {
		t.Fatalf("create: %d %s", code, data)
	}
	if got := hdr.Values("Access-Control-Allow-Origin"); len(got) != 1 {
		t.Errorf("CORS header must appear once, got %v", got)
	}
	var job struct{ ID, Auth string }
	if err := json.Unmarshal(data, &job); err != nil || job.ID == "" || job.Auth != "Bearer k" {
		t.Fatalf("create: bad response %s", data)
	}
	return job.ID
}

func checkVideoFlow(t *testing.T, base string) {
	t.Helper()
	id := createVideo(t, base, "ok")
	if code, _, data := call(t, "GET", base+"/v1/videos/"+id, "", nil); code != 200 || !strings.Contains(string(data), id) {
		t.Errorf("status of %s: %d %s", id, code, data)
	}
	code, hdr, data := call(t, "GET", base+"/v1/videos/"+id+"/content", "", nil)
	if code != 200 || hdr.Get("Content-Type") != "video/mp4" || !bytes.Equal(data, fakeVideo) {
		t.Errorf("download of %s: %d %s, %d bytes", id, code, hdr.Get("Content-Type"), len(data))
	}
	if code, _, _ := call(t, "DELETE", base+"/v1/videos/"+id, "", nil); code != 200 {
		t.Errorf("delete: %d", code)
	}
	if code, _, _ := call(t, "GET", base+"/v1/videos/"+id, "", nil); code != 404 {
		t.Errorf("status after delete: %d, want 404", code)
	}
}

func TestLocalMediaProxy(t *testing.T) {
	t.Chdir(t.TempDir())
	engine := newFakeEngine(t, "local")
	app := testApp(t, engine.URL)
	mux := http.NewServeMux()
	registerMediaRoutes(mux, app, localMediaTransport{app})
	gw := httptest.NewServer(mux)
	defer gw.Close()

	before := app.TUI.stats.requests
	checkVideoFlow(t, gw.URL)
	if got := app.TUI.stats.requests - before; got != 1 {
		t.Errorf("only the create call counts as a request, got %v", got)
	}
	if code, _, _ := call(t, "OPTIONS", gw.URL+"/v1/videos", "", nil); code != 200 {
		t.Errorf("preflight: %d", code)
	}
	engine.Close()
	if code, _, _ := call(t, "GET", gw.URL+"/v1/videos/x", "", nil); code != 503 {
		t.Errorf("engine down: %d, want 503", code)
	}
}

// TestHubMediaProxy runs the real libp2p tunnel against peers of which one is a text-only
// engine, one is down, and two can generate video.
func TestHubMediaProxy(t *testing.T) {
	t.Chdir(t.TempDir())
	text := httptest.NewServer(http.NotFoundHandler())
	defer text.Close()
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	a, b := newFakeEngine(t, "a"), newFakeEngine(t, "b")

	hubHost, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatal(err)
	}
	defer hubHost.Close()
	hub := testApp(t, b.URL) // the hub itself also serves video, without a tunnel
	hub.ServerProxy = NewProxyServer(hub)
	hub.ServerProxy.host = hubHost
	backends := []*Backend{{PeerID: hubHost.ID()}}

	for _, engineURL := range []string{text.URL, down.URL, a.URL} {
		h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		app := testApp(t, engineURL)
		(&NetworkNode{app: app, host: h}).setupStreams()
		hubHost.Peerstore().AddAddrs(h.ID(), h.Addrs(), peerstore.PermanentAddrTTL)
		hub.TUI.RecordPeerInfo(GPUInfo{NodeID: h.ID().String(), VLLMPort: app.Config.VLLM.Port, Timestamp: time.Now().Unix()})
		backends = append(backends, &Backend{PeerID: h.ID()})
	}
	hub.ServerProxy.prefillBackends = backends
	hub.ServerProxy.decodeBackends = backends

	transport := newHubMediaTransport(hub.ServerProxy)
	mux := http.NewServeMux()
	registerMediaRoutes(mux, hub, transport)
	gw := httptest.NewServer(mux)
	defer gw.Close()

	for range 8 {
		checkVideoFlow(t, gw.URL)
	}
	if a.creates == 0 || b.creates == 0 || a.creates+b.creates != 8 {
		t.Errorf("jobs per node: a=%d b=%d, want 8 in total on both nodes", a.creates, b.creates)
	}

	// A restarted hub has forgotten the owners and must find each video again.
	for range 4 {
		slow, failed := createVideo(t, gw.URL, "slow"), createVideo(t, gw.URL, "fail")
		for range 2 {
			clear(transport.owners)
			if code, _, data := call(t, "GET", gw.URL+"/v1/videos/"+slow+"/content", "", nil); code != 404 || !strings.Contains(string(data), "in-progress") {
				t.Errorf("unfinished video: %d %s", code, data)
			}
			if code, _, data := call(t, "GET", gw.URL+"/v1/videos/"+failed, "", nil); code != 503 || !strings.Contains(string(data), failed) {
				t.Errorf("failed video: %d %s", code, data)
			}
		}
	}

	if code, _, _ := call(t, "GET", gw.URL+"/v1/videos", "", nil); code != 501 {
		t.Errorf("list: %d, want 501", code)
	}
	if code, _, _ := call(t, "POST", gw.URL+"/v1/images/generations", "application/json", strings.NewReader("{}")); code != 503 {
		t.Errorf("no capable node: %d, want 503", code)
	}
}

func TestLacksChatAPI(t *testing.T) {
	for _, c := range []struct {
		path   string
		status int
		body   string
		want   bool
	}{
		{"/v1/chat/completions", 404, `{"error":{"message":"The model does not support Chat Completions API"}}`, true},
		{"/v1/chat/completions", 400, `{"error":{"message":"The model does not support Chat Completions API"}}`, true},
		{"/v1/completions", 404, `{"detail":"Not Found"}`, true},
		{"/v1/chat/completions", 404, "{\"error\":{\"message\":\"The model `x` does not exist.\"}}", false},
		{"/v1/chat/completions", 400, `{"error":{"message":"max_tokens is too large"}}`, false},
		{"/v1/chat/completions", 200, `{"choices":[]}`, false},
		{"/v1/videos/abc", 404, `{"detail":"Video not found"}`, false},
	} {
		resp := &http.Response{StatusCode: c.status, Body: io.NopCloser(strings.NewReader(c.body))}
		if got := lacksChatAPI(c.path, resp); got != c.want {
			t.Errorf("%s %d %s: got %v", c.path, c.status, c.body, got)
		}
		if data, _ := io.ReadAll(resp.Body); string(data) != c.body {
			t.Errorf("body changed: %q", data)
		}
	}
}

// TestChatSkipsVideoOnlyNode sends chat over the real tunnel to a swarm where one peer, and the
// dispatching node itself, only serve video.
func TestChatSkipsVideoOnlyNode(t *testing.T) {
	t.Chdir(t.TempDir())
	const chat = `{"choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`
	reject := func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"detail":"Not Found"}`, http.StatusNotFound)
	}
	video := httptest.NewServer(http.HandlerFunc(reject))
	defer video.Close()
	text := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, chat)
	}))
	defer text.Close()

	h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	app := testApp(t, video.URL) // the dispatching node is itself video-only

	var videoApp *App
	for _, engineURL := range []string{video.URL, text.URL} {
		peerHost, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
		if err != nil {
			t.Fatal(err)
		}
		defer peerHost.Close()
		peerApp := testApp(t, engineURL)
		if engineURL == video.URL {
			videoApp = peerApp
		}
		(&NetworkNode{app: peerApp, host: peerHost}).setupStreams()
		h.Peerstore().AddAddrs(peerHost.ID(), peerHost.Addrs(), peerstore.PermanentAddrTTL)
		app.TUI.RecordPeerInfo(GPUInfo{NodeID: peerHost.ID().String(), VLLMPort: peerApp.Config.VLLM.Port, Timestamp: time.Now().Unix()})
	}
	before := videoApp.TUI.stats.requests

	local := &LocalDispatcher{app: app, host: h, topology: ClusterTopologyResponse{IsPDTogether: true}}
	local.vllmReady.Store(true)
	for range 4 {
		w := httptest.NewRecorder()
		local.handleProxyRequest(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m"}`)))
		if w.Code != 200 || w.Body.String() != chat {
			t.Errorf("gateway: %d %s", w.Code, w.Body)
		}
	}
	// The hub and P/D dispatchers ignore the status and retry on an "error" field instead.
	var usage tokenUsage
	if err := json.NewDecoder(noChatResponse().Body).Decode(&usage); err != nil || usage.Error == nil {
		t.Errorf("the hub would not try another node: %v", err)
	}
	if got := videoApp.TUI.stats.requests; got != before {
		t.Errorf("rejected chat requests must not be counted, got %v", got-before)
	}
}
