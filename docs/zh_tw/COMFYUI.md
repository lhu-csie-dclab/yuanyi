# ComfyUI 工作流引擎（選用）

讓叢集裡的一部分機器改跑 ComfyUI 工作流。預設關閉（`comfy.enabled: false`），關閉時行為與先前完全相同。

## 怎麼用

用戶端不用學新 API。同一個 `/v1/chat/completions`，改 `model` 即可：

| `model` | 去哪裡 |
|---|---|
| `Qwen3-4B-AWQ`（或任何文字模型） | vLLM，行為不變 |
| `comfyui10s`（可由 `comfy.model_name` 改） | ComfyUI 工作流 |

```bash
curl http://127.0.0.1:50006/v1/chat/completions -H 'Content-Type: application/json' -d '{
  "model": "comfyui10s",
  "messages": [{"role": "user", "content": "a red cat on a roof"}]
}'
```

`comfyui10s` 是**假模型名稱**，只用來分辨走哪條路，不對應任何權重檔。名稱裡的 10s 只是標籤，實際耗時取決於你的 GPU 與工作流。

回應是標準 chat completion：`message.content` 是 `![檔名](data:image/png;base64,...)`，完整圖片另放在頂層 `comfyui.images[]`（`b64_json`），並附 `comfyui.node_id`（哪台機器跑的）、`comfyui.seconds`、`comfyui.switched`（這次是否先切換了機器）。`stream:true` 會立刻開始串流並回報啟動／運行進度（見「串流進度回報」）。`/v1/completions` 也可用。可另帶 `seed`、`negative_prompt`。

## 串流進度回報

切換到 ComfyUI 需要時間。請求帶 `"stream": true` 時，閘道會**立刻開始串流**，在圖片產出前持續回報目前狀態，避免使用者以為當掉，也避免連線因長時間沒資料被判逾時：

```
已收到請求，正在尋找可用的機器（chat 的 delta.content / completions 的 text）
啟動中 1/3：暫停 vLLM、釋放 GPU（已 1 秒）
啟動中 2/3：啟動 ComfyUI（已 3 秒）
仍在進行：啟動中 2/3：啟動 ComfyUI（已 8 秒）
啟動中 3/3：確認叢集 ComfyUI 台數（已 40 秒）
ComfyUI 已啟動完畢，工作流運行中（已 44 秒）
完成（生成耗時 12.3 秒）
<圖片>
```

（秒數僅為示意，未在真實 GPU 上量測。）

- 狀態改變時回報一次；沒改變時每 `progress_interval_sec`（預設 5 秒）回報一次「仍在進行」。很短的階段可能在兩次查詢之間結束而不顯示。
- 沒有空閒機器時顯示「排隊中」。工作跑在遠端節點時，閘道透過 `/comfy/status`（含 `job_id`、`stage`）查詢。對方是舊版本時只會顯示「處理中」。
- **串流回應的 HTTP 狀態一律是 200**（送出進度時狀態碼已經定了）。失敗會寫在串流內容中，最後一個 chunk 帶 `error` 欄位。
- 不帶 `stream` 的請求維持原本行為：單一 JSON 回應、失敗回 502/503，**沒有進度**。要避免客戶端逾時請使用串流。
- 進度文字是回覆內容的一部分，會留在聊天紀錄裡。目前不回報 ComfyUI 的取樣百分比。

## 核心規則：以「機器台數」切分

不是切顯存。**一台機器的 GPU 同一時間只屬於一種引擎：**

| 角色 | 狀態 |
|---|---|
| `vllm`（預設） | 提供文字（含 P/D）。所有機器啟動時都是這個角色。 |
| `comfy` | vLLM 休眠（權重搬到 CPU、丟棄 KV cache），GPU 交給 ComfyUI。 |

叢集有 **N 台 GPU 機器**時，ComfyUI 角色最多 `floor(N × max_ratio)` 台（`max_ratio` 預設且最大 0.5，**無條件捨去**），其餘維持 vLLM：

| N | 1 | 2 | 3 | 4 | 5 | 6 | 7 |
|---|---|---|---|---|---|---|---|
| ComfyUI 最多 | 0 | 1 | 1 | 2 | 2 | 3 | 3 |

所以文字服務永遠至少保有 `N − floor(N/2)` 台，單機（N=1）不會有 ComfyUI。N 由每台機器從 gossip 看到的 GPU 機器數（含自己；純中繼與沒有 GPU 的節點不算）算出。

## 切換與保持

- **只在需要時切換**：有工作流要跑、而且沒有現成的 ComfyUI 機器可用時，才挑一台**空閒**的 vLLM 機器切成 ComfyUI。
- **只切空閒的機器**：這台機器沒有任何文字請求在跑或排隊，且切換期間不會再放新的文字請求進來（文字請求進入 vLLM 前要先通過閘門，閘門與切換互斥）。
- **做完就保持**：工作流跑完不卸載、不切回，模型留在顯存，同一台的下一位用戶直接使用。
- 可選 `idle_revert_sec`（預設 0＝永不）：ComfyUI 機器閒置超過這麼久自動切回 vLLM。
- 文字請求也可以在特定條件下把閒置的 ComfyUI 機器切回來，見下節「文字回收閒置 ComfyUI 機器」。

