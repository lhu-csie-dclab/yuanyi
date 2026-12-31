// Copyright 2026 LHU CSIE DCLAB (yuanyi) Authors.
// SPDX-License-Identifier: Apache-2.0
//
// 影片、語音、圖片端點的原樣轉發 (vLLM-Omni 的 --omni 模型使用)。
//
// 對話端點的 handleProxyRequest 會把請求改寫成 POST + JSON，而這些端點需要表單上傳、GET、
// DELETE 與二進位回應，所以走獨立的 ReverseProxy，不經過對話的派工流程。
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

// mediaTunnelTimeout 是節點代替其他節點執行影音請求的上限。必須大於引擎 /v1/videos/sync 自己
// 的 600 秒逾時，讓引擎先回報；對話請求沿用原本的 60 秒。
const mediaTunnelTimeout = 15 * time.Minute

// isMediaPath 判斷路徑是否屬於影片、語音、圖片端點。
func isMediaPath(path string) bool {
	return path == "/v1/videos" || strings.HasPrefix(path, "/v1/videos/") ||
		strings.HasPrefix(path, "/v1/audio/") || strings.HasPrefix(path, "/v1/images/")
}

// videoJobID 取出 /v1/videos/{id} 與 /v1/videos/{id}/content 的影片 ID，其他路徑回傳空字串。
func videoJobID(method, path string) string {
	if method != http.MethodGet && method != http.MethodHead && method != http.MethodDelete {
		return ""
	}
	rest, ok := strings.CutPrefix(path, "/v1/videos/")
	if !ok {
		return ""
	}
	id, _, _ := strings.Cut(rest, "/")
	return id
}

// registerMediaRoutes 在 mux 上註冊影音端點。transport 決定請求送往本機引擎或其他節點。
func registerMediaRoutes(mux *http.ServeMux, app *App, transport http.RoundTripper) {
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			host := fmt.Sprintf("127.0.0.1:%d", localEnginePort(app))
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = host
			pr.Out.Host = host
		},
		Transport:     transport,
		FlushInterval: -1, // 語音串流需要即時送出
		ModifyResponse: func(resp *http.Response) error {
			// 用 Set 而非 Add：引擎自己也會加 CORS 標頭，重複會被瀏覽器拒絕
			resp.Header.Set("Access-Control-Allow-Origin", "*")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() != nil {
				return // 客戶端已離線
			}
			app.TUI.AddLog("[WARN]", fmt.Sprintf("%s %s 轉發失敗: %v", r.Method, r.URL.Path, err))
			var me *mediaError
			if errors.As(err, &me) {
				writeJSONError(w, me.msg, me.code)
				return
			}
			writeJSONError(w, "Inference engine is not reachable on this node: "+err.Error(), http.StatusServiceUnavailable)
		},
	}
	handler := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "*")
			w.WriteHeader(http.StatusOK)
			return
		}
		proxy.ServeHTTP(w, r)
	}
	for _, pattern := range []string{"/v1/videos", "/v1/videos/", "/v1/audio/", "/v1/images/"} {
		mux.HandleFunc(pattern, handler)
	}
}

func localEnginePort(app *App) int {
	if p := app.Config.VLLM.Port; p > 0 {
		return p
	}
	return 8100
}

// localMediaTransport 送往本機引擎，並把 POST 計入本機統計。查詢進度與下載不算一次推論。
type localMediaTransport struct{ app *App }

