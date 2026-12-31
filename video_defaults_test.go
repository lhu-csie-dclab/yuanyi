// Copyright 2026 LHU CSIE DCLAB (yuanyi) Authors.
// SPDX-License-Identifier: Apache-2.0
package main

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/peerstore"
)

func TestVideoOverrides(t *testing.T) {
	for _, tt := range []struct{ form, want string }{
		// What Open WebUI sends: prompt, plus seconds and size when the chat model fills them in.
		{"", "fps=16&num_frames=81&seconds=5"},
		{"seconds=5&size=1080p", "size=832x480&fps=16"},
		{"seconds=3&size=1280x720", "size=832x480&fps=16"},
		{"seconds=10", "fps=16&num_frames=81&seconds=5"},
		// The connection's additional parameters come after them, and the last one counts.
		{"seconds=5&size=1080p&size=832x480&num_frames=81&fps=16", ""},
		{"size=832x480&size=auto&num_frames=81&fps=16", "size=832x480"},
		// Usable values stay.
		{"size=832x480&num_frames=81&fps=16&guidance_scale=1.0", ""},
		{"size=480x832&seconds=4&fps=20", ""},
		{"width=640&height=480&num_frames=1&fps=24", ""},
		{"num_frames=121&fps=24", ""},
		// Unusable ones do not.
		{"width=1920&height=1080&num_frames=81&fps=16", "size=832x480"},
		{"width=1280&num_frames=81&fps=16", "size=832x480"},
		{"size=0x480&num_frames=81&fps=16", "size=832x480"},
		{"size=99999999999999999999x1&num_frames=81&fps=16", "size=832x480"},
		{"seconds=5s&num_frames=33&fps=16", "seconds=2"},
		{"seconds=3&num_frames=0&fps=16", "num_frames=48"},
		{"seconds=5&fps=nan", "fps=16"},
		{"seconds=5&fps=24", "num_frames=81&seconds=3"},
	} {
		form, _ := url.ParseQuery(tt.form)
		var got []string
		for _, f := range videoOverrides(func(name string) string { return last(form[name]) }) {
			got = append(got, f[0]+"="+f[1])
		}
		if s := strings.Join(got, "&"); s != tt.want {
			t.Errorf("%q: got %q, want %q", tt.form, s, tt.want)
		}
	}
}

// Requests go through the gateway, and through the tunnel a hub uses, to an engine that reads the
// last value of a repeated field, as vLLM-Omni does.
func TestVideoRequestsAreAdjustedForFastWanOnly(t *testing.T) {
	t.Chdir(t.TempDir())
	var raw []byte
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ = io.ReadAll(r.Body)
		if r.ContentLength != int64(len(raw)) {
			t.Errorf("Content-Length %d, got %d bytes", r.ContentLength, len(raw))
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		r.ParseMultipartForm(1 << 20)
		if r.MultipartForm != nil {
			file, _, err := r.FormFile("input_reference")
			if err != nil {
				t.Error(err)
				return
			}
			if data, _ := io.ReadAll(file); !bytes.Equal(data, fakeVideo) {
				t.Error("upload corrupted")
			}
		}
		for _, name := range []string{"prompt", "size", "num_frames", "fps", "seconds"} {
			io.WriteString(w, last(r.PostForm[name])+" ")
		}
	}))
	defer engine.Close()
	app := testApp(t, engine.URL)
	app.Config.Paths.ModelPath = t.TempDir()

	mux := http.NewServeMux()
	registerMediaRoutes(mux, app, localMediaTransport{app})
	gw := httptest.NewServer(mux)
	defer gw.Close()

	hubHost, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatal(err)
	}
	defer hubHost.Close()
	nodeHost, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatal(err)
	}
	defer nodeHost.Close()
	(&NetworkNode{app: app, host: nodeHost}).setupStreams()
	hubHost.Peerstore().AddAddrs(nodeHost.ID(), nodeHost.Addrs(), peerstore.PermanentAddrTTL)
	hub := testApp(t, "http://127.0.0.1:1")
	hub.TUI.RecordPeerInfo(GPUInfo{NodeID: nodeHost.ID().String(), VLLMPort: app.Config.VLLM.Port, Timestamp: time.Now().Unix()})
	hubProxy := &ProxyServer{app: hub, host: hubHost}

	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	form.WriteField("prompt", "貓")
	form.WriteField("seconds", "5")
	form.WriteField("size", "1080p")
	part, _ := form.CreateFormFile("input_reference", "ref.mp4")
	part.Write(fakeVideo)
	form.Close()
	const encoded = "application/x-www-form-urlencoded"

	check := func(path, contentType string, body []byte, want string) {
		t.Helper()
		if _, _, got := call(t, "POST", gw.URL+path, contentType, bytes.NewReader(body)); string(got) != want {
			t.Errorf("gateway %s: got %q, want %q", path, got, want)
		}
		req, _ := http.NewRequest("POST", "http://x"+path, nil)
		req.Header.Set("Content-Type", contentType)
		resp, _, err := hubProxy.sendMedia(t.Context(), nodeHost.ID().String(), req, body)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if got, _ := io.ReadAll(resp.Body); string(got) != want {
			t.Errorf("tunnel %s: got %q, want %q", path, got, want)
		}
	}

	check("/v1/videos", form.FormDataContentType(), buf.Bytes(), "貓 1080p   5 ")
	if !bytes.Equal(raw, buf.Bytes()) {
		t.Error("another model's request was changed")
	}

	marker := filepath.Join(app.Config.Paths.ModelPath, "text_encoder", "umt5_quant.safetensors")
	os.MkdirAll(filepath.Dir(marker), 0o755)
	os.WriteFile(marker, nil, 0o644)
	check("/v1/videos", form.FormDataContentType(), buf.Bytes(), "貓 832x480  16 5 ")
	check("/v1/videos/sync", encoded, []byte("prompt=cat"), "cat  81 16 5 ")
	check("/v1/videos/depth", encoded, []byte("size=1080p"), " 1080p    ")
}
