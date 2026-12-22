# The models

The SDK itself ships **no weights**: `libvpsdk.so` runs whatever model the
deployment gives it.  The examples do need a few files to be useful, and
this directory makes them runnable in one command.

## The quick start

From the root of the repository (the examples resolve `./models/...`
against the working directory of the process):

```bash
./scripts/fetch_models.sh --group core       # the detector + the labels: 3.4 MB
python3 scripts/mkbatch.py models/model_zoo/vision/yolov8/yolov8n.q.onnx models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx 4
./build/bin/example_single_camera --url rtsp://.../cam1
```

**Why the second command**: the examples default to `yolov8n.q_b4.onnx`, a
**batch 4** model, because the SpacemiT provider does not support a dynamic
batch: the batch is a property of the model FILE, and one file serves the
multi-camera examples.  The model zoo publishes the **batch 1** model
(`yolov8n.q.onnx`), so the batch 4 one is generated once, locally, by
`mkbatch.py` (see the last section).  A pipeline that needs a bigger batch
than the model has still works: it warns and pads the batch, it is just
slower.

`--group core` is what 14 of the 15 examples need.  The other groups are
larger and optional.

## The layout: it mirrors the model zoo

`models/model_zoo/` has the same shape as
<https://archive.spacemit.com/spacemit-ai/model_zoo/>, so a path in the tree
reads like a path in the archive:

```
models/
├── README.md, models.json
└── model_zoo/
    ├── vision/
    │   ├── yolov8/   yolov8n.q.onnx, coco.names
    │   └── resnet/   classifier_ppresnet50.onnx, imagenet_classes.txt
    ├── embed/        cn_clip_text.onnx, cn_clip_vision.onnx, vocab.txt
    └── vlm/fastvlm/  fastvlm_vision.f16.onnx, fastvlm-text-0.5B-Q4_1.gguf, config.json
```

The labels live **next to the model they belong to** (`coco.names` is the
class list of YOLOv8n, `imagenet_classes.txt` the one of the classifier, the
`vocab.txt` the tokenizer of the CLIP text tower): the manifest records that
with `belongs_to`.

## What is in the repository, and what is fetched

Two kinds of files are kept in the tree.

**The text assets** (a few KB each), because an example cannot even start
without them and they are worthless to a downloader:

- `vision/yolov8/coco.names` (4 KB): the 80 labels of COCO;
- `vision/resnet/imagenet_classes.txt` (10 KB): the 1000 labels of ImageNet;
- `embed/vocab.txt` (108 KB, 21128 tokens): the vocabulary of the Chinese
  CLIP tokenizer.  It is the one file of the embedding example that the zoo
  does **not** publish on its own (it only has the two towers), so a user
  who runs `--group clip` would otherwise get two towers and a tokenizer
  that refuses to start;
- this README and the manifest.

**The classifier** `vision/resnet/classifier_ppresnet50.onnx` (98 MB) is the
one weight in the tree, because there is no verified public URL for it: the zoo
publishes a *different* model (`vision/resnet/resnet50.q.onnx`, 25 MB, a
torch export with the input `input_0` and one output, where this one is a
PaddlePaddle export with the input `image` and two outputs).  Shipping it is
what makes the cascade and on-demand examples runnable out of the box; if
the repository must stay lean, delete it and the examples will say which
file is missing.

Everything else is fetched, and `models/` is ignored by git (except the
files above).  A weight file is a large artefact of a training, it has its
own licence, and it does not belong in a repository.

## The manifest: `models.json`

The manifest lists every file that the examples use, grouped by feature, so
that a user who needs only the detection does not download the VLM.  Each
entry records the path, the group, the source URL, the size and the md5 (when
the archive publishes one), and `location: repository` when the file is part
of the tree.

| group | what it is | approximate size |
|---|---|---|
| `core` | the YOLOv8n detector + the labels of COCO | 3.4 MB |
| `classifier` | the ResNet50 classifier of the cascade and on-demand examples | 98 MB |
| `clip` | the Chinese CLIP text and vision towers (the vocabulary is in the tree) | 720 MB |
| `vlm` | the FastVLM vision encoder and text decoder (one 766 MB archive) | 1.1 GB |

## Where the models come from

The models are distributed by the **SpacemiT model zoo**, optimised for the
K3: <https://archive.spacemit.com/spacemit-ai/model_zoo/>.

- the detectors and the classifiers: under `vision/`;
- the CLIP towers: under `embed/` (`cn_clip_text.onnx`, `cn_clip_vision.onnx`);
- the VLM: under `vlm/`.  The FastVLM is published as one archive,
  `fastvlm-mm-0.5b-q4_1.tar.gz` (766 MB), that holds the vision encoder
  (`fastvlm_vision.f16.onnx`), the text decoder (`fastvlm-text-0.5B-Q4_1.gguf`)
  and a `config.json` that names them.  The script downloads the archive once
  and unpacks the three files into `vlm/fastvlm/`.

The tree keeps the path of the zoo for every file, so
`models/model_zoo/embed/cn_clip_text.onnx` is exactly the entry
`embed/cn_clip_text.onnx` of the archive.

Each model keeps the licence of its upstream training.  The SDK does not
grant you one: check the entry of the model you redistribute.  The notices
of the SDK are in `../THIRD_PARTY_NOTICES.md`.

## The script

```bash
./scripts/fetch_models.sh --list            # the groups and their files
./scripts/fetch_models.sh --check           # what is missing, download nothing
./scripts/fetch_models.sh --group core      # fetch one group
./scripts/fetch_models.sh --all             # fetch everything
```

The script verifies the size (and the md5 when it is known) of every file it
downloads, and it never overwrites a file that already matches.

## The batch size

The SpacemiT provider does not support a dynamic batch: the batch is a
property of the model FILE.  `yolov8n.q.onnx` is a batch 1 model; the
examples default to `yolov8n.q_b4.onnx`, and `scripts/mkbatch.py` converts it:

```bash
python3 scripts/mkbatch.py models/model_zoo/vision/yolov8/yolov8n.q.onnx models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx 4
```

A pipeline whose camera count needs a bigger batch than the model has
prints a warning and pads the batch: it works, it is just slower.
