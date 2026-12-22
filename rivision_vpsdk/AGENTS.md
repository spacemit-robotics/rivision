# AGENTS.md — VideoPipe SDK (vpsdk)

The reference of this repository for whoever works in it: the API, the
contracts, the traps, and the measured numbers of the board.

## What this repository is

A **multi-camera, multi-model video inference pipeline** for the SpacemiT K3
board (8 AI cores + NPU). One `vpsdk::Pipeline` runs many cameras and many
models over one NPU session, batching frames so the NPU stays fed.

The SDK is a **frozen copy of the VideoPipe engine** (`src/core`) with a
stable public API (`include/vpsdk/`, 72 exported symbols, ABI tag
`VPSDK_1.0`).

## The one rule that matters most

**`src/core/` is a frozen copy of the VideoPipe engine. It is INTERNAL.**

- Never link against it. Never include its headers.
- Never change it to change behaviour — that is a fork, not an API change.
- The public API is `include/vpsdk/` (72 exported symbols, ABI tag
  `VPSDK_1.0`), and it is the only surface an integrator may depend on.

To answer an API question, read `include/vpsdk/` and `docs/API.md`.
**Do not** read `src/core/` to answer it.

## Read these, in this order

| You need | Read |
|---|---|
| What the API is, exactly | `docs/API.md` |
| How to deploy on the board | `docs/INTEGRATION.md` |
| Why it is built this way | `docs/ARCHITECTURE.md` |
| A working example to copy | `examples/` (15 of them) |

## The contracts

| # | the contract |
|---|---|
| 1 | A bad configuration throws `vpsdk::Error` **when the pipeline is built**. Build it inside a `try`. |
| 2 | A stopped pipeline is **dead**: `start()` throws. Build a new one. |
| 3 | The callbacks run on the **threads of the pipeline**: they must be thread safe, must not block, and must not call the pipeline methods that take its locks. Never destroy the pipeline from a callback. |
| 4 | `Detection` and `FrameResult` are **read-only** after the callback returns. |
| 5 | The batch is a property of the **model file** — the provider has no dynamic batch. `model.batch_size` must match it. |
| 6 | `Detection::track_id` is `-1` unless `model.enable_tracking = true`. `OsdConfig::show_track_id` only controls whether the id is *drawn*. |
| 7 | The **board is the baseline platform** (SpacemiT K3, OpenCV **5.0.0**). The x86_64 host (OpenCV 4.6) is the auxiliary platform of the CI fast track: a result on the host does **not** replace a result on the board. |

## The smallest possible program

```cpp
#include "vpsdk/vpsdk.h"

int main() {
    vpsdk::ModelConfig model;
    model.id = "detector";
    model.model_path = "./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx";
    model.labels_path = "./models/model_zoo/vision/yolov8/coco.names";
    model.input_width  = 640;
    model.input_height = 640;

    vpsdk::CameraConfig camera;
    camera.channel  = 0;
    camera.url      = "rtsp://10.5.90.121:8554/cam2";
    camera.model_id = "detector";          // must name a model above

    vpsdk::PipelineConfig config;
    config.models.push_back(model);
    config.cameras.push_back(camera);
    config.on_result = [](const vpsdk::FrameResult& r) {
        for (const auto& d : r.detections) {
            std::printf("ch=%d %s %.2f\n", r.channel, d.label, d.score);
        }
    };

    vpsdk::Pipeline pipeline(config);   // <-- may THROW vpsdk::Error
    pipeline.start();
    // ... run ...
    pipeline.stop();
}
```

Consume it from another project:

```cmake
find_package(vpsdk 1.0.4 REQUIRED)
target_link_libraries(my_app PRIVATE vpsdk::vpsdk)
```

## The three ways to feed the pipeline

| | How | Use it for |
|---|---|---|
| **Camera** | `camera.url = "rtsp://..."` | the normal case: the SDK decodes |
| **Push** | `camera.url = ""` + `pipeline.push_frame(ch, view)` | the app already has frames |
| **Fan-out** | one camera, several `model_id` | one stream, several models |

A camera with an empty `url` is a **push source** — the app owns the pixels.

```cpp
vpsdk::ImageView view;
view.data = pixels.data(); view.width = w; view.height = h;
view.stride = w * 3; view.pts_us = my_timestamp_in_microseconds;
pipeline.push_frame(0, view);
```

## The three ways to get results out

1. **`config.on_result`** — a callback per frame. The normal way.
2. **`config.on_trigger`** / `TriggerConfig` — events (a person entered),
   with debounce.
3. **`run_on_demand_model(id)`** — an episodic model that runs only when
   asked, and borrows the NPU cores exclusively while it runs.

## The constraints that silently break deployments

**These are the ones that cost real field time. Check them before
debugging anything else.**

### 1. The batch is a property of the MODEL FILE

The SpacemiT provider does **not** support a dynamic batch. The batch is
pinned by the model file, and a blob whose batch does not match is
refused:

