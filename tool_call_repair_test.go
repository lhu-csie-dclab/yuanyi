// Copyright 2026 LHU CSIE DCLAB (yuanyi) Authors.
// SPDX-License-Identifier: Apache-2.0
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/peerstore"
)

const catCall = "<tool_call>\n{\"name\": \"generate_video\", \"arguments\": {\"prompt\": \"貓在跳 🐈\"}}\n</tool_call>"

// oldPeerEngine mimics a peer started with the qwen3_coder parser: it swallows Hermes calls when
// streaming and leaves them in the content otherwise. The output is sent three bytes at a time, so
// tags and Chinese characters are split between tokens.
func oldPeerEngine(output string, seen *map[string]interface{}) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		req := map[string]interface{}{}
		json.NewDecoder(r.Body).Decode(&req)
		*seen = req
		if req["stream"] != true {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{"id": "c", "choices": []interface{}{map[string]interface{}{
				"index": 0, "message": map[string]interface{}{"role": "assistant", "content": output, "tool_calls": []interface{}{}}, "finish_reason": "stop",
			}}})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		event := func(delta map[string]interface{}, token string, finish interface{}) {
			choice := map[string]interface{}{"index": 0, "delta": delta, "finish_reason": finish}
			if req["return_token_ids"] == true {
				choice["token_ids"] = []int{1}
			} else if len(delta) == 0 && finish == nil {
				return
			}
			if req["logprobs"] == true && token != "" {
				raw := []int{}
				for _, b := range []byte(token) {
					raw = append(raw, int(b))
				}
				choice["logprobs"] = map[string]interface{}{"content": []interface{}{map[string]interface{}{"token": "\ufffd", "bytes": raw}}}
			}
			data, _ := json.Marshal(map[string]interface{}{"id": "c", "choices": []interface{}{choice}})
			fmt.Fprintf(w, "data: %s\n\n", data)
			w.(http.Flusher).Flush()
		}
		visible := output
		if i := strings.Index(output, "<tool_call>"); i >= 0 {
			visible = output[:i]
		}
		event(map[string]interface{}{"role": "assistant", "content": ""}, "", nil)
		pending := ""
		for i := 0; i < len(output); i += 3 {
			end := min(i+3, len(output))
			delta := map[string]interface{}{}
			if i < len(visible) {
				pending += visible[i:min(end, len(visible))]
				if utf8.ValidString(pending) { // like the engine, hold back half characters
					delta["content"], pending = pending, ""
				}
			}
			event(delta, output[i:end], nil)
		}
		event(map[string]interface{}{}, "<|im_end|>", "stop")
		fmt.Fprint(w, "data: {\"id\":\"c\",\"choices\":[],\"usage\":{\"prompt_tokens\":154}}\n\ndata: [DONE]\n\n")
	}
}

type toolReply struct {
	content, finish string
	calls           []map[string]interface{}
}

func readToolReply(t *testing.T, body string, stream bool) (out toolReply) {
	t.Helper()
	if stream && !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Errorf("stream does not end with [DONE]: %q", body)
	}
	for _, leaked := range []string{"token_ids", `"token"`} {
		if strings.Contains(body, leaked) {
			t.Errorf("%s leaked to the client", leaked)
		}
	}
	events := []string{body}
	key := "message"
	if stream {
		events, key = strings.Split(body, "\n\n"), "delta"
	}
	for _, e := range events {
		obj, ok := decodeObject([]byte(strings.TrimPrefix(e, "data: ")))
		if !ok {
			continue
		}
		choice, msg := firstChoice(obj, key)
		s, _ := msg["content"].(string)
		out.content += s
		calls, _ := msg["tool_calls"].([]interface{})
		for _, c := range calls {
			out.calls = append(out.calls, c.(map[string]interface{}))
		}
		if f, ok := choice["finish_reason"].(string); ok {
			out.finish = f
		}
	}
	return out
}