## 調度：兩邊都找「空閒」的機器

每台機器每 3 秒廣播既有的狀態，新增：`engine`（`vllm`/`comfy`/`to_comfy`/`to_vllm`）、`comfy_capable`、`comfy_warm`、`comfy_active`、`comfy_bridge_port`。舊版節點不送這些欄位，會被當成不參與切換的 vLLM 機器。

**工作流請求**，依序挑第一個可用的：

1. 已是 ComfyUI 角色、空閒、**已暖機**（模型還在顯存）→ 立即開始
2. 已是 ComfyUI 角色、空閒、尚未載入模型
3. 一台**沒有在跑文字**的 vLLM 機器 → 先切換（較慢），且只在目前 ComfyUI 台數 < 上限時

同層級優先本機。**沒有任何一台符合就排隊**（最久 `queue_wait_sec`，預設 60 秒），逾時回 503；不會為了插隊去切換忙碌中的機器，也不會超過台數上限。一台機器同一時間只跑一個工作流或一次切換，忙碌時直接拒絕而不是排隊，讓呼叫端改找別台。

**文字請求**：原本的「本機優先、忙就分流」不變，另外：

- 不會送到 ComfyUI 角色（含切換中）的機器；這種機器上的閘道收到文字請求，改轉給別台 vLLM 機器。
- 分流時優先選沒有在處理文字的機器。
- 經隧道送來的文字若剛好落在已切成 ComfyUI 的機器，該機器回 503，對方自動換下一台。

### 文字回收閒置 ComfyUI 機器

文字請求進來時，若**沒有任何一台機器是空閒的**（本機 vLLM 不可用或忙碌，且每台提供文字的 peer 都有請求在處理），閘道會嘗試把**一台閒置的 ComfyUI 機器切回 vLLM** 來接這個請求。規則和「為工作流切換 vLLM 機器」對稱：

- 只在**沒有空閒 vLLM 機器**時才回收；只要有一台空閒的 vLLM 機器就直接用它，不動 ComfyUI 機器。
- **絕不打斷正在跑的工作流**：該機器有工作在跑時一律拒絕。
- 只回收**閒置超過 `reclaim_idle_sec`（預設 30 秒）**的機器。剛跑完工作、還在暖機的機器不會馬上被切回，以免兩邊來回切換。
- 優先用本機（若本機就是閒置的 ComfyUI 機器），否則挑閒置最久的 peer。
- 每個閘道**同一時間只回收一台**，一陣文字請求不會把整個 ComfyUI 側切光。
- 切換最多等 `reclaim_timeout_sec`（預設 30 秒）；失敗、逾時或被拒絕時，請求照原本的方式交給現有（忙碌的）vLLM 機器排隊，不會失敗。
- 切回之後，該機器的角色就是 vLLM；之後有工作流要跑，會依「台數上限」規則重新決定要不要再切。
- 設 `reclaim_for_text: false` 可關閉。

**P/D 分離**：Hub 重新計算 Prefill/Decode 名單時略過非 vLLM 角色的節點，切回後自動重新加入。

**同時切換的衝突**：兩台機器可能在同一個 gossip 週期內都通過上限檢查。切換完成後各自等 gossip 追上再重新計數，若超過上限，依固定規則（已有工作或已暖機者優先，其次 PeerID 小者）讓出的機器會把 vLLM 喚醒切回，且尚未接任何工作。

## 設定（`config.json` 的 `comfy` 區塊）

| 欄位 | 預設 | 說明 |
|---|---|---|
| `enabled` | `false` | 總開關。開啟後 vLLM 會加上 `--enable-sleep-mode` 與 `VLLM_SERVER_DEV_MODE=1` |
| `model_name` | `comfyui10s` | 假模型名稱 |
| `max_ratio` | `0.5` | 叢集中可跑 ComfyUI 的機器比例上限，最大 0.5，無條件捨去 |
| `manage` | `true` | `true`：切換時由 agent 啟動 ComfyUI、切回時終止它；`false`：只連接已在跑的 ComfyUI，切回時只請它卸載模型（`/free`） |
| `dir` | `""` | ComfyUI 資料夾（含 `main.py`），`manage:true` 必填 |
| `python` | `python3` | 啟動 ComfyUI 的直譯器（建議指到它的 venv） |
| `port` | `8188` | ComfyUI 埠（只綁 127.0.0.1） |
| `bridge_port` | `50009` | agent 內部橋接埠（只綁 127.0.0.1） |
| `workflow_path` | `comfy_workflows/comfyui10s.json` | API 格式工作流模板 |
| `checkpoint` | `""` | 填入模板的 `{{ckpt}}`，須是 ComfyUI `models/checkpoints/` 內的檔名 |
| `timeout_sec` | `120` | 單一工作流從送出到完成的上限 |
| `startup_timeout_sec` | `120` | 切換時等 ComfyUI 啟動的上限 |
| `queue_wait_sec` | `60` | 沒有空閒機器時排隊上限，逾時回 503 |
| `sleep_level` | `1` | vLLM 休眠等級：1＝權重留在 CPU RAM（喚醒快，需有足夠 RAM）；2＝丟棄權重（喚醒要重新載入） |
| `idle_revert_sec` | `0` | ComfyUI 機器閒置多久自動切回 vLLM，0＝不切回 |
| `reclaim_for_text` | `true` | 文字請求沒有空閒機器時，是否可回收閒置的 ComfyUI 機器 |
| `reclaim_idle_sec` | `30` | ComfyUI 機器至少閒置這麼久才可被文字回收 |
| `reclaim_timeout_sec` | `30` | 回收（切回 vLLM）最多等多久，逾時改走現有 vLLM 機器 |
| `progress_interval_sec` | `5` | 串流工作流請求最長多久沒有訊息就回報一次進度 |

