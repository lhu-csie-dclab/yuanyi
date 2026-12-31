# Hub 模式手冊（選用的中央伺服器合併能力）

本文件說明**Hub 模式**——一項選用能力，把原本獨立的 Yuanyi Central Server 職責合併進
這個 client 執行檔本身。實作分散在
[`server_db.go`](../../server_db.go)、[`server_rank.go`](../../server_rank.go)、
[`server_p2p.go`](../../server_p2p.go)、[`server_proxy.go`](../../server_proxy.go)、
[`server_web.go`](../../server_web.go)、[`logger.go`](../../logger.go) 與
[`scanGPUlevel.go`](../../scanGPUlevel.go)。Hub 儀表板的 UI 跟 client 儀表板共用同一個 Vue
應用程式，放在 [`web-ui/`](../../web-ui)（見 [`DASHBOARD_UI.md`](DASHBOARD_UI.md)）；
`server_web.go` 只提供 `/hub/api/*` 這組 JSON 端點。

（完整英文版：[`docs/HUB_MODE.md`](../HUB_MODE.md)）

---

> [!NOTE]
> Hub 模式**預設關閉**（`server_mode.enabled: false`）。除非你自己開啟，否則純 client 的行為、
> 設定檔結構與網路行為完全不受影響。

---

## 🧭 Hub 模式提供什麼

任何 client 節點都可以開啟 Hub 模式。開啟後，這個節點仍會做一般 client 該做的所有事情
（跑自己的 vLLM-Omni 推論、加入 P2P Swarm、提供自己的 OpenAI 網關），並額外承擔以前需要獨立
Central Server 程序才能做的事：

- 一份本機 SQLite 資料庫（`peers.db`），追蹤這個節點觀察到的每一個 Peer：位址、GPU 資訊、
  Ping 健康狀態、累計 Token/請求貢獻度。
- 基於 GPU 硬體的貢獻度算分，以及每 10 秒刷新一次的 `top.json` 排行榜。
- 一個中央 Prefill/Decode 派發器與 `/api/cluster_topology` 端點（只基於這個節點自己觀察到的
  Swarm 視圖），監聽在 `server_mode.proxy_port`。
- Hub 專屬的儀表板頁面（排行榜、Peer 清單、稽核事件、拓撲），就是 client 儀表板同一個 Vue
  SPA 的一部分，掛在同一個 `web_port`——不占額外的 port，也不是真的另一個網址，而是前端用
  hash 路由（`/#/hub`、`/#/hub/history`、`/#/hub/leaderboard`）切換頁面。側邊欄偵測到 Hub
  模式開啟後，會自動顯示「Cluster (Hub Mode)」分區。它呼叫的 JSON 端點（`/hub/api/*`）是同源的，
  由本節點透過 libp2p 代為向 Hub 索取。
- Circuit Relay v2 中繼服務，並固定監聽在 `server_mode.p2p_port`——如果這個節點本身公網可達，
  NAT 後方的 Peer 就能透過它連進 Swarm。

## 🌐 多 Hub 設計：沒有單點故障


## 🔀 純中繼模式（沒有 GPU 也能貢獻）

把 `server_mode.relay_only` 設為 `true`，就是**貢獻網路頻寬而不是 GPU 算力**。
適合「網路條件好（尤其有公網 IP）但沒有顯卡」，或是「不想把自己的 GPU 借給別人用」的情況。

純中繼節點會：

- **完全不跑本機推論**：不會啟動 Ray 與 vLLM-Omni，因此**根本不需要 GPU**。
- **提供 libp2p Circuit Relay v2 中繼服務**，讓 NAT 後面的節點能透過它互相連線 —— 這就是貢獻本身。
- **同時執行 Hub 服務**（節點資料庫、算分、拓樸 API）。`relay_only` 會自動隱含 `enabled`，
  所以你只需要設定這一個開關。
- **仍然可以當作你自己的入口**：`proxy_port` 上的閘道照常開啟，你送進去的請求會被轉發給
  有 GPU 的節點。也就是說，一台沒有顯卡的機器依然可以「同時使用並貢獻」這個 Swarm。
- **在廣播中標記 `role: "relay"`**，讓其他節點在挑選推論目標時自動排除它。
  少了這個標記，別人會把它當成可用節點、送出它根本做不到的工作。

```json
"server_mode": {
  "relay_only": true
}
```

> [!NOTE]
> **做中繼不會讓你接觸到別人的 Prompt 內容。** Circuit Relay v2 轉發的是**已加密**的 libp2p 串流，
> 安全握手是在兩個端點之間端對端建立的，中繼者無法解密經過它的內容。
> 這與「執行推論的節點」形成對比 —— 推論必須解密才能執行，詳見 [`SECURITY.md`](../SECURITY.md)。
>
> 但你仍然在執行 Hub 服務，那會把其他節點的 IP 位址寫進 `peers.db`。
> 請一併參考[使用者須知](USER_NOTICE.md)。