```
Got invalid dimensions for input: images ... Got: 1 Expected: 4
```

- `model.batch_size` in the config must match what the model declares.
- The SDK looks for `<name>_b<B>.onnx` when the model itself does not
  declare a batch, and it pads the batch when nothing matches (padding is
  visible as a *fake* fill rate).
- To convert a model: `python3 scripts/mkbatch.py in.onnx out_b12.onnx 12`.

**Measured on the board, 12 cameras, one model:**

| Batch | Fill rate | Throughput | CMA free | Mounted |
|---|---|---|---|---|
| 1 (padded) | 99% *(fake)* | 38 img/s | 111 MiB, **oscillating to 0** | **10/12** |
| **4** | **100%** | **80 img/s** | **171 MiB (flat)** | **12/12** |
| 8 | 99.1% | 82 img/s | 154 MiB | 12/12 |
| 12 | 98.4% | 60 img/s | **0 kB (exhausted)** | **10/12** |

**Batch 4 is the sweet spot.** Batch 12 exhausts the 512 MiB CMA pool.

### 2. Decoding + pushing RTSP doubles the DMA buffers

12 decoders + 12 RTSP encoders exhausts CMA and two cameras fail to
mount (`decoded 0, stream not mounted`). **Measure decode+inference
alone before adding publishing.** The examples only publish when asked.

### 3. Two pipelines on the SAME RTSP url fight over the decoder

The second one reports `the stream was dead` and rebuilds the decoder
every five seconds. Give each pipeline its own camera, or decode once and
fan out with a **push source**.

### 4. A pipeline cannot be restarted

`stop()` releases the nodes, the NPU session and the device buffers.
A stopped pipeline is **dead**: `start()` throws `vpsdk::Error`. A
long-lived on-demand job must **build a new pipeline** each time.

### 5. The model load takes ~10 seconds on the board

A pipeline started and stopped quickly produces nothing — it never
finished loading. Give an on-demand job enough time to produce.

### 6. The CMA is the scarce resource

Every decoder and every encoder takes a share of the 512 MiB of CMA.
Budget it before adding cameras.

### 7. A camera may mislabel its transport header

Some cameras answer the SETUP of a TCP transport with

```
Transport: RTP/AVP;unicast;interleaved=0-1
```

`RTP/AVP` instead of `RTP/AVP/TCP`.  It violates RFC 2326, and it is done
by real boards.  The SDK recognizes it — a transport header that carries
`interleaved=` IS a TCP transport, whatever it is written as.  **Before
v1.0.4 it did not**, and such a camera simply had no stream.

## The contracts you may rely on

### Errors are thrown, not returned

A broken configuration throws `vpsdk::Error` **when the pipeline is
BUILT**, not at the first frame. `vpsdk::Error` derives from
`std::runtime_error`, so `catch (const std::exception&)` still works.

```cpp
try {
    vpsdk::Pipeline pipeline(config);
} catch (const vpsdk::Error& e) {
    e.code();   // vpsdk::ErrorCode
    e.what();
}
```

### The thread-safety contract is explicit

| | |
|---|---|
| `start()` / `stop()` | guarded by the state mutex. `start()` on a running pipeline **does nothing**; `stop()` on a stopped pipeline **does nothing** |
| `start()` vs the others | **NOT safe** — call `start()` before the pipeline is used |
| the READERS (`running()`, `stream_url()`, `camera_statuses()`, `stats()`, `trigger_statuses()`, `report()`, `uptime_ms()`, `on_demand_pending()`) | thread safe, from any thread, at any time, while the pipeline runs |
| `push_frame()` / `run_on_demand_model()` | thread safe, from any thread, and they do **not** block |
| the CALLBACKS | called **from the threads of the pipeline**: they must be thread safe, and they must **not** call the methods that take the pipeline's locks (deadlock) |
| the destructor | **waits for the threads**: never destroy the pipeline from a callback |

Do **not** block in `on_result` either: hand the work to your own queue.
The `FrameResult` and its `Detection`s are **read-only** after the
callback returns.

### `pts_us` is the APPLICATION's timestamp

For a push source it is the timestamp the app set on the `ImageView`, and
it is what the results carry. That is how an app knows the age of a
result.

### `track_id` is stable and shared by the streams of a camera

`Detection::track_id` is `-1` when the tracking is off. The tracking is
turned on **per model**, with `model.enable_tracking = true`
(`OsdConfig::show_track_id` only controls whether the id is *drawn* — it
does NOT turn the tracking off, and it does not turn it on).

When `enable_tracking` is on:

- the same object keeps its id from frame to frame;
- **the several streams of ONE camera share the ids** (the tracker is
  keyed by the *source camera*, not by the channel) — so a count of the
  objects is a count of the OBJECTS, not of the streams. Declare those
  extra streams with `CameraConfig::publish_paths`, never with several
  cameras: several cameras decode the stream several times **and** give
  different ids.

