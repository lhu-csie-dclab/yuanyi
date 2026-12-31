// Copyright 2026 LHU CSIE DCLAB (yuanyi) Authors.
// SPDX-License-Identifier: Apache-2.0
//
// 還原遠端節點遺失的工具呼叫。
//
// 2026-11-25 之前的版本以 qwen3_coder 解析器啟動引擎，但 Qwen3 輸出的是 hermes 格式
// (<tool_call>{"name":...}</tool_call>)。這些節點在串流模式會把整段工具呼叫吃掉，客戶端只看到
// 空白回覆；非串流模式則把原文留在 content。Swarm 無法強制每台都更新，所以由收到請求的閘道還原。
//
// 已正確解析的回應不會被改動。
package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"regexp"
	"strings"
)

// wantsToolRepair 判斷請求是否可能產生需要還原的工具呼叫。tool_choice 指定函式或 required 時
// 引擎走另一條路徑，不受影響；客戶端自己要求 logprobs 時不介入，以免改掉它要的內容。
func wantsToolRepair(req map[string]interface{}) bool {
	tools, _ := req["tools"].([]interface{})
	if len(tools) == 0 || req["return_token_ids"] == true || req["logprobs"] == true {
		return false
	}
	if choice := req["tool_choice"]; choice != nil && choice != "auto" {
		return false
	}
	n, ok := req["n"].(float64)
	return !ok || n == 1
}

// toolRepairRequest 回傳送給遠端節點的請求。串流時加上 logprobs 與 return_token_ids：前者帶有每個
// token 的原文，後者讓引擎不會略過被解析器吃掉的片段。兩者都會在回給客戶端前移除。
func toolRepairRequest(req map[string]interface{}) []byte {
	if req["stream"] == true {
		req = cloneRequest(req)
		req["logprobs"] = true
		req["return_token_ids"] = true
	}
	data, _ := json.Marshal(req)
	return data
}

var hermesCallPattern = regexp.MustCompile(`(?s)<tool_call>\s*(.*?)\s*(?:</tool_call>|$)`)

// parseHermesCalls 從模型原文取出工具呼叫。found 表示思考內容之外有 <tool_call>；任何一段不是合法
// 的呼叫時 calls 為 nil。
func parseHermesCalls(text string) (calls []interface{}, before string, found bool) {
	start := 0
	if i := strings.LastIndex(text, "</think>"); i >= 0 {
		start = i + len("</think>")
	} else if strings.Contains(text, "<think>") {
		return nil, "", false // 還在思考，裡面提到的標籤不是呼叫
	}
	at := strings.Index(text[start:], "<tool_call>")
	if at < 0 {
		return nil, "", false
	}
	before = text[:start+at]
	for i, m := range hermesCallPattern.FindAllStringSubmatch(text[start+at:], -1) {
		var call struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal([]byte(m[1]), &call) != nil || call.Name == "" {
			return nil, before, true
		}
		args := string(call.Arguments)
		if args == "" || args == "null" {
			args = "{}"
		}
		var quoted string
		if json.Unmarshal(call.Arguments, &quoted) == nil && quoted != "" {
			args = quoted // 有些模型會把參數再包成一層字串
		}
		id := make([]byte, 8)
		rand.Read(id)
		calls = append(calls, map[string]interface{}{
			"index": i, "id": "chatcmpl-tool-" + hex.EncodeToString(id), "type": "function",
			"function": map[string]interface{}{"name": call.Name, "arguments": args},
		})
	}
	return calls, before, true
}

func decodeObject(data []byte) (map[string]interface{}, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber() // 保留數字原樣
	var obj map[string]interface{}
	return obj, dec.Decode(&obj) == nil && obj != nil
}

func encodeObject(obj map[string]interface{}) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.Encode(obj)
	return bytes.TrimRight(buf.Bytes(), "\n")
}

// firstChoice 回傳 choices[0] 與其中的 message 或 delta。
func firstChoice(obj map[string]interface{}, key string) (choice, body map[string]interface{}) {
	choices, _ := obj["choices"].([]interface{})
	if len(choices) == 0 {
		return nil, nil
	}
	choice, _ = choices[0].(map[string]interface{})
	body, _ = choice[key].(map[string]interface{})
	return choice, body
}