**相容性注意事項**：比這個功能更舊的版本不認得 `role` 欄位，仍可能把推論請求送給純中繼節點、
失敗後再改派給別人。可以的話請讓整個 Swarm 一起升級。
現在不再有單一、固定的「Central Server」。相反地，**任意數量的節點可以同時開啟 Hub 模式**。
這是刻意的設計，而且不需要任何 Hub 之間的資料複寫協定：

- 每個節點——不論是不是 Hub——本來就已經訂閱同一個全網廣播的 GossipSub topic
  （`/my-gpu-network/v1/updates`），會收到每個 Peer 定期發出的廣播。
- Hub 節點唯一多做的事，就是把收到的內容也寫進自己本機的 `peers.db`。因為每個 Hub 觀察到的
  都是同一個廣播串流，各自的資料庫會獨立收斂到相同視圖，通常一個 gossip 週期（約 3 秒）內就會
  一致。
- 若某個 Hub 離線，其餘 Hub 各自已經收斂好的視圖完全不受影響，照常對外服務。Client 只是去問
  自己設定要連的那個 Hub，沒有協調者需要故障轉移。

**取捨，講清楚**：這是**最終一致**，不是線性一致。兩個 Hub 可能短暫對某個 Peer 的
`fail_count`/`penalty_points` 有不同看法（因為各自獨立對外 Ping），一個全新的 Hub 在收到接下來
幾次 gossip 廣播前排行榜也會是空的。在節點數量很多的 Swarm 裡，這被判斷為可接受的取捨——換來的
是不需要為了本質上只是遙測與算分資料，去實作 Raft/CRDT 這類共識協定。

## 🌱 Bootstrap 種子 vs. 執行期依賴

`p2p.server_addresses`（複數）取代單一的 `p2p.server_address`，成為設定 Bootstrap 種子的建議
方式；單數欄位仍會被讀取作為向後相容 fallback。節點只需要成功連上清單中**任何一個**位址——
之後 Kademlia DHT 探索就會找到 Swarm 裡其餘所有節點，包含其他 Hub。這份種子清單只是給全新節點
的敲門磚，不是正在運作的 Swarm 之後需要依賴的東西。

不論是不是 Hub，任何節點都能當種子，因為所有節點都會監聽 `server_mode.p2p_port`。但只有 Hub 會替
NAT 後面的節點中繼並提供 Hub API，需要這些功能時清單裡至少要有一個 Hub。節點也可以設定成空種子
清單，這種情況下它就是其他節點要連的第一個/根種子。

## 🪪 穩定 PeerID（`identity.key`）

以前 client 建立 host 時沒有帶 `libp2p.Identity(...)`，所以每次重啟 PeerID 都會換掉。現在不論
是不是 Hub，每個節點都會讀取或生成一把持久化的 Ed25519 金鑰（`identity.key`），透過
`libp2p.Identity(...)` 傳入，讓 PeerID 跨重啟保持穩定。這對 Hub 節點特別重要，因為其他節點可能
會把自己的 `server_addresses` 長期指向某個特定的 Hub PeerID。

## ⚙️ 設定參考

```json
{
  "p2p": {
    "server_address": "/dns4/host1.niveec.com/tcp/50004/p2p/12D3KooWBaeTNHHUc1RAePLbYJWvxy9xJXBVyYyW5aEY5hNWfzAh",
    "server_addresses": []
  },
  "server_mode": {
    "enabled": false,
    "p2p_port": 50004,
    "proxy_port": 50008,
    "expose_gateway": false,
    "database_path": "./peers.db",
    "max_fail_count": 3,
    "check_interval_sec": 30,
    "cluster": {
      "prefill_nodes": 0,
      "decode_nodes": 0
    }
  }
}
```

| 欄位 | 預設值 | 說明 |
| :--- | :--- | :--- |
| `p2p.server_addresses` | `[]` | Bootstrap/Hub 種子節點清單（建議寫法），PeerID 可省略，見 [`CONFIG.md`](CONFIG.md)。 |
| `server_mode.enabled` | `false` | 是否為這個節點開啟 Hub 模式。 |
| `server_mode.relay_only` | `false` | 改為貢獻中繼而非 GPU 推論：不啟動本機 vLLM-Omni，並廣播 `role: "relay"` 讓其他節點不要派工作過來。會自動隱含 `enabled`。 |
| `server_mode.p2p_port` | `50004` | 固定 libp2p 監聽埠，供其他節點撥入。`enabled: false` 的節點也適用；非 Hub 節點在埠被占用時會改用隨機埠。 |
| `server_mode.proxy_port` | `50008` | 中央 Prefill/Decode 派發器 HTTP 埠。 |
| `server_mode.expose_gateway` | `false` | `proxy_port` 的中央 OpenAI 相容閘道是否綁在所有介面而非只有 `127.0.0.1`。Swarm 內部不會呼叫它，大多數部署都不需要開。 |
| `server_mode.database_path` | `./peers.db` | SQLite 資料庫檔案路徑。 |
| `server_mode.max_fail_count` | `3` | 連續 Ping 失敗幾次後標記該 Peer 離線。 |
| `server_mode.check_interval_sec` | `30` | 健康檢查 Ping 的輪詢間隔秒數。 |
| `server_mode.cluster.prefill_nodes` / `decode_nodes` | `0` / `0` | 專用 P/D 節點數量上限；兩者皆 0 代表 PD-Together 模式。 |

