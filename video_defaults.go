// Copyright 2026 LHU CSIE DCLAB (yuanyi) Authors.
// SPDX-License-Identifier: Apache-2.0
//
// 8 GB 顯卡影片模型 (FastWan) 的請求補正。
//
// Open WebUI 由聊天模型填寫影片工具的參數，常填出 "1080p" 這類引擎不接受的尺寸，也不會給格數與
// 每秒格數。引擎對前者回 400，對沒有長度的請求只產生 1 格。這裡改用模型實測過的 832x480、81 格、
// 每秒 16 格。可用的值與其他模型的請求不會更動。
package main

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
)

const (
	fastWanWidth  = 832
	fastWanHeight = 480
	fastWanFrames = 81
	fastWanFPS    = 16
)

// adjustVideoRequest 在請求送進本機引擎前呼叫。本機不是跑這個影片模型、不是建立影片的請求，或內容
// 無法解析時都原樣放行，由引擎自己回報錯誤。
func adjustVideoRequest(app *App, req *http.Request) error {
	if req.Method != http.MethodPost || req.Body == nil ||
		(req.URL.Path != "/v1/videos" && req.URL.Path != "/v1/videos/sync") {
		return nil
	}
	modelPath := app.Config.Paths.ModelPath
	if _, err := os.Stat(modelPath); os.IsNotExist(err) {
		modelPath = "/data/model" // 與 startVLLMDirectly 相同的備援路徑
	}
	if dir, err := filepath.Abs(modelPath); err != nil || !isLowMemoryVideoModel(dir) {
		return nil
	}

	mediaType, params, _ := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if mediaType != "multipart/form-data" && mediaType != "application/x-www-form-urlencoded" {
		return nil
	}
	body, err := io.ReadAll(req.Body)
	req.Body.Close()
	if err != nil {
		return err
	}
	if mediaType == "multipart/form-data" {
		body = adjustMultipart(body, params["boundary"])
	} else if form, err := url.ParseQuery(string(body)); err == nil {
		for _, f := range videoOverrides(func(name string) string { return last(form[name]) }) {
			body = append(body, "&"+f[0]+"="+url.QueryEscape(f[1])...)
		}
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	req.TransferEncoding = nil
	req.Header.Del("Content-Length") // 由 ContentLength 決定
	return nil
}

func last(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[len(values)-1]
}

// adjustMultipart 把要補正的欄位加在表單最後，其餘內容 (包括上傳的檔案) 一個位元組都不變。欄位重複
// 時引擎採用最後一個；Open WebUI 連線設定裡的額外參數也是靠這一點蓋過聊天模型填的值。
func adjustMultipart(body []byte, boundary string) []byte {
	end := bytes.LastIndex(body, []byte("--"+boundary+"--"))
	if boundary == "" || end < 0 {
		return body
	}
	form := map[string]string{}
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return body
		}
		if part.FileName() != "" {
			continue
		}
		value, err := io.ReadAll(part)
		if err != nil {
			return body
		}
		form[part.FormName()] = string(value)
	}
	var extra bytes.Buffer
	for _, f := range videoOverrides(func(name string) string { return form[name] }) {
		fmt.Fprintf(&extra, "--%s\r\nContent-Disposition: form-data; name=\"%s\"\r\n\r\n%s\r\n", boundary, f[0], f[1])
	}
	return bytes.Join([][]byte{body[:end], extra.Bytes(), body[end:]}, nil)
}

var (
	videoSizePattern    = regexp.MustCompile(`^(\d+)x(\d+)$`)
	videoSecondsPattern = regexp.MustCompile(`^[1-9]\d*$`)
)

// videoOverrides 回傳要覆蓋的欄位。field 回傳引擎會採用的值，沒有給則為空字串。
func videoOverrides(field func(string) string) (out [][2]string) {
	set := func(name, value string) { out = append(out, [2]string{name, value}) }

	width, height := field("width"), field("height")
	size := field("size")
	if size != "" {
		width, height = "", ""
		if m := videoSizePattern.FindStringSubmatch(size); m != nil {
			width, height = m[1], m[2]
		}
	}
	// 只給 width 或 height 時，另一邊用引擎的預設值
	if size != "" || width != "" || height != "" {
		if size == "" && width == "" {
			width = strconv.Itoa(fastWanWidth)
		}
		if size == "" && height == "" {
			height = strconv.Itoa(fastWanHeight)
		}
		w, errW := strconv.Atoi(width)
		h, errH := strconv.Atoi(height)
		// 引擎會把邊長往下取到 16 的倍數，小於 16 會變成 0。上限用除法比較以免溢位
		if errW != nil || errH != nil || w < 16 || h < 16 || w > fastWanWidth*fastWanHeight/h {
			set("size", fmt.Sprintf("%dx%d", fastWanWidth, fastWanHeight))
		}
	}

	fps, err := strconv.ParseFloat(field("fps"), 64)
	if err != nil || !(fps >= 1) || math.IsInf(fps, 0) {
		fps = fastWanFPS // 引擎預設 24，動作會變快
		set("fps", strconv.Itoa(fastWanFPS))
	}

	// 秒數格式錯誤時，即使有指定格數，引擎仍會回 400
	seconds := field("seconds")
	secondsOK := videoSecondsPattern.MatchString(seconds)
	setSeconds := func(frames float64) { set("seconds", strconv.Itoa(max(1, int(min(frames/fps, 1e6))))) }

	if n, err := strconv.Atoi(field("num_frames")); err == nil && n >= 1 {
		if seconds != "" && !secondsOK {
			setSeconds(float64(n))
		}
		return out
	}
	if n, err := strconv.ParseFloat(seconds, 64); secondsOK && err == nil && n*fps >= 1 && n*fps <= fastWanFrames {
		if field("num_frames") == "" {
			return out // 引擎會用秒數乘以每秒格數
		}
		set("num_frames", strconv.Itoa(int(n*fps)))
		return out
	}
	set("num_frames", strconv.Itoa(fastWanFrames))
	setSeconds(fastWanFrames)
	return out
}