func (t localMediaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := adjustVideoRequest(t.app, req); err != nil {
		return nil, &mediaError{http.StatusBadRequest, "Failed to read request body"}
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if req.Method == http.MethodPost {
		ok := err == nil && resp.StatusCode < 400
		t.app.TUI.UpdateStats(func(st *Stats) {
			st.requests++
			st.decode++
			if ok {
				st.successCount++
			} else {
				st.errorCount++
			}
		})
	}
	return resp, err
}

type mediaError struct {
	code int
	msg  string
}

func (e *mediaError) Error() string { return e.msg }

// maxVideoOwners 限制記住的影片數量。超過就清空，之後的查詢會改為逐一詢問節點，不會出錯。
const maxVideoOwners = 10000

// hubMediaTransport 由 Hub 把影音請求派給叢集中的節點。
//
// 影片任務與檔案只存在建立它的引擎裡，所以記住每個影片 ID 屬於哪個節點，查詢、下載、刪除都送回
// 同一台。Hub 重啟後記錄會消失，此時逐一詢問各節點，找到後再記住。
type hubMediaTransport struct {
	proxy *ProxyServer
	send  func(ctx context.Context, peerID string, req *http.Request, body []byte) (resp *http.Response, sent bool, err error)

	mu     sync.Mutex
	next   int
	owners map[string]string // 影片 ID -> PeerID
}

func newHubMediaTransport(p *ProxyServer) *hubMediaTransport {
	return &hubMediaTransport{proxy: p, send: p.sendMedia, owners: make(map[string]string)}
}

func (t *hubMediaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	path := req.URL.Path
	if (path == "/v1/videos" && req.Method != http.MethodPost) || strings.HasPrefix(path, "/v1/audio/voices") {
		// 清單與自訂聲音各節點不同，隨機問一台只會得到誤導的結果
		return nil, &mediaError{http.StatusNotImplemented,
			req.Method + " " + path + " is per-node state and is not available through the hub; call that node's own gateway"}
	}

	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, &mediaError{http.StatusBadRequest, "Failed to read request body"}
		}
	}

	id := videoJobID(req.Method, path)
	unreachable := false
	for _, peerID := range t.candidates(id) {
		resp, sent, err := t.send(req.Context(), peerID, req, body)
		if err != nil {
			if req.Context().Err() != nil {
				return nil, req.Context().Err()
			}
			if sent && id == "" {
				// 節點可能已經開始生成，換一台會重複耗用 GPU
				return nil, &mediaError{http.StatusBadGateway, "The node stopped responding while handling the request: " + err.Error()}
			}
			unreachable = true // 這台可能有這部影片，不能回報「找不到」
			continue
		}
		if cannotServe(resp, id) {
			resp.Body.Close()
			continue
		}
		t.learnOwner(req.Method, path, id, peerID, resp)
		if req.Method == http.MethodPost && resp.StatusCode < 400 {
			t.proxy.app.PeerCache.IncrementContribution(peerID, 1, 0)
		}
		return resp, nil
	}

	switch {
	case id == "":
		return nil, &mediaError{http.StatusServiceUnavailable, "No available node can serve " + path}
	case unreachable:
		return nil, &mediaError{http.StatusBadGateway, "The video was not found on the reachable nodes, and some nodes did not answer"}
	default:
		return nil, &mediaError{http.StatusNotFound, "Video not found"}
	}
}

// candidates 回傳要嘗試的節點。已知影片位置時只回傳那一台，否則從輪詢位置開始列出全部節點。
func (t *hubMediaTransport) candidates(videoID string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if owner, ok := t.owners[videoID]; ok && videoID != "" {
		return []string{owner}
	}

	t.proxy.mu.RLock()
	seen := make(map[string]bool)
	var ids []string
	for _, list := range [][]*Backend{t.proxy.prefillBackends, t.proxy.decodeBackends} {
		for _, b := range list {
			if pid := b.PeerID.String(); !seen[pid] {
				seen[pid] = true
				ids = append(ids, pid)
			}
		}
	}
	t.proxy.mu.RUnlock()
	if len(ids) == 0 {
		return nil
	}
	if videoID == "" {
		t.next++ // 只有生成請求推進輪詢，查詢進度不影響分配
	}
	start := t.next % len(ids)
	return append(ids[start:len(ids):len(ids)], ids[:start]...)
}

// learnOwner 記住影片屬於哪個節點；刪除成功後移除記錄。
func (t *hubMediaTransport) learnOwner(method, path, id, peerID string, resp *http.Response) {
	if method == http.MethodPost && path == "/v1/videos" && resp.StatusCode < 300 {
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(data), errReader{err}))
		var job struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(data, &job) == nil {
			id = job.ID
		}
	}
	if id == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if method == http.MethodDelete && resp.StatusCode < 300 {
		delete(t.owners, id)
		return
	}
	if len(t.owners) >= maxVideoOwners {
		clear(t.owners)
	}
	t.owners[id] = peerID
}

// errReader 在緩衝內容讀完後回報原本的讀取錯誤，避免把截斷的回應當成完整回應。
type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) {
	if e.err != nil {
		return 0, e.err
	}
	return 0, io.EOF
}