The telemetry is in `CameraStatus`: `tracked_objects`, `track_matched`,
`track_created`, `track_refused`. The ratio
`track_matched / (track_matched + track_created)`
is the **stability** of the ids.

`examples/example_track_id.cpp` demonstrates all of this.

### Stopping a pipeline does not stop the others

Two pipelines that watch the **same model** share one NPU session (that
is the point of the registry). Stopping one of them must not stop the
other. This is guaranteed and tested.

### The ABI is frozen

72 exported symbols, all in `vpsdk::`, under the version tag
`VPSDK_1.0`. **Never link against `src/core/`** — it is an internal
copy of the engine and it changes.

### An idle on demand model holds NO NPU core

`ModelConfig::reserved_cores` is a **priority, not a lock**:

- an episodic model that does not submit any work uses **no** NPU core;
- the detectors keep the **whole** NPU while it is idle — the scheduler
  excludes the reserved models from the weighted allocation and the
  divisor is the **whole** NPU (`total_cores = npu_cores`);
- it takes the cores **exclusively** only while it runs, and gives them
  back when the run is over.

Measured on the board: the **capacity** of the detectors is **10.33/s →
10.33/s** around a borrow, the ratio is **1.00**. `example_on_demand`
measures it on every regression (the statistic is the **maximum** of
several windows: a hold would be a cap and would lower the maximum, while
the dips of a real rtsp stream are noise), so the property is checked,
not promised.

The number to watch is the **duty cycle** of the core gate: it is the
**price** of the exclusivity (the detectors wait while the gate is closed),
and it is what `reserved_cores` and `borrow_timeout_ms` must be tuned
against.

### The board is the baseline platform

The product platform is the SpacemiT K3 with **OpenCV 5.0.0**. The
x86_64 host has OpenCV 4.6 and is the **auxiliary** platform of the CI
fast track. A host result does **not** replace a board result: some
assertions of OpenCV 4 are no-ops that OpenCV 5 enforces.

## Reviewing code that uses vpsdk

Look for these, in this order:

| Check | Why it matters |
|---|---|
| Is the pipeline **built** inside a `try`? | a bad config throws at build time |
| Is `stop()` called, and is the object **not** restarted? | "A pipeline cannot be restarted" |
| Is `on_result` non-blocking? | the thread-safety contract |
| Does `model.batch_size` match the model file? | "The batch is a property of the model file" |
| Are two pipelines sharing one RTSP url? | "Two pipelines on the same RTSP url" |
| Is `Detection::track_id` treated as optional (`-1`)? | `track_id` |
| Does it link `vpsdk::vpsdk`, not the engine? | the ABI |

## The commands

```bash
# build (host): zero warnings is a requirement, not a wish
cmake -S . -B build -DCMAKE_BUILD_TYPE=Release \
      -DVPSDK_WITH_MPP=OFF -DVPSDK_WITH_FFMPEG=OFF \
      -DVPSDK_WITH_ONNXRUNTIME=OFF -DVPSDK_BUILD_EXAMPLES=ON -DVPSDK_BUILD_TESTS=ON
cmake --build build -j$(nproc)

# the tests
cd build && ctest --output-on-failure

# the board regression (needs the board and the cameras)
./scripts/run_examples_regression.sh
```

**Zero warnings** with `-Wall -Wextra`. Suppressing a warning (`-w`,
`-Wno-*`) is **forbidden** — the CI gates both zero-warning and
no-suppression.

## Where things are

```
include/vpsdk/                       the PUBLIC api — the only stable surface
src/core/                            the frozen engine copy — INTERNAL
src/sdk/                             the SDK on top of the engine
examples/                            15 runnable examples
tests/api/                           the CONTRACT tests of the public api
tests/unit/                          the unit tests of the internals
docs/                                API.md, INTEGRATION.md, ARCHITECTURE.md
models/model_zoo/                    the models, mirroring the SpacemiT zoo
scripts/                             mkbatch.py, fetch_models.sh, the board regression
vendor/                              spacemit (ort/mpp/tcm) + googletest
```

## The one gap to know about

**The CPU cores (X100) are NOT scheduled.** `vp_ep_scheduler` manages
the NPU cores only. A model with `execution_provider = "CPU"` is not
constrained by any concurrency quota — several CPU models will fight over
the cores without the SDK intervening.

If the deployment puts everything on the NPU, this does not matter. If
some model falls back to the CPU, it does.

## Do not

- **Do not** edit `src/core/` to change behaviour. It is a frozen copy of
  the engine; a change there is not an API change, it is a fork.
- **Do not** expect a dynamic batch. Convert the model.
- **Do not** restart a stopped pipeline.
- **Do not** block in `on_result`.
- **Do not** read `src/core/` to answer an API question.

## Before you commit

- The build prints **ZERO warnings**.
- The public API change has a **contract test** in `tests/api/`.
- The docs that describe the change are updated (`docs/API.md` **and**
  `docs/API.zh-CN.md`).
- `CHANGELOG.md` **and** `CHANGELOG.zh-CN.md` have an entry.
