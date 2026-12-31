# OpenAI API Gateway & Local-First Proxy Dispatcher

This document details the architecture and operational modes of the OpenAI-compatible API Gateway implemented in [`proxy.go`](file:///c:/Users/chich/Documents/vllm/mooncake2.0-client%20-%2020260818/proxy.go).

---

## 🔀 Overview

The Local Dispatcher operates on port `50006` (`proxy_port`). It acts as a smart gateway, supporting Local-First transparent SSE passthrough, atomic health status checks, and multi-stage P/D disaggregated scheduling.

```
API Client (aiperf / OpenAI SDK)
       │
       ▼
LocalDispatcher (proxy.go :50006)
       │
       ├─► 1. Check vLLM-Omni Readiness (atomic.Bool)
       │
       ├─► 2. Local vLLM-Omni (127.0.0.1:8100)
       │       - Zero-Buffer SSE Passthrough (http.Flusher)
       │       - Instant 0ms response
       │
       └─► 3. P2P Swarm Backup (If Local Unready/Busy)
               - Round-Robin fallback over libp2p
```

---

## 🚀 Key Dispatcher Features

### 1. vLLM-Omni Health Check & Readiness State (`startVLLMHealthChecker`)
- Scrapes `http://127.0.0.1:8100/health` every 5 seconds.
- Sets `vllmReady` (`atomic.Bool`) to `true` when vLLM-Omni responds with `200 OK`.
- Silently suppresses log warnings during initial 15-30 second vLLM-Omni model loading.

### 2. Transparent Zero-Buffer SSE Passthrough (`proxyToLocalVLLMDirect`)
- Forwards HTTP POST requests directly to `http://127.0.0.1:8100/v1/chat/completions`.
- Streams response chunks dynamically using a 4096-byte rolling buffer and `flusher.Flush()`.
- Supports `stream: true` (Server-Sent Events) and `stream: false` (JSON) with zero latency.

### 3. Concurrency-Aware Local Slot (`localBusy`)
- An `atomic.Bool` reserved via `CompareAndSwap` before a request is allowed to use the local
  GPU, and released once that request finishes (success or failure).
- A single request still takes the fast local path. A second request arriving while the first
  is still in flight finds the slot already taken and is dispatched to a P2P peer instead of
  queueing behind it — the decision is **local availability**, not just local health.

### 4. Lost Tool Calls From Older Peers (`tool_call_repair.go`)
- Peers started before 2026-11-25 use the wrong tool parser for Qwen3: they drop the tool call when
  streaming (the client sees an empty reply) and leave it as raw `<tool_call>` text otherwise.
- For chat requests with `tools` and an automatic `tool_choice`, the gateway asks the peer for
  `logprobs` and `return_token_ids`, rebuilds the call from them, and removes both from the reply.
  Text still streams live, and calls the peer did parse are left alone.
- Applies in Mode 1 on the node the client connects to. Mode 2 and the Hub do not do this.

---

## ⚙️ Scheduling Modes

### Mode 1: Local-First & PD-Together Hybrid Mode (`IsPDTogether == true`)
1. **Primary**: Routes to local GPU (`127.0.0.1:8100`), but only if the local slot
   (`localBusy`) is currently free.
2. **Backup**: If local vLLM-Omni is unready, currently busy with another request, or fails,
   selects remote P2P peers via Round-Robin (`streamToPeer`).

### Mode 2: Disaggregated Prefill/Decode Mode (`IsPDTogether == false`)
1. **Stage 1 (Prefill)**: Constructs request with `max_tokens: 1`, sending to designated Prefill node for KV cache precomputation.
2. **Stage 2 (Decode)**: Sends decode request referencing precomputed KV cache to designated Decode node.

---

## 🌐 Mooncake KV Tunnel (`/mooncake_kv/`)
Proxies low-level KV cache transfers between nodes over `/mooncake_kv/{peer_id}/{port}` endpoints.

---

## 🎬 Video, Speech and Image Endpoints (`media_proxy.go`)

`/v1/videos`, `/v1/audio/*` and `/v1/images/*` are forwarded to the engine unchanged (method, form
upload, binary response), except that the FastWan video model gets unusable sizes and lengths corrected
(see [`VIDEO_MODEL.md`](VIDEO_MODEL.md)). They need a model started with `--omni`.

```
curl -F prompt="a cat" http://localhost:50006/v1/videos                    # returns an id
curl http://localhost:50006/v1/videos/<id>                                 # status
curl -o out.mp4 http://localhost:50006/v1/videos/<id>/content              # download
```

- **Node gateway (`:50006`)**: always uses this node's own engine, never a peer. Returns `503` when
  the engine is not running.
- **Hub gateway (`:50008`)**: picks a node that can serve the request. A video job exists only in the
  engine that created it, so the hub sends status, download and delete to that same node. After a hub
  restart it asks each node until it finds the video.
- A node that serves only video, speech or images hands chat requests on to other nodes.
- Not available through the hub (`501`), because each node has its own: listing videos
  (`GET /v1/videos`) and custom voices (`/v1/audio/voices`).
- Nodes must run this version to serve hub requests longer than 60 seconds.
- Like the chat endpoints, these have no authentication of their own. An `Authorization` header is
  passed on to the engine.
