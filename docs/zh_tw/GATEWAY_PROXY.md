# OpenAI API 網關與 Local-First 代理分發器手冊

本文件詳細說明 [`proxy.go`](file:///c:/Users/chich/Documents/vllm/mooncake2.0-client%20-%2020260818/proxy.go) 的核心運作機制與 OpenAI 網關。

---

## 🔀 代理特點

1. **vLLM-Omni 健康預熱檢查 (`startVLLMHealthChecker`)**：每 5 秒輪詢 `http://127.0.0.1:8100/health`，使用 `atomic.Bool` 管理就緒狀態。
2. **透明零延遲 SSE 串流 (`proxyToLocalVLLMDirect`)**：透過 `http.Flusher` 直通本機 vLLM-Omni，具備 0ms 網路額外開銷。
3. **Mode 1 與 Mode 2 分離推理調度器**：本機未就緒**或忙碌中**時，自動 Round-Robin 分發至 P2P Swarm 遠端 Peer 執行。
4. **併發感知本機名額 (`localBusy`)**：用 `atomic.Bool` + `CompareAndSwap` 搶佔本機執行名額，單一請求走本機快速路徑，但併發的第二筆請求會直接分派給遠端 Peer，而不是排隊等本機——判斷依據是「本機當下有沒有空」，不是只看「本機健不健康」。

---

## 🎬 影片、語音、圖片端點（`media_proxy.go`）

`/v1/videos`、`/v1/audio/*`、`/v1/images/*` 會原樣轉發給引擎（方法、表單上傳、二進位回應都不變），模型必須以 `--omni` 啟動。

```
curl -F prompt="a cat" http://localhost:50006/v1/videos                    # 建立，回傳 id
curl http://localhost:50006/v1/videos/<id>                                 # 查詢進度
curl -o out.mp4 http://localhost:50006/v1/videos/<id>/content              # 下載
```

- **節點閘道（`:50006`）**：固定由本機引擎處理，不會分派給其他節點。引擎未啟動時回傳 `503`。
- **Hub 閘道（`:50008`）**：自動挑選能處理的節點。影片任務只存在建立它的引擎裡，所以查詢、下載、刪除都會送回同一台；Hub 重啟後會逐一詢問節點直到找到。
- 只跑影片、語音或圖片模型的節點收到對話請求時，會轉由其他節點處理。
- 影片清單（`GET /v1/videos`）與自訂聲音（`/v1/audio/voices`）各節點不同，Hub 不提供（`501`）。
- 節點也要更新到此版本，才能處理 Hub 派來超過 60 秒的請求。
- 與對話端點相同，閘道本身沒有身分驗證；`Authorization` 標頭會轉交給引擎。