// The whole path a chat takes: gateway, libp2p tunnel, a peer whose engine loses the call.
func TestGatewayRestoresToolCallsLostByPeer(t *testing.T) {
	t.Chdir(t.TempDir())
	const think = "<think>\n\n</think>\n\n"
	tests := []struct {
		name, output, content, finish string
		calls                         int
	}{
		{"one call", think + catCall, think, "tool_calls", 1},
		{"two calls", think + catCall + "\n" + catCall, think, "tool_calls", 2},
		{"unclosed call", think + strings.TrimSuffix(catCall, "\n</tool_call>"), think, "tool_calls", 1},
		{"plain answer", think + "你好", think + "你好", "stop", 0},
		{"broken JSON stays visible", think + "<tool_call>\n{oops\n</tool_call>", think + "<tool_call>\n{oops\n</tool_call>", "stop", 0},
	}
	for _, tt := range tests {
		for _, stream := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/stream=%v", tt.name, stream), func(t *testing.T) {
				var seen map[string]interface{}
				w := chatViaPeer(t, oldPeerEngine(tt.output, &seen), fmt.Sprintf(`{"model":"m","stream":%v,"tools":[{"type":"function"}]}`, stream))
				got := readToolReply(t, w.Body.String(), stream)
				if got.content != tt.content || got.finish != tt.finish || len(got.calls) != tt.calls {
					t.Fatalf("got %+v", got)
				}
				for i, c := range got.calls {
					fn := c["function"].(map[string]interface{})
					if fn["name"] != "generate_video" || fn["arguments"] != `{"prompt": "貓在跳 🐈"}` || c["id"] == "" || c["type"] != "function" {
						t.Errorf("call %d: %v", i, c)
					}
					if _, has := c["index"]; has != stream {
						t.Errorf("index present: %v, stream: %v", has, stream)
					}
				}
			})
		}
	}
}

// Anything that is not an automatic tool request reaches the peer, and comes back, byte for byte.
func TestGatewayLeavesOtherChatsAlone(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, extra := range []string{
		``, `,"tools":[]`, `,"tools":[{}],"tool_choice":"none"`, `,"tools":[{}],"tool_choice":"required"`,
		`,"tools":[{}],"logprobs":true`, `,"tools":[{}],"n":2`,
	} {
		const reply = "data: {\"choices\": [ {\"delta\":{\"content\":\"a<b\"},\"logprobs\":{} } ]}\n\ndata: [DONE]\n\n"
		var got string
		w := chatViaPeer(t, func(w http.ResponseWriter, r *http.Request) {
			data, _ := io.ReadAll(r.Body)
			got = string(data)
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, reply)
		}, `{"model":"m","stream":true`+extra+`}`)
		if w.Body.String() != reply || strings.Contains(got, "return_token_ids") {
			t.Errorf("%s: sent %s, got %q", extra, got, w.Body)
		}
	}
}

// A peer with the right parser: its calls pass through once, and are not added again.
func TestRepairKeepsParsedCalls(t *testing.T) {
	in := `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"x","function":{"name":"f","arguments":"{}"}}]},"logprobs":{"content":[{"token":"<tool_call>{\"name\":\"f\"}</tool_call>","bytes":null}]},"finish_reason":null}]}` +
		"\n\n" + `data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"
	var out strings.Builder
	repairToolStream(strings.NewReader(in), func(b []byte) { out.Write(b) })
	if got := readToolReply(t, out.String(), true); len(got.calls) != 1 || got.calls[0]["id"] != "x" || got.finish != "tool_calls" {
		t.Errorf("got %+v", got)
	}
	// Tags the model only thinks about are not calls.
	if _, _, found := parseHermesCalls("<think>maybe " + catCall); found {
		t.Error("found a call inside <think>")
	}
}

func chatViaPeer(t *testing.T, engine http.HandlerFunc, body string) *httptest.ResponseRecorder {
	t.Helper()
	srv := httptest.NewServer(engine)
	defer srv.Close()
	h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	peerHost, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatal(err)
	}
	defer peerHost.Close()
	peerApp := testApp(t, srv.URL)
	(&NetworkNode{app: peerApp, host: peerHost}).setupStreams()
	h.Peerstore().AddAddrs(peerHost.ID(), peerHost.Addrs(), peerstore.PermanentAddrTTL)
	app := testApp(t, srv.URL)
	app.TUI.RecordPeerInfo(GPUInfo{NodeID: peerHost.ID().String(), VLLMPort: peerApp.Config.VLLM.Port, Timestamp: time.Now().Unix()})

	d := &LocalDispatcher{app: app, host: h, topology: ClusterTopologyResponse{IsPDTogether: true}} // local engine not ready
	w := httptest.NewRecorder()
	d.handleProxyRequest(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	return w
}
