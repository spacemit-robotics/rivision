# Third-party notices

The VideoPipe SDK (`libvpsdk.so`) is distributed with the components below.
This file records **where each component came from, what it is licensed
under, and what is still to be obtained**. It is not a substitute for the
licence text of a component: the text is referenced, and it is shipped when
the upstream project provides it.

> **The release checklist.** A component whose licence text is marked
> *MISSING* below must have its text obtained from SpacemiT before the
> binary is published to a third party. The notice here is honest about the
> gap on purpose: a silently assumed licence is worse than a documented one.

## 1. The components linked or loaded at run time

| Component | Where | Version | Licence | Text shipped |
|---|---|---|---|---|
| ONNX Runtime (SpacemiT build) | `vendor/spacemit-ort/lib` | 1.24.2+a1 | MIT, Copyright (c) 2025 SpacemiT | `vendor/spacemit-ort/LICENSE` |
| SpacemiT NPU provider (`libspacemit_ep.so`) | `vendor/spacemit-ort/lib` | 2.0.2 | Same distribution as the ONNX Runtime above | see `vendor/spacemit-ort/LICENSE` |
| SpacemiT media SDK (`libmpp.so`) | `vendor/spacemit-mpp/lib` | 1.0.0 | **BSD-style, Copyright 2025-2026 SPACEMIT** (declared in the headers); the V2D headers are **Apache-2.0** | **MISSING**: the headers say "can be found in the LICENSE file", and no LICENSE file was provided |
| NPU memory manager (`libspine_tcm.so`) | `vendor/spine-tcm/lib` | 3.0.0 | **Not declared** in the public header or the binary | **MISSING**: ask SpacemiT |
| llama.cpp / ggml (SpacemiT build) | `vendor/spacemit-llama.cpp/lib` | b10046 / ggml 0.16.0 | MIT, Copyright (c) 2023-2026 The ggml authors | `vendor/spacemit-llama.cpp/LICENSE` |

## 2. The components used at build time only

| Component | Where | Version | Licence | Text shipped |
|---|---|---|---|---|
| GoogleTest | `vendor/googletest` | 1.15.2 (trimmed) | BSD-3-Clause, Copyright 2008 Google Inc. | `vendor/googletest/LICENSE` |

## 3. The models: a part of the DEPLOYMENT, not of the library

The models are **not** inside `libvpsdk.so`, and they are not inside the
install tree: they are data that the deployment provides, and the examples
take their path as an argument.  They are nonetheless a **part of a working
deployment**, and this notice is not complete without them.

| What | Where it comes from | Licence |
|---|---|---|
| The detector / classifier / OCR / pose / reid / embedding models | the **SpacemiT model zoo**, optimised for the K3: <https://archive.spacemit.com/spacemit-ai/model_zoo/> (the vision models are under `vision/`, the embeddings under `embed/`, the VLM under `vlm/`) | **per model.** The zoo is a distribution, and each model keeps the licence of its upstream training. It was NOT assumed here: check the entry of the model you redistribute. |
| Chinese CLIP text / vision towers (`cn_clip_*`) and `vocab.txt` | the SpacemiT zoo (`embed/`) for the towers; `vocab.txt` comes with the deployment | the licence of the CLIP checkpoint |
| `fastvlm` (the vision encoder `.onnx`, the text `.gguf` and `config.json`) | the SpacemiT zoo: `vlm/fastvlm-mm-0.5b-q4_1.tar.gz` | the licence of the FastVLM checkpoint |
| `classifier_ppresnet50.onnx` | the deployment (no public URL was verified: the zoo's `vision/resnet/resnet50.q.onnx` is a different model) | the licence of the PaddlePaddle ResNet50 checkpoint |
| `coco.names`, `imagenet_classes.txt` | the label files of the datasets above | the licence of the dataset (COCO, ImageNet) |

**What the SDK ships instead of the models**: the text assets of the tree
(the labels and the CLIP vocabulary, a few KB) and the classifier, which has
no public URL.  Every other weight is fetched by `scripts/fetch_models.sh`
from the zoo, and the deployment decides where it puts it.

**The rule for a redistribution**: a package that includes the models must
carry the licence of every model it includes, exactly as it carries the ones
of `vendor/`.  The SDK's own notice cannot promise anything for a weight file
that it does not ship.

## 4. What is NOT part of the package

- **The models** (see §3): they are the artefacts of a training, they have
  their own licence, and they are distributed by the SpacemiT model zoo, not
  by this SDK.
- **OpenCV**: it is a dependency of the deployment (the board has
  `/opt/opencv-spacemit`), and it is not shipped with the SDK.
- **The binaries of the vendor**: they are provisioned by the deployment
  together with the board image. They are listed above because the SDK
  loads them at run time, and a redistributor of the whole tree must carry
  their notices.

## 5. The redistribution of the whole tree

When the source tree itself (and not only the installed SDK) is handed to a
third party, the notices above travel with it:

- the licence texts that are present are in the `vendor/` subdirectories;
- the two entries marked *MISSING* must be resolved with SpacemiT first;
- the llama.cpp tree also carries the licence of the ggml authors, which is
  the MIT text in `vendor/spacemit-llama.cpp/LICENSE`.
