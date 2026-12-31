# Text-to-Video on an 8 GB GPU (FastWan 1.3B)

Optional. The model is not part of the image and is downloaded only if you pick it. Linux only.

| | |
| :--- | :--- |
| Model | [FastVideo/FastWan-QAD-FP8-1.3B](https://huggingface.co/FastVideo/FastWan-QAD-FP8-1.3B) (Apache-2.0) |
| Output | 832x480, 81 frames at 16 fps (5 s) |
| GPU memory | 8 GB (6.4 GB peak) |
| Host RAM | 16 GB or more (14.7 GB peak). Do not run another model beside it |
| Disk | 9.5 GB free besides the image; about 29 GB is downloaded, 8.9 GB is kept |
| Speed | 76 to 88 s per 5 s clip on a Quadro RTX 4000 |

## Pick it

- **New install or update**: `bash install.sh`, then `1) Install / update`. At *What should this node
  serve?* choose `2) Text-to-video`.
- **Already on this version**: `bash install.sh`, then `2) Manage models`, `1) Download a model`, and
  enter `FastVideo/FastWan-QAD-FP8-1.3B`. Answer `y` to make it active and `y` to restart.

Download and conversion then run by themselves. If they are interrupted, pick it again: finished parts
are kept. To go back to a text model use `2) Manage models`, `2) Switch active model`.

## Generate

```
curl http://localhost:50006/v1/videos --form-string 'prompt=A red fox runs through fresh snow at dawn' \
  -F size=832x480 -F num_frames=81 -F fps=16 -F guidance_scale=1.0      # returns an id
curl http://localhost:50006/v1/videos/<id>                             # wait for "completed"
curl -o out.mp4 http://localhost:50006/v1/videos/<id>/content
```

Requests from tools such as Open WebUI often carry an unusable size ("1080p") or no length. For this
model only, the node corrects them before they reach the engine (`video_defaults.go`): a size that is
not WIDTHxHEIGHT or has more pixels than 832x480 becomes 832x480, a missing `fps` becomes 16, and a
missing length, or `seconds` beyond 81 frames, becomes 81 frames. Usable values are kept, and an
explicit `num_frames` is never shortened.

## How it fits

- `fastwan/build_model.py` streams the original files, verifies their SHA-256, stores the text encoder
  in 8-bit and the rest in 16-bit.
- `fastwan/patch_vllm_omni.py` runs while the image is built and teaches vLLM-Omni to load that text
  encoder. It stops the build if the vLLM-Omni version does not match. Other models are unaffected.
- `runner.go` recognises the converted model by its files and adds `--dtype float16 --enforce-eager
  --vae-use-tiling --diffusion-offload-config`, so nothing needs changing in `config.json`. In the
  all-in-one container it also skips Ray, which this model does not use, to save RAM.