// cannotServe 判斷節點是否根本無法處理這個請求 (沒有此端點、模型不支援、引擎未啟動)，可以安全
// 換下一台。生成途中的失敗不算，因為重試會再跑一次昂貴的生成。
func cannotServe(resp *http.Response, videoID string) bool {
	if resp.StatusCode < 400 {
		return false
	}
	br := bufio.NewReader(resp.Body)
	head, _ := br.Peek(4096)
	resp.Body = struct {
		io.Reader
		io.Closer
	}{br, resp.Body}

	// 對方通道連不上自己的引擎。要先判斷，因為這個錯誤訊息的網址也帶有影片 ID
	if resp.StatusCode == http.StatusBadGateway && bytes.Contains(head, []byte("refused")) {
		return true
	}
	// 影片確實在這台，只是生成失敗 (內容帶有影片 ID) 或還沒完成，必須照實回給客戶端
	if videoID != "" && (bytes.Contains(head, []byte(videoID)) || bytes.Contains(head, []byte("in-progress"))) {
		return false
	}
	switch resp.StatusCode {
	case http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed,
		http.StatusNotImplemented, http.StatusServiceUnavailable:
		return true
	case http.StatusBadRequest:
		return bytes.Contains(head, []byte("does not support"))
	}
	return false
}

// lacksChatAPI 判斷引擎是否因為只跑影片等模型而沒有對話端點。模型名稱錯誤 (does not exist) 與
// 一般的 400 是請求本身的問題，不算在內。只預讀內容，不影響後續轉發。
func lacksChatAPI(path string, resp *http.Response) bool {
	if !strings.Contains(path, "/completions") ||
		(resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusBadRequest) {
		return false
	}
	br := bufio.NewReader(resp.Body)
	head, _ := br.Peek(4096)
	resp.Body = struct {
		io.Reader
		io.Closer
	}{br, resp.Body}
	if resp.StatusCode == http.StatusBadRequest {
		return bytes.Contains(head, []byte("does not support Chat Completions API"))
	}
	return !bytes.Contains(head, []byte("does not exist"))
}

// noChatResponse 告訴派工的節點「換一台」。其他節點的派工不會先檢查模型種類，而且可能是舊版本：
// 閘道只有遇到 5xx 才換節點，Hub 與 P/D 派工則不看狀態碼，只看內容有沒有 error 欄位，兩者都要給。
func noChatResponse() *http.Response {
	body := `{"error":{"message":"This node does not serve chat models","type":"service_unavailable","code":503}}`
	return &http.Response{
		StatusCode:    http.StatusServiceUnavailable,
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Content-Type": {"application/json"}},
		ContentLength: int64(len(body)),
		Body:          io.NopCloser(strings.NewReader(body)),
	}
}

// sendMedia 透過 libp2p 通道把請求原樣送到指定節點的引擎；目標是自己時直接送本機。
// sent 表示請求是否可能已送達對方。
func (p *ProxyServer) sendMedia(ctx context.Context, peerID string, req *http.Request, body []byte) (resp *http.Response, sent bool, err error) {
	out := req.Clone(ctx)
	out.Body = io.NopCloser(bytes.NewReader(body))
	out.ContentLength = int64(len(body))
	out.TransferEncoding = nil
	if len(body) == 0 {
		out.Body = http.NoBody
	}

	pid, err := peer.Decode(peerID)
	if err != nil {
		return nil, false, err
	}
	if pid == p.host.ID() {
		resp, err = localMediaTransport{p.app}.RoundTrip(out)
		return resp, err == nil || !strings.Contains(err.Error(), "refused"), err
	}

	port := 8100
	if info, ok := p.app.TUI.GetPeers()[peerID]; ok && info.VLLMPort > 0 {
		port = info.VLLMPort
	}
	out.URL.Host = fmt.Sprintf("127.0.0.1:%d", port)
	out.Host = out.URL.Host

	stream, err := p.host.NewStream(ctx, pid, ProxyProtocolID)
	if err != nil {
		return nil, false, err
	}
	stop := context.AfterFunc(ctx, func() { stream.Reset() }) // 客戶端離線時中斷等待
	fail := func(err error) (*http.Response, bool, error) {
		stop()
		stream.Reset()
		return nil, true, err
	}
	if err := binary.Write(stream, binary.BigEndian, uint16(port)); err != nil {
		return fail(err)
	}
	// 邊寫邊等回應：對方若不讀完上傳內容就先回覆 (例如沒有這個端點的 404)，剩下的寫入會因為流量
	// 控制永遠卡住。寫入失敗時讀取回應也會失敗，所以這裡不需要另外處理錯誤。
	go out.Write(stream)
	resp, err = http.ReadResponse(bufio.NewReader(stream), out)
	if err != nil {
		return fail(err)
	}
	resp.Body = &tunnelBody{resp.Body, stream, stop}
	return resp, true, nil
}

// tunnelBody 在回應讀完或放棄時一併結束 libp2p 串流。
type tunnelBody struct {
	io.ReadCloser
	stream network.Stream
	stop   func() bool
}

func (b *tunnelBody) Close() error {
	b.stop()
	return b.stream.Reset() // Close 不會喚醒還卡在上傳的 goroutine
}
