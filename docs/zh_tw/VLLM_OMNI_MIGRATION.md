# vLLM → vLLM-Omni 變更紀錄

- 分支：`vllm-to-omni`，自 `main` 的 `995bd1a` 分出
- 版本：vLLM-Omni 0.34.0（映像 `vllm/vllm-omni:v0.34.0`）
- 原則：只替換引擎。既有的數值、連接埠、參數、路徑、下載設定與優化措施都不動，例外只有下表的 omni 必要改動。
- Windows：上游不支援 vLLM-Omni，因此 Windows 相關檔案全部維持原樣。

## 1. Omni 必要改動

| 檔案 | 改動 | 不改會怎樣 |
| :--- | :--- | :--- |
| `Dockerfile`、`Dockerfile.vllm` | 基底映像由 `nvcr.io/nvidia/ai-dynamo/vllm-runtime:1.2.1-cuda13` 換成 `vllm/vllm-omni:v0.34.0` | 仍是一般版 vLLM |
| 同上 | 不再安裝 `mooncake-transfer-engine-cuda13==0.3.10.post2` | 會把新映像內建的 Mooncake（>= 0.3.14）降版 |
| 同上 | Ray 只裝 `ray[default]`，拿掉 `adag` | `adag` 會裝 `cupy-cuda12x`，與映像的 `cupy-cuda13x` 衝突 |
| 同上 | `pip install` 改為 `uv pip install --system` | 配合新映像的安裝方式 |
| `Dockerfile` | 新增 uid 1000 使用者並以它執行 | 新映像預設 root，而 `docker-compose.yml` 移除了所有 capability，會無法寫入掛載的 `config.json`。舊映像本來就是 uid 1000 |
| `runner.go` | 執行檔由 `/opt/dynamo/venv/bin/{vllm,ray}` 改為 PATH 上的 `vllm-omni`、`ray` | 新映像沒有 `/opt/dynamo`，無法啟動 |
| `engine_args.go`（新檔）、`config.go`、`config.json` | 新增 `omni_mode`（預設 `auto`）與選填的 `deploy_config`，決定是否加上 `--omni` | 語音／圖片／影片／omni 模型必須有 `--omni`，文字模型加了則會被拒絕啟動 |
| `sys.go` | KV Cache 指標改讀 `vllm:kv_cache_usage_perc`，舊名仍相容；`--omni` 時請求與 token 只計 stage 0 | 儀表板的 KV 使用率會一直是 0，`--omni` 時 token 會重複計算 |
| `install.sh` | 複製與更新時以 `REPO_BRANCH` 指定分支（開發期間為 `vllm-to-omni`，合併時改回 `main`）；更新時保留本機的 `config.json` | 會裝到 `main` 上的一般版 vLLM |

## 2. 啟動參數

文字模型（例如預設的 `Qwen3-4B-AWQ`）只換執行檔，參數、順序、數值與環境變數都和原本相同：

```
原本：/opt/dynamo/venv/bin/vllm serve <model> <原有參數>
現在：vllm-omni serve <model> <原有參數>
```

語音／圖片／影片／omni 模型：

```
vllm-omni serve <model> --omni --served-model-name <name> --port <port> [--deploy-config <yaml>]
```

這類模型由多個 stage 組成，顯存、TP、dtype、上下文長度由各 stage 的 deploy YAML 控制，所以不帶單引擎的參數，也不帶 Mooncake 的 `--kv-transfer-config`（omni 的 P/D 分離上游仍屬實驗性）。

## 3. 只改名稱或說明的檔案

- `docker-compose.yml`：一行註解。
- `NOTICE`：基底映像、vLLM-Omni 與 Mooncake 的授權說明。
- `README.md`、`README_zh-TW.md`、`README_zh-CN.md`，以及 `docs/` 下三種語言的說明：引擎名稱、版本、Dockerfile 範例、安裝指令的分支。
- `docs/**/test/BENCHMARK_RESULTS.md`、`MULTI_NODE_CLONE_TEST.md`：加註是在舊環境測得，數據未動。

`engine_args_test.go` 是新增的單元測試，鎖定文字模型的參數與原本一致。

## 4. 檢查過、不需改動的檔案

- Windows：`install.ps1`、`start_vllm.ps1`、`stop_vllm.ps1`、`status_vllm.ps1`、`serve_api.py`、`process_windows.go`、`docs/install/windows/`、`docs/test/WINDOWS_NATIVE_TEST.md`，以及 README 的 Windows 段落。
- 其餘 Go 程式（P2P、閘道、Hub 的對話流程，以及資料庫、TUI、網頁伺服器）、`web-ui/`、`mooncake.json`、`.github/`：只透過 HTTP 與引擎溝通，或與引擎無關。

