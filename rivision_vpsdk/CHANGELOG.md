# The changelog of the VideoPipe SDK

The format is the one of "Keep a Changelog", and the versions follow
[semantic versioning](https://semver.org/).

The **compatibility promise** of the SDK:

- the **source** compatibility is guaranteed inside a major version: the
  public API does not lose a symbol, does not change the signature of a
  method, and does not change the meaning of a field of a configuration.
- the **binary** compatibility is guaranteed inside a major version: the
  symbols of the namespace `vpsdk` are exported under the tag `VPSDK_1.0`
  (see `cmake/vpsdk.map`), and the ABI of the library is the one of that
  tag.
- everything that is ADDED is additive: a new field of a configuration
  structure has a default that preserves the behaviour of the existing
  applications, and a new method does not change the behaviour of the
  existing ones.

## [Unreleased]

### The release archive leaves the contributor context out

`.gitattributes` marks `AGENTS.md` and `.github/` as `export-ignore`: they
stay in the repository, and `git archive` (the source of a release tarball)
skips them.  A customer gets the build inputs (`cmake/`, `src/`,
`include/`, `models/`, `scripts/`, `vendor/`) and not the contributor notes
or the workflow of the upstream CI, which needs the self hosted runner of
the board anyway.

### The text assets and the classifier are in the tree, the FastVLM has a source, and the models mirror the zoo

The one-command quick start needed a download even for the files that are
worthless to download.  Three small assets now ship in `models/`:

- `embed/vocab.txt` (108 KB, 21128 tokens): the Chinese CLIP tokenizer
  cannot start without it, and the model zoo does **not** publish it
  separately (it has the two towers only), so `--group clip` would have
  fetched 720 MB and left the embedding example broken;
- `vision/resnet/imagenet_classes.txt` (10 KB): the 1000 labels of the
  classifier;
- `vision/yolov8/coco.names` (4 KB) was already there.

`vision/resnet/classifier_ppresnet50.onnx` (98 MB) is kept in the tree as
well: it is the only weight with no verified public URL (the zoo's
`resnet50.q.onnx` is a different model, a torch export with another input
name and one output where this one is a PaddlePaddle export with two).  A
repository that must stay lean can delete it; the examples then say which
file is missing.

**The layout is the one of the zoo.** `models/model_zoo/` mirrors
<https://archive.spacemit.com/spacemit-ai/model_zoo/>: `vision/yolov8/`,
`vision/resnet/`, `embed/`, `vlm/fastvlm/`.  The former `zoo/` became
`model_zoo/vision/resnet/`, `clip/` became `model_zoo/embed/`, `vlm/` became
`model_zoo/vlm/`, and `coco.names` moved next to the detector it is the class
list of.  The manifest records which model a label file belongs to
(`belongs_to`).  The example defaults, the docs and the scripts follow.

The FastVLM is now fetched: `vlm/fastvlm-mm-0.5b-q4_1.tar.gz`
(766 MB, md5 `19e745d9...`) is downloaded once and unpacked into
`models/model_zoo/vlm/fastvlm/` (`fastvlm_vision.f16.onnx`,
`fastvlm-text-0.5B-Q4_1.gguf` and `config.json`).  `models.json` (version 3)
gained an `archives` section and a `location: repository` marker, and
`scripts/fetch_models.sh` unpacks the archives, verifies every member
against the manifest, and reports a missing file of the repository as an
error instead of a deployment gap.

### The examples are the product samples only, and the models are documented

The board harness is removed from the tree: `examples/` now holds the 15
`example_*` samples and nothing else.  The `check_*`, `verify_p*`, `probe_*`
and `diag_*` programs reached internal classes of the engine, needed the
models of the board, and were never installed: a product package must not
present them as the API.  The properties that can be asserted without
hardware (the validation, the lifecycle, the embedding helpers) are covered
by `tests/api` and `tests/unit`, which run in the test suite of the release.

`THIRD_PARTY_NOTICES.md` now documents the **models** as a part of the
deployment: they are not inside the library nor the install tree, they come
from the SpacemiT model zoo (<https://archive.spacemit.com/spacemit-ai/model_zoo/>),
and each one keeps the licence of its upstream training.

### The embedding module is documented

The public surface of the SDK is now **7 headers**: `vpsdk_embedding.h`
joined the six others (`vpsdk.h` includes it).  It is a standalone module for
the two embedding inputs of a search service, and no part of `Pipeline`
depends on it.  The documentation of it follows in this entry, and
`docs/API.md` / `docs/API.zh-CN.md` gain the reference of the types
(`EmbeddingSource`, `EmbeddingProvenance`, `EmbeddingRecord`), of
`TextEmbedder` and of the three free functions
(`to_embedding_record`, `cosine_similarity`, `best_chunk_match`).

`THIRD_PARTY_NOTICES.md` (new) records the provenance and the licence of
every vendored component, including the two whose licence text has **not**
been provided by the vendor yet (`spacemit-mpp`, `spine-tcm`).  It states
them as missing rather than assuming a licence.

### The platform is now riscv64 only, and the build enforces it

The SDK has **one** platform: **riscv64 Linux** (the SpacemiT K3).  The three
vendored binaries — the ONNX Runtime, the NPU provider and the media SDK — are
riscv64, and the product needs all three.

Until now, a build on x86_64 was *possible* (`-DVPSDK_WITH_MPP=OFF
-DVPSDK_WITH_ONNXRUNTIME=OFF`), and that was a trap: it produced a library
that **cannot decode a stream and cannot run a model**, while the zero
warning gate passed and the pure logic tests passed.  A build that succeeds
and produces nothing is worse than a build that fails.

`CMakeLists.txt` now checks `CMAKE_SYSTEM_PROCESSOR` at the **configure
time** and **stops** with an explicit message on another architecture:

```
the target of the sdk is riscv64 (the board of spacemit), and this build
targets x86_64.
```

**The one exception is the static analysis.**  The riscv64 toolchain has no
sanitizer runtime, and the sanitizers take the board's DMA memory away from
the media SDK.  `-DVPSDK_ALLOW_NON_RISCV64=ON` is the **opt-in** that keeps
that door open: it forces the media SDK and the ONNX Runtime off, so the
artefact **cannot be mistaken for a product**.  It is off by default.

The documentation follows: `docs/INTEGRATION.md` §2.3 is now the **board**
build, and the x86 build is no longer presented as a deployment step.

### The outputs of the SDK are now documented

`docs/INTEGRATION.md` §2.5 (new) and `docs/ARCHITECTURE.md` §8.1 (new) answer
a question that was nowhere answered: **what does the SDK actually give me?**

- the **artefact**: one shared library (`libvpsdk.so.1.0.4`), 6 public headers,
  4 CMake package files — **1.9 MB**, 11 files.  The engine travels *inside*
  the `.so`; the examples, the tests and the vendored libraries are **not**
  installed.
- the **runtime libraries**, and where each one comes from.  Every line of
  that table was checked against `/proc/<pid>/maps` on the board — including
  the one that matters most: the process loads the **vendored**
  `libspine_tcm.so.3.0.0`, not the `3.0.1` of the system.
- the **three callback channels** (`on_result`, `on_trigger`,
  `on_demand_result`), the two **pull** channels (`camera_statuses()`,
  `stats()`/`report()`) and the one **data** channel (`push_frame()`).
- and the negative that is worth stating: **the SDK pushes nothing out.**
  No message broker, no socket output, no log shipping.  The results stay in
  your process, in the callbacks you gave.

### The output boundary is now documented as a decision

`docs/ARCHITECTURE.md` §6.2 (new) states, with its reasoning, that the SDK
**does not** and **should not** provide any way of shipping the results out:
no message broker, no socket output, no log shipping, no serialisation format.

The reasoning, in short:

- the **format** is the application's decision (MQTT-JSON? Kafka-Avro?
  a SIP alarm? a log line?), and a format built into the SDK is a decision
  made *for* the application;
- the **delivery semantics** (may it drop? how much? how long may it buffer?)
  are a **product** decision, and the upstream broker node had to hard-code
  them (its own thread, its own queue, its own threshold of 200 frames to
  drop beyond);
- a built-in broker drags its transitive dependencies into every deployment
  that only wanted RTSP and an NPU (that is exactly what the upstream
  dragged in: kafka, the llm runtime, the paddle runtime).

The industry does it the same way: **GStreamer** keeps the protocols in
plugins, **ROS 2** separates the data contract from the transport,
**DeepStream** keeps the metadata in the pipeline and lets the sink decide,
**Ultralytics** hands you `results` and leaves the export to you, and
**FFmpeg** makes the container/transport a *configuration* (`-f`), not a
built-in branch.

The one output the SDK **does** have is the RTSP publish — and its payload
is **video frames**, not structured results.  The media channel stays in the
SDK (it needs the hardware encoder and the DMA); the message channel stays
in the application (it needs the business protocol).

The §6.2 also records the **shape** a future extension would have to take
(a narrow `ResultSink` interface, implemented by the application, adding
**no** dependency to the SDK) and the condition under which it should be
introduced: when a **second** integrator asks for the same thing — not
before.  The reason is that an interface invented in advance is a guessed
one, while an interface invented twice is a *shaped* one.

### `example_sinks`: several outputs, and the measurement that proves the queue

A new example, `examples/example_sinks.cpp`, for the case *"the results must
reach several systems at the same time"*.

It shows the shape that is right and the shape that is wrong, and it
**measures** the difference on the board:

| mode | results/s | detections | lost |
|---|---|---|---|
| through the **bounded queue** | **10** (full rate) | 464 | 53 dropped by the queue |
| **inline** (network on the detection thread) | **5** (half) | 229 | 0 |

The inline mode **halves the detection throughput**: `on_result` runs on the
thread of the detection, and a 200 ms network round trip is a 200 ms stall
of the detection.  The bounded queue is therefore not an optimisation, it is
the **precondition** of a network output.

The example is **dependency free** (the sdk has no json library, no kafka
client and no cereal): the json is written by a small helper that escapes
the strings properly, and the "kafka" sink is a file that stands for the
topic — replacing the body of `KafkaSink::publish()` with a real producer
changes nothing else.

### The output channels, audited against the source code

The question *"can the SDK deliver JSON + Kafka + Text at the same time?"*
was answered by reading the code, not by reading the docs.  Three
**documentation defects** were found and fixed:

1. **`models["yolo"].on_result` did not compile.**  `PipelineConfig::models`
   is a `std::vector<ModelConfig>`, not a map, and `on_result` lives on
   `PipelineConfig` — **not** on `ModelConfig`.  Two places in
   `INTEGRATION.md` showed the wrong shape.
2. **`ModelConfig::on_demand_result` did not exist.**  The callback is
   `PipelineConfig::on_demand_result`.  All **three** callbacks hang on the
   pipeline, and a pipeline has **one** result callback — not one per model.
   Several models are told apart by the `model_id` of the result.
3. **The threading contract was wrong.**  The headers and three documents
   claimed *"the callbacks of two different models are called from two
   different threads"*.  The code says otherwise: `Pipeline::start()`
   creates **exactly one** watcher thread (`vpsdk_pipeline.cpp:2670`) which
   walks the slots of **every** model, so all the results — and the triggers,
   which are evaluated right before — arrive on **that single thread**.
   The **only** callback on another thread is `on_demand_result`, which
   runs on the worker of the episodic model (`vp_on_demand_infer_node.cpp:237`).

The corrected contract is now stated in `vpsdk_types.h`, `API.md`,
`API.zh-CN.md` and `INTEGRATION.md`.

### The output boundary, checked against the upstream itself

`docs/ARCHITECTURE.md` §6.3 (new) answers the question *"one output or
several?"* with the **evidence of the upstream code**, not with an opinion.

`VideoPipe.git` `nodes/broker/` holds **15** broker headers.  They are the
product of **three orthogonal axes**:

- the **serialisation**: `msg` / `json` / `xml` / `cereal` / `embeddings`
- the **transport**: UDP socket / kafka / console / file
- the **payload**: `NORMAL` / `FACE` / `TEXT` / `POSE`

5 x 4 = 20 combinations, 15 classes written.  **Every new downstream system
added a class**: kafka -> `vp_json_kafka_broker_node`, UDP ->
`vp_xml_socket_broker_node`, plates -> `vp_plate_socket_broker_node`,
expressions -> `vp_expr_socket_broker_node`...

And the upstream **already had the right abstraction** — it just expressed it
badly:

```cpp
// the format and the transport are TWO separate virtual functions
virtual void format_msg(const std::shared_ptr<vp_frame_meta>& meta, std::string& msg) = 0;
virtual void broke_msg(const std::string& msg) = 0;
```

The SDK lifts that abstraction to the **surface of the API**: the application
receives an **already formatted** result and writes the few lines that send
it where it wants.  **15 classes -> 0 classes** (plus the application's own
few lines).

And note what the upstream also proves: **several outputs are not the hard
part.**  `vp_split_node` fans a node out to several downstreams, so
json-console + xml-file + kafka can all be attached at once.  **Multiple
outputs is a topology question, and the SDK already answers it** (the
multi-model fan out of §5.3, the `publish_paths` of several RTSP streams).

**So: several outputs are possible and supported; what must not happen is
the SDK *implementing* them.**  Choosing one in the SDK means choosing one of
the upstream's 15 and starting the 16th.

### The message brokers: the complete list

`docs/ARCHITECTURE.md` §6.1 (new) now names **every** broker of the upstream
`video_pipe` that the SDK removed — 7 nodes and 2 infrastructures
(`vp_msg_broker_node`, `vp_json_broker_node`, `vp_xml_broker_node`,
`vp_xml_socket_broker_node`, `vp_udp_broker_node` + `vp_udp_sender`,
`vp_embeddings_broker_node`, `vp_cereal_broker_node`,
`kafka_utils/KafkaProducer` + `vp_log_kafka_writer`, and the cereal archive).

The removal was verified file by file, not by "grep found nothing":
`find src/core -ipath '*broker*'` → 0, `grep -ri kafka src/core` → 0,
`grep -ri cereal src/core` → 0, and the logger of the SDK has two writers
(`vp_logger`, `vp_log_file_writer`) instead of the three of the upstream.

One thing was kept, and the distinction matters: the upstream
`vp_meta_publisher` / `vp_meta_subscriber` are an **in-process** publish /
subscribe (they carry the frames down the node graph) — they are **not** a
message broker.  The engine's graph is built on them.  **The engine has an
in-process publish/subscribe; the SDK exposes no message broker.**

### Removed

- `docs/面向多视频流多模型的性能最优的自适应算力调度管理系统.pptx` — the
  comparison against the specification is a **document about a document**; the
  requirements that survive it are in the code and in `docs/`.

### Documentation

The three reference documents were audited **against the code**, line by line.
The audit found **7 hard errors** (statements that would make an integrator
write wrong code) and a set of numbers that had drifted away from the code.
All of them are fixed.

| document | what was wrong | now |
|---|---|---|
| `docs/INTEGRATION.md` §2.3 | the host build command was **missing `-DVPSDK_WITH_ONNXRUNTIME=OFF`** — the vendored ONNX Runtime is a riscv64 binary, so the configure step failed with "VPSDK_WITH_ONNXRUNTIME is ON but onnxruntime was not found". **Copying the command as written did not work.** | the command matches `.github/workflows/ci.yml`; it configures, builds and runs the 9/9 |
| `docs/INTEGRATION.md` §2.1, §2.4 | the library was named `libvpsdk.so.1.0.0`; the version is **1.0.4** | `libvpsdk.so.1.0.4` |
| `docs/INTEGRATION.md` §7.1 | "11 items passed" — the script runs **12** examples, and the same page said "12" further down | "12 items passed, 0 failed" |
| `docs/INTEGRATION.md` §3.5 | `per_channel_infer_interval_ms` was documented as an unconditional override; it is honoured **only** when `infer_interval_ms > 0` (the adaptive mode, which is the default, ignores it) | the limitation is stated |
| `docs/INTEGRATION.md` §3.7.1 | "the pixels are still shared" — **the opposite of the code**: `vp_frame_meta` deep copies the pixels too | the pixels are deep copied; the memory cost (one full frame per branch) is stated |
| `docs/ARCHITECTURE.md` §5.3 | the same wrong claim about the deep copy | corrected, with the cost of the fan out stated |
| `docs/ARCHITECTURE.md` §8 | the **silent downgrade** of the NPU provider was not mentioned: if `libspacemit_ep.so` is missing, the build only warns and the models run on the **CPU** | the warning is documented, with the check to run after a deployment |
| `docs/API.md`, `docs/API.zh-CN.md` | the exported symbol count was **74** (it is **72**), `DrawMode` was said to have **three** values (it has **four**), and `CameraStatus::channel` was **missing** — the only way to tell which camera a status belongs to | corrected in both languages |

The numbers that had drifted are corrected too: the size of the public
headers (3503 lines, 7 files), the size of the SDK (4920 lines), the
directory tree (`scripts/mkbatch.py` and `models/zoo/` were missing), and
the `diff -r` methodology of §7 (the difference set holds the **modified**
files; the 11 **new** files of the SDK — the cascade, the on demand model,
the software source and decoder — are not in it).

Two things that were **missing** are now documented: `infer_interval_ms`
(the only knob that throttles the **detections** — the triggers do not
throttle, they only filter the callbacks), and the free functions
`vpsdk::version()`, `vpsdk::version_number()` and
`vpsdk::error_code_name()`.

## [1.0.4] - 2026-12-07

The version of the SDK follows the releases again, and it cannot drift anymore.

### Verified on the board (2026-12-08)

The whole release was re-verified on the real hardware (board `10.5.90.70`,
SpacemiT K3, 8 AI cores, CMA 512 MiB, ONNX Runtime 2.0.2 + spacemit EP
2.0.2, 16 RTSP cameras at `10.5.90.121:8554`):

| what | result |
|---|---|
| the build of the board (`-Wall -Wextra`) | **0 warning, 0 error** |
| the unit tests of the board (OpenCV **5.0.0**) | **9/9 passed** |
| the end to end regression of the 12 examples | **12/12 passed** |
| the third party consumer (`find_package(vpsdk 1.0.4)`, link, run) | **passed**, 840 detections carrying an id |
| twelve streams (`cam7`…`cam18`, batch 4) | fill rate **99.8%**, **1** session, CMA steady (446 MiB → 453 MiB) |
| **F-38** (the mislabelled transport header) | **A/B proven**: the old deployment decodes **0 frames** (84 reconnections), the fixed one decodes **263 frames** (1567 detections) against the *same* faulty server |
| **F-34** (the memory manager of the NPU) | the running process loads the **vendored** `libspine_tcm.so.3.0.0`, not the `3.0.1` of the system |
| **F-32/F-33** (the teardown of the NPU) | 3 teardown rounds, exit 0, **no crash** |
| the installed package | **1.6 MB**: the headers, the library, the cmake helpers. **0** test files, **0** google test files, **0** executables |
| the tracking (`example_track_id`) | the ids are **stable** (97.8 % of the detections kept their id), and the three streams of the camera **share** them (345 shared ids) |
| an **idle** on demand model holds **no** NPU core | the **capacity** of the detectors is **10.33/s → 10.33/s** around a borrow: the ratio is **1.00** |

The **platform of the product is the board** (OpenCV **5.0.0**); the x86_64
host (OpenCV 4.6.0) is the auxiliary platform of the fast track of the CI.
**The 9/9 of the board is the release criterion.**

The exported symbol count is **59** on the board and **72** on x86_64.  This
is **not** a broken ABI: the difference is made of the symbols that the
compiler emits **inline** (the copy constructors of the configuration
structures, the reallocation helpers of `std::vector`), and a consumer does
not need the library to export them.  A third party consumer that **copies**
every configuration structure was built and run on the board: it links and
it works.

### Fixed

#### The test of the tensor was a version dependent trap

`test_blob_builder` read the shape of a 4 dimensional tensor with
`Mat::size()`.  That call is **not** portable:

- in OpenCV 4.x, `Mat::size()` is a `MatSize` and its `operator()` asserts
  `dims() <= 2` with a **`CV_DbgAssert`**, which is a **no operation**
  unless the library was built with `_DEBUG`.  The release build of the
  x86_64 host therefore read a **meaningless value** and the test passed
  **by luck**.
- in OpenCV 5.0 (the board), `Mat::size()` is a `MatShape` and its
  `operator()` asserts `dims <= 2` with a **`CV_Assert`**, which is
  **always active**.  The same read threw.

The same line of code therefore **read wrong on one platform and threw on
the other one**.  The test now compares the shape it **means** to compare
(`Mat::shape().vec()` on OpenCV 5, `size[N]` on OpenCV 4), and it passes
**11/11 on the board** and **11/11 on the host**.

**The product code was never affected**: it reads the shapes with the
`size[N]` subscript, which is correct on both versions (audited).

#### The example of the on demand model did not prove that the cores are released

The question that every integrator asks about an episodic model is: *"if the
vlm reserves 4 cores of the 8, do the detectors lose them while the vlm does
not run?"*  The answer is **no** — the reservation is a **priority, not a
lock** — but nothing in the SDK **measured** it: `example_on_demand` printed
the duty cycle of the gate and stopped there.

The example now **measures** it: the **capacity** of the detectors is
measured while the episodic model is idle, and again after a borrow.

The statistic is the **maximum** of several windows, and that is not an
arbitrary choice: a **hold** of the cores would be a **cap** (the throughput
is permanently lower, and it is the maximum that is lower), while the dips
of a real rtsp stream are **noise** (they happen at random times, before
and after the borrow, and they do not lower the maximum).  A single window
cannot tell them apart: it would measure the noise, and the verdict would
be a coin flip.

Measured on the board (2026-12-08): **10.33/s → 10.33/s**, the ratio is
**1.00**.

#### The example of the tracking read its telemetry after the stop

`example_track_id` read the telemetry of the tracking **after**
`Pipeline::stop()`.  The stop **releases the detectors**, and the counters
of the tracking live in them: the telemetry was therefore **always zero**,
and it looked like "the tracking did nothing".

It also divided the matched over `status.detections`, which counts **every
published detection** — and the several streams of one camera publish the
**same** picture, so the detections of the three streams are counted three
times while the tracker saw them once.  The ratio was **3.69** (> 1, and
therefore meaningless).

The example now reads the telemetry **before** the stop, and the
denominator of the stability is the number of the detections that **entered**
the tracker (`matched + created`).  Measured on the board: **97.8 %** of the
detections kept their id.

### Removed

#### `examples/diag_npu_teardown.cpp` and `examples/probe_element_type.cpp`

Two programs that were **diagnostics for the vendor**, not examples, and
that answered questions the integrator does not have.

`diag_npu_teardown` reproduced a crash of the **vendor runtime** at the
teardown of the NPU session.  That crash was a real defect, it was
**fixed** (F-32/F-33), and the program was left behind: it was in no
regression, and no document referenced it.  A reproduction of a fixed bug
is a trap: it looks like a test, and it fails for reasons that have
nothing to do with the code that is under test.

`probe_element_type` answered one question: *does the provider of the NPU
implement `GetElementType` on the tensors it owns?*  That is a question
about the **version of the vendor library**, and the answer is different
for every version of `libspacemit_ep.so`.  The SDK does not expose it as
a choice: the io binding is enabled automatically, and it is disabled
with the environment variable `VP_NO_IO_BINDING` when the deployment
needs the classical path.  The integrator has a switch, not a probe.

#### `docs/PPTX_COMPARISON.md`

A document about the **project**, not about the SDK.  It compares the
implementation with the specification it was built against, and that
comparison is asked **once**, at the acceptance of the project.  For the
integrator it was a table of gaps that are not their problem, sitting in
the middle of the documents that are.  The two facts it carried that
*are* the integrator's business — the twelve streams and the CMA
constraint — are in `docs/INTEGRATION.md` §6.3 and in
`docs/RELEASE_READINESS.md` §2.

#### The measured results, the history of the CI, and the narratives of the defects

`docs/ARCHITECTURE.md` carried three long sections that did not belong to
an **architecture** document:

- the **narrative of every defect** (the eleven defects `F-31`…`F-38` and
  the three of the cascade and of the on demand model): the root cause of
  each of them is written, line by line, in the **comments of the source**,
  and the history of the fixes is what a **changelog** is for.  The two
  defects that have a **deployment consequence** (the memory manager of the
  NPU, the mislabelled transport header) are kept, as a table, with what
  the integrator has to check.
- the **design of the CI**: the reasoning is in the comments of
  `.github/workflows/ci.yml`, and its history is in this changelog.
- the **measured results of the board**: they are **measurements**, and
  they go stale.  The ones that are **deployment constraints** (the batch
  of the twelve streams, the CMA of the twelve streams and of the twelve
  streams with the push, the six broken H.264 streams) moved to
  `docs/INTEGRATION.md` §6.3, where the integrator reads them; the rest
  are in `docs/RELEASE_READINESS.md` §1.8 and in this changelog.

`docs/ARCHITECTURE.md` went from **798** lines to **318**, and it now holds
the **architecture** and the **design decisions**, and nothing else.

The **pptx itself stays** in `docs/`: it is the requirement the SDK was
built against, and it is the reference when someone asks "was this
delivered".

#### The dead code of the copied engine

The tree of the engine was copied into `src/core` and then pruned of the
nodes that the integrator does not need (the brokers, the VLM, the face
gallery, the secondary infer, the placeholder).  The pruning was done by
feature, and the **files that the remaining features did not use were left
behind**: they were compiled on every build and they were never
instantiated.

The audit was made by resolving the reference graph of every class of the
core: a file is dead when nothing outside of the file itself names it.
It found two isolated islands, and both were removed:

- the chain of the yolov8 detector (`vp_yolov8_detector_node` and its two
  derived classes `vp_async_yolov8_detector_node` and
  `vp_throttled_yolov8_detector_node`), with the base classes that only
  it used (`vp_primary_infer_node` and `vp_infer_node`).  The SDK detects
  with `vp_batch_infer_node`, which derives from `vp_node` and has its
  own instrumentation of the phases.  The chain was the last consumer of
  `vp_infer_node`, whose destructor held a fix of the model registry that
  the chain alone benefited from.
- the CPU osd (`vp_osd_node`) and the three helpers that only it used
  (`vp_mask_contour`, `vp_sub_target_gallery` and `vp_osd_gallery`).  The
  SDK draws with `vp_hw_osd_device_node`, which derives from
  `vp_target_osd_node` and overrides the drawing entirely.
- the destination node of the engine (`vp_app_des_node`): the SDK
  delivers the results with the detection slot and the `on_result`
  callback of the configuration, never with that node.

**The public ABI is NOT affected**: the 72 exported symbols of the
namespace `vpsdk` are exactly the same before and after the removal (the
removed classes were internal, the visibility of the library is hidden).

#### The temporary artefacts of the tree

The build trees, the runtime logs and the models that were superseded were
removed from the working copy.  The tree went from 777 MB to 168 MB.

#### `docs/PPTX_COMPARISON.md`

The comparison with the specification (the pptx) is a **document about the
project**, not a document about the SDK.  It answers "how does the
implementation compare to the requirements we were given", and that
question is asked **once**, at the acceptance of the project.

For the integrator, it was noise: a table of gaps that are not their
problem, in the middle of the documents that are.  The two facts it
carried that ARE the integrator's business — the twelve streams and the
CMA constraint — are in `docs/INTEGRATION.md` §6.3 and in
`docs/RELEASE_READINESS.md` §2.

The **pptx itself stays** in `docs/`: it is the requirement the SDK was
built against, and it is the reference when someone asks "was this
delivered".

#### `docs/CI_REVIEW.md`

The design of the CI was a standalone document, and it said the same
thing as the header of the CI workflow and as the build section of the
architecture.  Two places that say the same thing drift, and they had
already drifted (the counts of the sources were wrong in all of them).
Its content is now the section 8.1 of `docs/ARCHITECTURE.md`, next to
the build it describes.

#### The `verify_p*` examples

The six `verify_p*` programs were executables that asserted the
CONTRACTS of the public api (the build time validation, the timestamps,
the life cycle, the isolation of the pipelines, the reader thread, the
track ids).  They were neither examples nor unit tests: they lived in
`examples/` but they were not in the list of the examples, they needed
the board and the network to run, and they were never part of the fast
track of the CI.

The contracts they assert are the contracts of the PUBLIC API, and the
public api is what the integrator depends on.  They are now what they
should have been from the start: **unit tests**, in `tests/api/`, that
run on every push, with no hardware and no network.

The board keeps the coverage it had: the examples that need the board
still run on the board.

### Added

#### `examples/example_track_id.cpp`

The ids of the objects were **important** and they were **invisible**.

`Detection::track_id` existed, `ModelConfig::enable_tracking` existed, the
tracker was unit-tested, and yet no example used them: an integrator had
to read the header of the configuration to find out how to turn the
tracking on, and nothing showed them the property that makes the feature
worth its cost — that **the several streams of ONE camera share their
ids**.

That property is the one that is easy to get wrong.  A tracker keyed by
the *channel* gives a different id to each stream, and a person seen by
three streams is counted **three times**.  The tracker of the SDK is keyed
by the **source camera**, and the branch of the fan-out stamps that source
camera on every frame.  The example publishes three streams of one camera
and **checks** that their ids overlap; it also reports the stability of
the ids (`track_matched / (track_matched + track_created)`) from the telemetry of the
`CameraStatus`.

The example is in the board regression.

#### `AGENTS.md`

The context of the SDK for the assistants.  The public API is small but
the **constraints** are not obvious from the headers: the batch is a
property of the model file, a stopped pipeline is dead, the callbacks run
on the threads of the pipeline, the tracker is keyed by the source camera.
An assistant that only reads the headers gets those wrong.

It is one file, in the format that the coding agents read by convention,
and it is the only contributor context of the tree.

#### `scripts/mkbatch.py`

The conversion of a model to a fixed batch is a **deployment step** and
the SDK documents it, but the script was only in the upstream engine: the
integrator was told to run a tool that the SDK did not ship.  The script
is now in `scripts/`, and the architecture document gives the command.

### Fixed

#### The mislabelled transport header killed the stream (F-38)

Some cameras answer the SETUP of a TCP transport with

```
Transport: RTP/AVP;unicast;interleaved=0-1
```

`RTP/AVP` instead of `RTP/AVP/TCP`, but the `interleaved=0-1` says that
the packets ARE interleaved in the RTSP connection.  It violates RFC 2326,
and the cameras of a board do it.

The client classified the transport **by its name**: `RTP/AVP` meant UDP.
It therefore read **raw** RTP over the TCP socket while the server sent
**interleaved** frames, and the reader never found a frame.  The stream
died.

The classification now uses the **parameter** instead of the name: a
transport header that carries `interleaved=` IS a TCP transport, whatever
it is written as.  A real UDP header (without `interleaved=`) still takes
the UDP branch, and the behaviour of the cameras that answer correctly is
unchanged.

Four unit tests cover it.

#### The counts of the sources in the documents

`docs/RELEASE_READINESS.md`, `README.zh-CN.md`, the header of the CI
workflow and the design of the CI (now in `.github/workflows/ci.yml`)
claimed that the x86 build compiles 64 of the 72 sources of the core and
that the board compiles the 8 that need the hardware.  The real numbers
were 64 and 8 for a core that had 72 sources; they are now 52 and 9 for
a core that has 61 sources (the pruning removed 9 of them and the two
islands removed 2 more).

#### The claim of the exactness of the diff with the upstream

`docs/ARCHITECTURE.md` said that the comparison of the copy with the
original reports "only the two files that were deliberately modified".
It reports **61**: the copy carries the fixes of the defects of the
engine and the SDK specific adaptations, and the claim understated the
divergence.  It is now the enumeration of the divergence, which is what
makes the defects of the engine provable.

### Fixed

#### The version of the SDK did not follow the releases (P0)

The version lived in THREE places (the header of the version, the
`project()` of the cmake, and the changelog), and they were maintained BY
HAND.  They DRIFTED: four tags were published (v1.0.0 ... v1.0.3) while
the header and the cmake still said 1.0.0, and the changelog had no entry
for three of the releases.

The consequences were real and observable:

- a third party that printed the version could not tell the builds apart
  (every build said "1.0.0"), which is fatal for the triage of a field
  issue;
- `find_package(vpsdk 1.0.3)` FAILED, because the version of the package
  comes from `project()`;
- the changelog of the published releases was missing.

The version is now consistent, and the changelog has an entry for every
published release.

### Added

#### The gate that makes the drift impossible to publish

The `build` job of the CI now checks that the version of the cmake, the
string of the version header, the three numbers of the version header,
the entry of the changelog and the tag of the git all agree.

The check of the tag only applies to a build of a tag: a build of a
branch (a pull request) has no tag, and it is not an error.

The gate was tested with INJECTED drifts: a patch number that does not
match the string, and a string that does not match the cmake.  Both are
caught.

The root cause of the defect was not "someone forgot to bump the
version": it was that the version had THREE hand-maintained sources of
truth.  The gate is what fixes the cause and not the symptom.

#### `docs/RELEASE_READINESS.md`

The audit of the release readiness of the SDK, with the evidence of every
verdict: the ABI, the memory safety, the thread safety, the quality
gates, the installability (a third party that consumes the installed
package is built and run), the stability, and the twelve streams of the
specification.

## [1.0.3] - 2026-12-07

The twelve streams of the specification, measured on the board.

### Added

#### The measurement of the twelve streams

The specification promises "multiple video streams (maximum = 12)", and
the evidence of the SDK stopped at four cameras.  Twelve RTSP streams
(`cam7`...`cam18`) were measured on the board, sharing ONE model and ONE
session:

| batch | fill rate | throughput | CMA | mounted |
|---|---|---|---|---|
| 1 (padded) | 99.0% (fake) | 38 img/s | 111 MiB, falls to 0 | 10/12 |
| **4** | **100.0%** | **80 img/s** | **171 MiB, flat** | **12/12** |
| 8 | 99.1% | 82 img/s | 154 MiB | 12/12 |
| 12 | 98.4% | 60 img/s | **0 kB (exhausted)** | 10/12 |

The batch of 4 is the optimum.  The batch of 12 is the WORST: it needs
twelve input buffers, and the CMA of the board is the constraint.

#### The flag `--publish` of `example_multi_camera`

The relay of every camera is now behind a flag, because it doubles the
DMA pressure of a measurement of twelve cameras.  The flag is ON in the
regression: the relay is a real path of the pipeline.

### Fixed

#### The version of the SDK did not follow the releases

The version lived in three places (the header of the version, the
`project()` of the cmake, and the changelog), and they were maintained by
hand.  They DRIFTED: four tags were published while the header and the
cmake still said 1.0.0, and the changelog had no entry for three of the
releases.

The consequences were real: a third party could not tell the builds
apart, and `find_package(vpsdk 1.0.3)` FAILED.

The version is now 1.0.3 everywhere, and a gate of the CI makes the drift
impossible to publish: the header, the cmake, the tag and the changelog
must agree.

## [1.0.2] - 2026-12-07

The dead code is gone, the build works offline, and the specification is
compared with the implementation.

### Removed

#### The kafka producer and the kafka log writer

They were never compiled: the macro `VP_WITH_KAFKA` does not appear ONCE
in the cmake, so the whole chain was excluded from every build since it
was copied from the engine.

The architecture document already claimed that the broker layer and its
transitive dependencies were removed when the engine was copied.  The
claim was true for the llm and the paddle runtimes, and FALSE for the
kafka: the code was still there.  It is now gone, and the claim is true.

The SDK does not need a message broker: it publishes over RTSP and it
reports through the callbacks.

#### The unused package files of the vendored memory manager

The library is found by `find_library`, not by a cmake package, and the
header was never included: the SDK loads the manager with `dlopen`.

#### `scripts/fetch_googletest.sh`

The script cloned the framework from github, and that does not work:
github was unreachable for 132 s from the very machine that builds the
SDK.  A build that needs the network to fetch its own test framework is
a build that breaks the day the network is down, and the board runner
has NO network at all.

The framework is now VENDORED in the tree, trimmed to what the SDK uses
(the gtest, and NOT the gmock: the SDK has no mock).  It went from 2.5 MB
and 157 files to 1.1 MB and 44 files.  The version is pinned (v1.15.2) and
the notice of the BSD-3 licence is kept, as its redistribution requires.

**The build of the SDK now works OFFLINE**: the CI has no step that
fetches anything.

### Changed

#### The design of the CI is now in `.github/workflows/ci.yml`

It was the audit report of a defect that is FIXED, and it described the
state of the CI as it was BEFORE the fix (it said that the board job
never proved anything, which was true then and is false today).

It is now the design: why there are two tracks, why they cannot be merged
(the board is one machine of the lab, and the sanitizers do not exist for
riscv64), what each gate does, and what the known trade-offs are.

> **In v1.0.4** the standalone `docs/CI_REVIEW.md` was removed and its
> content was merged into the file of the workflow: the CI is one
> aspect of the build, and the build is one section of the architecture.
> The two files said the same thing in two places, and two places drift.

### Added

#### `docs/PPTX_COMPARISON.md`

The comparison with the specification (the adaptive scheduling system of
the pptx), item by item.  The four problems of the specification are all
solved, and the implementation goes FURTHER in one place: the
specification assumes that using all the cores is the optimum, and the
measurement on the board shows the opposite (a batch of 5 pictures takes
57 ms on 8 cores and 33 ms on 2 cores: the cores that are not fed are
spinning), which is why `max_cores` is an ACCELERATION and not a throttle.

## [1.0.1] - 2026-12-07

The board job of the CI was silently proving nothing.

### Fixed

#### The board job of the CI

The job of the board did a single checkout:

- the binaries of the vendor (mpp, onnxruntime, the memory manager) and
  the models are NOT in the repository: they are the deployment artefacts
  of riscv64;
- the cmake therefore failed on the configuration (the media sdk is a
  `FATAL_ERROR`, it does not degrade);
- the failure was swallowed by `continue-on-error: true`;
- **the CI showed GREEN, and the board had never proven anything.**

The job now has an explicit deployment step (the binaries come from the
board, the source from the PR), and it builds ONCE under `-Wall -Wextra`
with a zero warning gate.  The output of the build is captured with
`set -o pipefail`: it used to be built twice, the second time with
`--clean-first -j1`, and the gate only read the second output.

The job is allowed to fail (the board is often not there), but the
"nothing was proven" MUST be visible: the job reports it explicitly.

#### The gates of the CI

- the zero warning gate counts the `warning:` of the log, and it does not
  only look at the exit code (a warning does not fail a build);
- a second gate forbids the SUPPRESSION of the warnings, and it checks
  the SOURCE and not only the log: a `-Wno-xxx` of a file that this
  build does not compile is invisible in the log, and it silently
  disables the first gate;
- the unit tests are run ONCE (they used to be run twice, the second time
  with `|| true`, which never fails).

### Added

#### The Chinese documentation

`README.zh-CN.md`, `docs/API.zh-CN.md` and `CHANGELOG.zh-CN.md` are
complete versions of the English ones, with bi-directional links.

## [1.0.0] - 2026-12-07

The first release that is ready for a production deployment.

### Added

#### The zero warning build

The whole SDK builds with `-Wall -Wextra` and produces **zero warning** on
the host (x86_64) and on the target (riscv64, SpacemiT K3).  The gate is
in `.github/workflows/ci.yml`, and it is a gate and not a report: a warning
is a failure of the build.

No warning is suppressed: the flags `-w` and `-Wno-*` are not used
anywhere in the build.

#### The host build (S1)

The media SDK of the board is not needed to build the SDK any more:

- `VPSDK_WITH_MPP=OFF` builds the SDK without the media SDK at all.
- `vp_software_src_node` replaces the hardware decoder: it decodes the
  RTSP streams on the host.
- `vp_software_des_node` replaces the hardware encoder.
- `vp_media_decoder` decodes a stream into pictures on the host.

That build is the one that runs the unit tests, the sanitizers and the
continuous integration, on an ordinary x86 machine, with no board and no
camera.

#### The unit tests (S2)

128 tests in 7 executables, built on GoogleTest and driven by CTest:

| suite | what it covers |
|---|---|
| `unit.test_media_nal` | the annex B units, the split, the key frames, the parameter sets, the AVCC |
| `unit.test_rtsp_message` | the URLs, the requests, the responses, the transport header, the SDP |
| `unit.test_lean_tracker` | the ids of the objects, the stability, the expiration, the fan-out |
| `unit.test_blob_builder` | the bit for bit identity with `cv::dnn::blobFromImages` |
| `unit.test_utils` | the format of the strings, the padding, the base64 |
| `unit.test_sync_primitives` | the bounded queue, the gate, the semaphore |
| `api.test_api_validation` | the contract of the public API with the application |
| `api.abi_visibility` | the governance of the exported symbols |

#### The continuous integration (S3, S4, S5)

`.github/workflows/ci.yml` has four jobs:

- `build`: the host build, with the **zero warning gate**.
- `unit`: the CTest registry.
- `sanitizer`: the address and the undefined behaviour sanitizers, with
  the detection of the leaks (`detect_leaks=1:abort_on_error=1`).
- `board`: a self-hosted runner that runs the full regression of the
  examples on the physical board (`scripts/run_examples_regression.sh`).

#### The governance of the symbols (4.1)

- the library is built with `-fvisibility=hidden`.
- the public API is annotated with `VPSDK_API` (`vpsdk/vpsdk_export.h`).
- the version script `cmake/vpsdk.map` exports the namespace `vpsdk` and
  nothing else: it is the backstop, and it is the authority on what the
  ABI of the library is.

The measured effect: the library exported **1725** symbols before, and
**74** after.  The 1675 symbols of the internal engine (the node graph,
  the dma buffers, the sessions of the NPU, the RTSP server) are no longer
  part of the ABI, and they no longer collide with the symbols of the
  other libraries of the process.

#### The taxonomy of the errors (4.1)

`vpsdk::Error` carries a `vpsdk::ErrorCode` in addition to its message:
the message is for the human, and the code is for the program.

```cpp
    try {
        pipeline.start();
    }
    catch (const vpsdk::Error& error) {
        if (error.code() == vpsdk::ErrorCode::HardwareUnavailable) {
            // the board is busy: a retry makes sense
        }
        else if (error.code() == vpsdk::ErrorCode::InvalidConfiguration) {
            // the deployment is wrong: a retry does not help
        }
    }
```

The codes are: `Unknown`, `InvalidConfiguration`, `HardwareUnavailable`,
`ModelLoadFailed`, `InvalidState`, `InvalidArgument`, `ResourceExhausted`,
`Timeout` and `NotRunning`.

The change is **additive**: an application that catches `vpsdk::Error` (or
`std::runtime_error`) and reads the message behaves exactly as before.

#### The thread safety contracts (4.1)

Every method of `vpsdk::Pipeline` carries its contract in its
documentation: the readers are thread safe, `push_frame()` and
`run_on_demand_model()` are thread safe and do not block, and the
callbacks must not call the methods that take the locks of the pipeline.

#### The reference of the API (4.4)

`docs/API.md` holds the reference of the public API: every class, every
method, the error codes and the thread safety.

### Fixed

#### The lock scope of the inference (4.3)

`vp_onnx_backend.cpp` held **one** mutex for the whole inference, and the
teardown of the pipeline had to wait for the inference that was in flight.
The pipeline therefore took the duration of one inference to stop, and a
pipeline that was stopped while its NPU was busy appeared to hang.

The backend now uses **two** locks:

- `m_run_mutex` serializes the `session->Run()` calls: a session of the
  ONNX Runtime is not thread safe, and two runs on the same session at the
  same time corrupt its state.
- `mutex` protects the state of the last run (the shape of the input, the
  copy of the data, the shapes of the outputs, the last error), and it is
  **released before** the `session->Run()`.

The order is always the same (the run mutex is the outer one), and the
deadlock is therefore impossible.

#### The credentials of the RTSP URL

`vp_rtsp_url::without_credentials()` used to keep the `user:password@` part
of the URL.  The URL is the request line of the RTSP requests (`OPTIONS`,
`DESCRIBE`, `SETUP`, `PLAY`), and RFC 2326 says that the credentials are
carried by the `Authorization` header, and by nothing else.

The consequence was that the password of the camera was written in the
logs of the servers, and that the digest authentication did not match.

#### The frame rate of the SDP

The `a=framerate:` attribute of the SDP was neither parsed nor generated.
A client that could not guess the rate of the stream paid a startup
buffering delay.

#### The read back of the shapes of the IO binding

The read back of the shapes of the outputs of the IO binding calls
`GetElementType()` on the values of the binding, and the NPU provider of
the board does **not** implement it.  The exception was caught by the
handler of the run, which reported the whole inference as failed: the
frames were lost for nothing.

The read back is now **best effort**: a failure of it is reported once and
the binding is disabled for the rest of the life of the session.  The
classical path is used from then on: it is a little slower (one more copy
of the outputs) but it is provable to be correct.

#### The detection of the codec of the stream

The codec of the stream was converted to the codec of the media SDK and
the result was never compared with the original: a stream whose codec the
hardware decoder does not support was accepted, and the decoder failed
later, in the middle of the stream.

The check is now made before the configuration of the channel, and the
error says which codec is not supported.

#### The overflow of the buffer of the RTSP server

The injection of the parameter sets in `vp_rtsp_server.cpp` used a
`std::vector::insert` on an iterator range, and GCC 13 reported a
`-Wstringop-overflow` on it.  The size is now computed up front, the
exact capacity is reserved, and the copy is a `memcpy` with the exact byte
offsets.

### Changed

- The build no longer requires a riscv64 toolchain for the tests: the host
  build is a supported configuration (see above).
- The library is built with `-fvisibility=hidden`: an internal symbol that
  was exported by accident is no longer exported at all.

### Migration notes

#### From the pre-1.0 builds

There is **no** migration to do: the public API of the 1.0.0 is the public
API that the applications of the pre-1.0 builds used, and the additions
are additive.

Two behaviours changed, and both of them are the fix of a silent failure:

1. a pipeline whose model cannot be loaded now **refuses to start**, and it
   throws a `vpsdk::Error` whose code is `ModelLoadFailed`.  Before, it
   started, it published a stream, and it published **no** detection at
   all.
2. a pipeline that publishes a stream on a machine that has no hardware
   device now **refuses to start**, and it throws a `vpsdk::Error` whose
   code is `HardwareUnavailable`.  Before, it started and published
   nothing.

An application that builds its configuration from a file must therefore
handle the two exceptions.  The other methods keep their behaviour.

#### The new configuration fields

Every new field of a configuration structure has a default that preserves
the behaviour of the existing applications:

| field | default | what it does |
|---|---|---|
| `CameraConfig::model_ids` | empty | the other models that the camera watches |
| `CameraConfig::publish_paths` | empty | the additional streams of the camera |
| `ModelConfig::input_model` | empty | the cascade: the model that eats the boxes of another one |
| `ModelConfig::on_demand` | `false` | the episodic model: it runs only when the application asks for it |
| `ModelConfig::enable_tracking` | `false` | the ids of the objects |
| `OsdConfig::show_track_id` | `true` | the id in the label of the box |

[1.0.0]: https://github.com/spacemit/video_pipe_sdk/releases/tag/v1.0.0