### 埠

| 埠 | 需要被誰連到 | 被擋掉會怎樣 |
| :--- | :--- | :--- |
| `server_mode.p2p_port`（50004） | 每個節點 | 無法 bootstrap 進 Swarm。 |
| `server_mode.proxy_port`（50008） | 只需 localhost | 沒影響，見下。 |
| `web_port`（50007） | 只需維運者 | 儀表板連不上。 |

**Hub API 不需要開放任何對外埠。** `/hub/api/*` 是透過 libp2p 提供給其他節點的
（`/hub-api/1.0.0`，見 `p2p.go` 的 `HubAPIProtocolID`）。這同時讓 API 直接繼承 Swarm 本身的存取
控制：`swarm.key` 的 PSK 決定誰能加入這個私有網路，能開起那條串流的必然已經是成員——不用另外
發放金鑰，也不會有未驗證的埠暴露在外網。

`proxy_port` 還掛了另一個跟 `/hub/api/*` 無關的東西：Hub 自己的中央 OpenAI 相容閘道
（`/v1/chat/completions` 等，用的是全叢集的 P/D 視圖，不是單一節點的 gossip 已知鄰居視圖）。這
個一樣沒有 swarm 內部會呼叫——每個節點自己的 `proxy_port` 早就有等價的閘道了——所以它純粹是給
「特別想要全叢集統一派工」的外部應用程式用的選用入口。因此 `proxy_port` 預設只綁
`127.0.0.1`（`server_mode.expose_gateway: false`）；只有真的有這種外部應用時才需要設成
`true`。

瀏覽器不會說 libp2p，所以儀表板的 Hub 頁面是呼叫**自己所在節點**的 `web_port` 上的
`/hub/api/*`，由該節點透過 libp2p 去跟 Hub 拿（見 `web.go` 的步驟 4.2）。附帶好處是：任何節點的
儀表板都能看 Hub 資料，不再只有 Hub 自己。

例外是 `/hub/api/debug/*`。那些會變更叢集狀態，刻意不透過 libp2p 提供——每個節點都持有同一把
`swarm.key`，所以「swarm 成員」是遠比「有這台機器存取權的維運者」寬鬆的信任邊界。它們只在 Hub
自己的本機 HTTP 監聽埠上回應。

要確認拓樸同步是否正常，看節點日誌裡的 `[SYNC]`：健康的節點每 10 秒會記一次
`同步 Server P/D 拓樸成功`，而每一條失敗路徑現在都會記下原因。

### 重置累計統計

貢獻度計數（`total_requests`、`total_tokens`、`contribution_score`）只增不減，而 Hub 是以
keep-max 規則從 gossip 合併。所以被過去的計數錯誤污染的數值會永遠留著，除非**先從來源清起**
——順序很重要：

```sh
# 1. 每一台數字被灌水的節點，逐台執行
curl -X POST http://<node>:50007/api/stats/reset

# 2. 最後才是 Hub
curl -X POST http://<hub>:50008/hub/api/debug/reset_stats
```

順序反過來就毫無作用：下一輪 gossip（約 3 秒）就會把節點還在廣播的舊值重新合併回來。另外要注
意 token 計數會在約 2 秒內從 vLLM-Omni 自己的 Prometheus 累計值同步回來，要真正清掉必須連 vLLM-Omni 一起
重啟；請求計數沒有這種外部來源，清了就是永久的。

Hub 儀表板本身沒有自己的 `server_mode.*` 埠來放 UI——它的頁面是同一個 Vue SPA 的一部分，跑在
client 既有的 `web_port`（預設 `50007`）上，用 hash 路由切換而不是真的另一個伺服器路徑。它呼
叫的 JSON 端點（`/hub/api/*`）則在 `server_mode.proxy_port` 上。`LoadOrCreateConfig` 會防止
`server_mode.proxy_port`/`p2p_port` 跟這個節點
自己的 `web_port`、`proxy_port`、`vllm.port`、`vllm.mooncake_bootstrap_port` 撞埠，衝突時會重設
為上面的預設值。

## 🚀 開啟 Hub 模式

在 `config.json` 把 `server_mode.enabled` 設成 `true`（若沒有這個區塊就照上面補上——
`LoadOrCreateConfig` 會自動幫其餘欄位填入預設值）。不需要其他改動；下次啟動時，節點會在
GPU 規格資料庫（`gpu_database.json`，來源為 [voidful/gpu-info-api](https://github.com/voidful/gpu-info-api)）不存在時自動
下載，初始化 `peers.db`，並啟動上述的額外服務。
