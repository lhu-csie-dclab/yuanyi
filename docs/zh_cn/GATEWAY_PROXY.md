# OpenAI API 网关与 Local-First 代理分发器手册 (简体中文)

本文档详细说明 [`proxy.go`](file:///c:/Users/chich/Documents/vllm/mooncake2.0-client%20-%2020260818/proxy.go) 的核心运作机制与 OpenAI 网关。

> [!NOTE]
> 本机是否处理请求现在取决于 `localBusy`（`atomic.Bool` + `CompareAndSwap`）这个并发感知的本机
> 名额，而不只是本机是否健康：单一请求仍走本机快速路径，但并发的第二笔请求会直接分派给远端
> Peer。完整英文版：[`docs/GATEWAY_PROXY.md`](../GATEWAY_PROXY.md)。

> [!NOTE]
> 旧版节点（2026-11-25 之前）会丢失 Qwen3 的工具调用，客户端看到空白回复。客户端所连接的节点会在
> Mode 1 下自动还原（`tool_call_repair.go`）；Mode 2 与 Hub 没有这项处理。

---

## 🎬 视频、语音、图片端点（`media_proxy.go`）

`/v1/videos`、`/v1/audio/*`、`/v1/images/*` 会原样转发给引擎（方法、表单上传、二进制响应都不变），模型必须以 `--omni` 启动。

- **节点网关（`:50006`）**：固定由本机引擎处理，不会分派给其他节点。引擎未启动时返回 `503`。
- **Hub 网关（`:50008`）**：自动挑选能处理的节点。视频任务只存在于创建它的引擎里，所以查询、下载、删除都会送回同一台；Hub 重启后会逐一询问节点直到找到。
- 只跑视频、语音或图片模型的节点收到对话请求时，会转由其他节点处理。
- 视频列表（`GET /v1/videos`）与自定义声音（`/v1/audio/voices`）各节点不同，Hub 不提供（`501`）。
- 节点也要更新到此版本，才能处理 Hub 派来超过 60 秒的请求。
- 与对话端点相同，网关本身没有身份验证；`Authorization` 标头会转交给引擎。
