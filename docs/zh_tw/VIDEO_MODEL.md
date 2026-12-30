# 8 GB 顯卡文字生成影片（FastWan 1.3B）

選用功能。模型不包含在映像裡，選了才會下載。僅支援 Linux。

| | |
| :--- | :--- |
| 模型 | [FastVideo/FastWan-QAD-FP8-1.3B](https://huggingface.co/FastVideo/FastWan-QAD-FP8-1.3B)（Apache-2.0） |
| 輸出 | 832x480、81 格、每秒 16 格（5 秒） |
| 顯存 | 8 GB（最高用到 6.4 GB） |
| 主記憶體 | 16 GB 以上（最高用到 14.7 GB），不要同時執行其他模型 |
| 磁碟 | 映像之外需 9.5 GB 可用空間；下載約 29 GB，保留 8.9 GB |
| 速度 | Quadro RTX 4000 每段 5 秒影片約 76 到 88 秒 |

## 在哪裡選

- **新安裝或更新**：執行 `bash install.sh`，選 `1) Install / update`，在 *What should this node serve?* 選 `2) Text-to-video`。
- **已是這個版本**：執行 `bash install.sh`，選 `2) Manage models`，再選 `1) Download a model`，輸入 `FastVideo/FastWan-QAD-FP8-1.3B`。詢問是否設為使用中的模型與是否重新啟動時都回答 `y`。

之後會自動下載並轉換。中途中斷時重選一次即可，完成的部分會保留。要換回文字模型，選 `2) Manage models`、`2) Switch active model`。

## 生成影片

```
curl http://localhost:50006/v1/videos --form-string 'prompt=一隻橘貓坐在窗邊看著外面的雨' \
  -F size=832x480 -F num_frames=81 -F fps=16 -F guidance_scale=1.0      # 回傳 id
curl http://localhost:50006/v1/videos/<id>                             # 等到 completed
curl -o out.mp4 http://localhost:50006/v1/videos/<id>/content
```

Open WebUI 等工具送來的請求常帶有無法使用的尺寸（如 `1080p`）或沒有長度。節點會在送進引擎前補正，只對這個模型生效（`video_defaults.go`）：尺寸不是「寬x高」或像素超過 832x480 時改為 832x480；沒有 `fps` 時用 16；沒有長度，或 `seconds` 換算超過 81 格時，用 81 格。可用的值會保留，明確指定的 `num_frames` 不會被縮短。

## 做法

- `fastwan/build_model.py`：串流下載原始檔並核對 SHA-256，文字編碼器存成 8 位元，其餘存成 16 位元。
- `fastwan/patch_vllm_omni.py`：建置映像時執行，讓 vLLM-Omni 能載入這個文字編碼器。版本不符會停止建置。其他模型不受影響。
- `runner.go`：依檔案認出這個模型，自動加上 `--dtype float16 --enforce-eager --vae-use-tiling --diffusion-offload-config`，不必修改 `config.json`。All-in-One 容器中也不啟動用不到的 Ray，以節省主記憶體。