## 工作流模板

用 ComfyUI 的「Save (API Format)」匯出，再把要動態填入的值換成佔位符：

| 佔位符 | 內容 |
|---|---|
| `{{prompt}}` | 最後一則 user 訊息（或 `prompt` 欄位） |
| `{{negative}}` | 請求的 `negative_prompt`，沒帶就是空字串 |
| `{{seed}}` | 整數；請求沒帶 `seed` 就隨機 |
| `{{ckpt}}` | `comfy.checkpoint` |

工作流需要至少一個 `SaveImage` 或 `PreviewImage` 節點。模板每次執行都重讀，修改後不用重啟。隨附的 `comfy_workflows/comfyui10s.json` 是最基本的 SD 文生圖範例（512×512、20 步），模型由你用 `checkpoint` 指定，耗時請自行實測。

## 跨機器怎麼走

遠端節點的工作流透過既有的 libp2p proxy 隧道，打到對方 `127.0.0.1:bridge_port` 的 `POST /comfy/run`，一個請求完成「必要時切換 → 跑工作流 → 回傳圖片」。隧道的埠白名單只在該節點啟用 ComfyUI 時加入 `bridge_port`；ComfyUI 自己的埠**不會**開放給隧道。

## 限制與前提

- **僅支援 Linux**（Docker 模式與原生模式）。Windows 原生模式用的 vLLM 沒有休眠功能，切換會失敗並自動回滾，等於無法使用 ComfyUI。
- vLLM 休眠需要 `--enable-sleep-mode` 與 `VLLM_SERVER_DEV_MODE=1`（`/sleep`、`/wake_up` 是 vLLM 的開發模式端點，不應對外開放；agent 只呼叫本機 vLLM 埠）。我已對照 vLLM 官方文件確認這兩個旗標與端點。
- `sleep_level: 1` 會把整份權重放進 CPU RAM，機器要有足夠的記憶體。
- 第一次切換要等 ComfyUI 啟動（`manage:true` 時是整個行程啟動），可能數十秒；之後暖機狀態下才是即時。
- 與其他程序（例如 P/D 的 Mooncake KV 傳輸）重疊時，切換是否安全取決於 vLLM 版本，見下節。

## 隱私

與文字推論相同：被派發到遠端節點的 prompt，該節點營運者看得到明文，產出的圖片也會經過該節點。見 [`docs/SECURITY.md`](../SECURITY.md)。

## 已驗證與未驗證

- **已驗證**（`go test`，含多個真實 libp2p 節點經隧道互相派發；並以「故意破壞程式碼看測試會不會變紅」確認下列保證各自有被測試守住）：
  - 台數上限與取整（N=0 到 7 與 10）、單機不切換、已有 ComfyUI 機器時不再多切
  - 文字進行中絕不切換；切換期間文字請求被擋、切換後文字不會送到 ComfyUI 機器
  - 派發端與被選中機器各自檢查上限（雙重保護）；同時切換時依規則讓出
  - 切換失敗（vLLM 休眠失敗、ComfyUI 起不來）自動回滾並喚醒 vLLM；喚醒失敗時機器如實標示 `to_vllm` 並重試，不假裝可服務文字
  - 暖機機器優先於再切一台、忙碌就排隊等待而不是插隊、逾時回 503
  - 文字回收：沒有空閒機器才回收、有空閒 vLLM 機器就不動 ComfyUI、閒置未達門檻不回收、有工作在跑不回收（即使閘道的 gossip 資訊過期也一樣）、閘道自己也可被回收、一次只回收一台、可用設定關閉、回收失敗時文字照常交給忙碌的 vLLM 機器
  - 隧道白名單：橋接埠放行，ComfyUI 原始埠被擋
  - 設定預設值、出貨 `config.json` 可解析且預設關閉
- **尚未在真實 GPU 上驗證**：vLLM 真的休眠/喚醒的耗時與顯存釋放量、`sleep_level` 1 與 2 的差異、ComfyUI 真實啟動時間、預設模板耗時，以及 vLLM 休眠與 `MooncakeConnector`（P/D KV 傳輸）同時啟用是否相容。上線前請先在一台機器實測，再開到整個叢集。
- 沒有跑資料競爭偵測（測試機沒有 C 編譯器）；狀態以互斥鎖保護，但未經 `-race` 驗證。
- 儀表板（TUI／Web）尚未顯示各機器的角色。