## 5. 驗證狀態

- 已通過：Linux 與 Windows 編譯、`go vet`、單元測試、`bash -n install.sh`；用模擬引擎確認啟動參數、閘道轉發與指標讀取；用真正的 vLLM-Omni 0.34.0 參數解析器確認參數可被接受；安裝腳本由 `main` 切換到本分支。
- 已在實機通過（2026-12-29，Quadro RTX 4000 8 GB、17 GB 記憶體、All-in-One 模式）：
  - `Dockerfile` 建置成功。下載加解壓縮期間約用掉 41 GB 磁碟，建議先預留 45 GB 以上。
  - `Qwen3-4B-AWQ`（不帶 `--omni`）約 170 秒載入完成。一般對話、串流與工具呼叫，直連 `:8100` 與經閘道 `:50006` 都正常。
  - `Video-Depth-Anything-Small`（帶 `--omni`）上傳影片到 `/v1/videos/depth`，直連與經閘道取得的影片完全相同。這個模型只有一個 `.pth` 檔，`auto` 判斷不出來，必須設定 `omni_mode: "on"`。
- `FastWan 1.3B` 文字生成影片：以測試容器手動帶入第 9 節的參數與修改檔，直連與經閘道都成功。
- 尚未進行：由 yuanyi 自己啟動 FastWan（第 9 節的整合後版本）、多節點經 Hub 轉發影音請求、`Dockerfile.vllm` 的 Docker Mode，以及用 `install.sh` 實際安裝。

## 6. 原本就存在、本次未處理的問題

- `kv_role` 說明中的 `kv_prefill`、`kv_decode` 會被引擎拒絕，它只接受 `kv_producer`、`kv_consumer`、`kv_both`。預設的 `kv_both` 正常。
- P/D 分離請求帶的 `mooncake_peer`、`mooncake_engine` 欄位不是上游支援的格式，KV 不會真的跨節點傳輸，decode 節點會重新計算。
- `ATTENTION_BACKEND`、`PLACEMENT_GROUP_BUNDLE_STRATEGY`、`VLLM_USE_V1` 環境變數在 0.34.0 沒有作用，仍照原樣傳入。

## 7. 合併回 `main` 時

`install.sh` 的 `REPO_BRANCH` 與檔頭網址，以及 README、`docs/install/` 內的安裝指令，已從 `vllm-to-omni` 改回 `main`。合併之前用它安裝或更新，會裝到 `main` 上的一般版 vLLM。

## 8. 後續追加：影片、語音、圖片端點

閘道原本只轉發對話端點，`/v1/videos` 等會回 404。這是另外要求的功能，不屬於第 1 節的必要改動。

- `media_proxy.go`（新檔，附測試）：原樣轉發 `/v1/videos`、`/v1/audio/*`、`/v1/images/*`。
- `proxy.go`、`server_proxy.go`：各加一行註冊路由，對話流程不變。
- `p2p.go`：影音請求在節點間的逾時由 60 秒放寬為 15 分鐘，並計入推論次數；對話仍是 60 秒。

用法與限制見 [`GATEWAY_PROXY.md`](GATEWAY_PROXY.md)。

## 9. 後續追加：8 GB 顯卡文字生成影片

另外要求的選用功能，預設模型與文字模型的啟動方式不變。使用方式見 [`VIDEO_MODEL.md`](VIDEO_MODEL.md)。

- `fastwan/`（新增）：模型下載與轉換、8 位元文字編碼器、映像修改程式。
- `Dockerfile`、`Dockerfile.vllm`：建置時加入 8 位元文字編碼器的載入程式，不包含模型。
- `engine_args.go`、`runner.go`：偵測到轉換後的模型時加上省顯存參數；All-in-One 模式不為它啟動 Ray。
- `install.sh`：安裝時可選文字對話或文字生成影片，選了才下載並轉換；模型選單也可下載。
- `video_defaults.go`（新檔，附測試）、`media_proxy.go`、`p2p.go`：只對這個模型補正無法使用的尺寸與缺少的長度，讓 Open WebUI 的影片工具可以使用。

## 10. 後續追加：還原舊版節點遺失的工具呼叫

Open WebUI 呼叫工具（例如生成影片）時回覆空白，原因是部分節點仍以 `qwen3_coder` 解析器啟動，Qwen3 的工具呼叫會被吃掉。`main` 自 995bd1a 起已改用 `hermes`，這裡處理的是尚未更新的節點。

- `tool_call_repair.go`（新檔，附測試）：由收到請求的閘道還原工具呼叫。
- `proxy.go`：轉給遠端節點時套用；沒有 `tools` 的對話不變。

說明見 [`GATEWAY_PROXY.md`](GATEWAY_PROXY.md)。