// repairToolResponse 處理非串流回應；不需要還原時原樣回傳。
func repairToolResponse(data []byte) []byte {
	obj, ok := decodeObject(data)
	if !ok {
		return data
	}
	choice, msg := firstChoice(obj, "message")
	content, _ := msg["content"].(string)
	if existing, _ := msg["tool_calls"].([]interface{}); len(existing) > 0 || choice["finish_reason"] != "stop" {
		return data
	}
	calls, before, _ := parseHermesCalls(content)
	if len(calls) == 0 {
		return data
	}
	for _, c := range calls {
		delete(c.(map[string]interface{}), "index") // 只有串流格式才有
	}
	msg["content"] = before
	msg["tool_calls"] = calls
	choice["finish_reason"] = "tool_calls"
	return encodeObject(obj)
}

// repairToolStream 逐一轉送 SSE 事件。文字照常即時送出，只有在引擎結束時一個工具呼叫都沒送、但原文
// 裡確實有的情況下，才在結束事件之前補上。
func repairToolStream(r io.Reader, emit func([]byte)) error {
	var raw, sent strings.Builder // 模型原文，以及已送給客戶端的文字
	engineParsed := false
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes('\n')
		line = bytes.TrimRight(line, "\r\n")
		if len(line) > 0 {
			payload, isData := bytes.CutPrefix(line, []byte("data:"))
			obj, isJSON := map[string]interface{}(nil), false
			if isData {
				obj, isJSON = decodeObject(payload)
			}
			if !isJSON {
				emit(append(line, "\n\n"...)) // [DONE]、註解等
			} else {
				for _, event := range repairToolEvent(obj, &raw, &sent, &engineParsed) {
					emit(append(append([]byte("data: "), encodeObject(event)...), "\n\n"...))
				}
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func repairToolEvent(obj map[string]interface{}, raw, sent *strings.Builder, engineParsed *bool) []map[string]interface{} {
	delete(obj, "prompt_token_ids")
	choice, delta := firstChoice(obj, "delta")
	if choice == nil {
		return []map[string]interface{}{obj} // usage 事件
	}

	if lp, _ := choice["logprobs"].(map[string]interface{}); lp != nil {
		tokens, _ := lp["content"].([]interface{})
		for _, t := range tokens {
			tok, _ := t.(map[string]interface{})
			raw.WriteString(tokenText(tok))
		}
	}
	choice["logprobs"] = nil
	delete(choice, "token_ids")

	if calls, ok := delta["tool_calls"].([]interface{}); ok {
		if len(calls) > 0 {
			*engineParsed = true
		} else {
			delete(delta, "tool_calls")
		}
	}
	if s, ok := delta["content"].(string); ok {
		sent.WriteString(s)
	}

	finish := choice["finish_reason"]
	if finish == nil {
		if len(delta) == 0 {
			return nil // 只因 return_token_ids 才出現的空事件
		}
		return []map[string]interface{}{obj}
	}

	text := strings.TrimSuffix(strings.TrimSuffix(raw.String(), "<|im_end|>"), "<|endoftext|>")
	calls, before, found := parseHermesCalls(text)
	if *engineParsed || !found || strings.Contains(sent.String(), "<tool_call>") {
		return []map[string]interface{}{obj}
	}
	extra := map[string]interface{}{}
	if finish == "stop" && len(calls) > 0 {
		extra["tool_calls"] = calls
		choice["finish_reason"] = "tool_calls"
	} else {
		extra["content"] = text[len(before):] // 不是完整的呼叫：至少把原文給使用者，而不是空白
	}
	add := cloneRequest(obj)
	delete(add, "usage")
	add["choices"] = []interface{}{map[string]interface{}{
		"index": choice["index"], "delta": extra, "logprobs": nil, "finish_reason": nil,
	}}
	return []map[string]interface{}{add, obj}
}

// tokenText 取出一個 token 的原文。優先用 bytes，因為中文或表情符號可能被切成好幾個 token。
func tokenText(tok map[string]interface{}) string {
	if list, _ := tok["bytes"].([]interface{}); len(list) > 0 {
		out := make([]byte, 0, len(list))
		for _, b := range list {
			n, _ := b.(json.Number)
			v, _ := n.Int64()
			out = append(out, byte(v))
		}
		return string(out)
	}
	s, _ := tok["token"].(string)
	return s
}
