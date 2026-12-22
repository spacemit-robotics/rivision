# The reference of the public API of the VideoPipe SDK

The public API is **one header**:

```cpp
#include <vpsdk/vpsdk.h>
```

It pulls the five others (`vpsdk_types.h`, `vpsdk_config.h`,
`vpsdk_pipeline.h`, `vpsdk_embedding.h` and `vpsdk_version.h`), and nothing
else (`vpsdk_export.h` comes in transitively: it holds the `VPSDK_API`
macro).  The application never sees the internals of the engine: no node
graph, no DMA buffers, no sessions of the NPU, no RTSP server.

- [The version](#the-version)
- [The types](#the-types)
- [The embedding](#the-embedding)
- [The configuration](#the-configuration)
- [The pipeline](#the-pipeline)
- [The errors](#the-errors)
- [The thread safety](#the-thread-safety)
- [The ABI](#the-abi)

---

## The version

Two free functions report the version of the SDK:

```cpp
const char* vpsdk::version();       // "1.0.4"
int         vpsdk::version_number(); // 10004
```

`version_number()` encodes the three numbers of the version
(`major * 10000 + minor * 100 + patch`), so a deployment can compare the
versions with a plain integer comparison.

---

## The types

All the types are in the namespace `vpsdk` and they are **plain data**: no
`cv::Mat`, no pointer to the internals of the engine.  An application that
receives a detection can serialise it, put it in a queue, send it to another
process or store it, without knowing anything about the framework that
produced it.

### `Box`

The geometry of a box, in the coordinate space of the **picture of the
camera** (the original geometry of the stream, not the geometry of the
input of the network).  The application can draw the box on the frame it
received, without any scaling.

| field | type | meaning |
|---|---|---|
| `x`, `y` | `int` | the top left corner |
| `width`, `height` | `int` | the size |
| `right()`, `bottom()` | `int` | the other corners |
| `area()` | `long` | the area, in pixels |

### `Detection`

One detection.

| field | type | meaning |
|---|---|---|
| `box` | `Box` | the geometry |
| `class_id` | `int` | the id of the class (the id of the label), `-1` when there is none |
| `score` | `float` | the confidence, in `[0, 1]` |
| `label` | `std::string` | the name of the class, empty when the model has no label file |
| `track_id` | `int` | the id of the track, `-1` when the model has no tracker (see below) |
| `stale` | `bool` | true when the detection belongs to an **earlier** frame |
| `secondary_class_ids` | `std::vector<int>` | the classes of the secondary labels |
| `secondary_scores` | `std::vector<float>` | the scores of the secondary labels |
| `secondary_labels` | `std::vector<std::string>` | the names of the secondary labels |

The three secondary vectors are **parallel**: the label `i` belongs to the
class id `i` and to the score `i`.  They are empty when the detection comes
from a model that has no cascade behind it.

`stale` matters because the detection is asynchronous: the boxes of a
result may come from the frame that came before.  An application that
counts the objects of the frames must not count the same object twice.

### The tracking: `track_id`

The tracking gives a **stable id** to every object of the picture.  It is
**opt-in**, per model:

```cpp
vpsdk::ModelConfig model;
model.enable_tracking = true;      // the ids are computed and published
```

When it is off, `Detection::track_id` is `-1`.

Three properties matter to an application:

| property | what it means |
|---|---|
| **stable** | the same object keeps its id from one frame to the next |
| **shared by the streams of a camera** | the several streams of ONE camera show the SAME ids |
| **keyed by the source camera** | two *different* cameras never give the same id |

The second one is the subtle one.  A tracker keyed by the *channel* would
give a different id to each stream of a camera, and a person seen by
three streams would be counted **three times**.  The tracker of the SDK is
keyed by the **source camera**, so the count is a count of the *objects*.

This is why the additional streams of a camera are declared with
`CameraConfig::publish_paths` and not with several cameras: several
cameras would decode the stream several times **and** give different
ids.

> `OsdConfig::show_track_id` is **not** what turns the tracking on.  It
> only controls whether the id is **drawn** in the picture.  The ids are
> computed and published whenever `enable_tracking` is true, whether they
> are drawn or not.

The telemetry of the tracking is in `CameraStatus`: `tracked_objects`
(the number of the ids that were ever given), `track_matched` (the
detections that kept their id), `track_created` and `track_refused`.  The
ratio `track_matched / (track_matched + track_created)` is the **stability**
of the ids: it is close to 1 when they are stable, and small when they
churn.  The denominator is NOT `detections`: that counter counts EVERY
published detection, and the several streams of one camera publish the SAME
picture, so it counts them once per stream.

`examples/example_track_id.cpp` is a runnable demonstration of all three
properties.

### `FrameResult`

The result of a detection, delivered to the callback of the pipeline.

| field | type | meaning |
|---|---|---|
| `channel` | `int` | the index of the camera in the configuration |
| `model_id` | `std::string` | the id of the model that produced the result |
| `frame_index` | `int` | the index of the frame the detection was made on |
| `width`, `height` | `int` | the geometry of the picture of the camera |
| `pts_us` | `uint64_t` | the timestamp of the frame, in microseconds |
| `latency_us` | `int64_t` | the time between the dispatch of the frame and the publication of its results |
| `detections` | `std::vector<Detection>` | the detections |
| `reused` | `bool` | true when the result holds the detections of another frame |

`model_id` is what tells the results apart when a camera watches **several**
models: the results of the two models are delivered to the same callback.

`pts_us` is the same clock as the one of `Pipeline::uptime_ms()`.

### `TriggerConfig`

A **condition** on the detections: the application declares what it waits
for, and the SDK delivers only the results that match.

| field | type | default | meaning |
|---|---|---|---|
| `id` | `std::string` | | the key of the subscription |
| `channels` | `std::vector<int>` | empty | the cameras, empty means every camera |
| `model_ids` | `std::vector<std::string>` | empty | the models, empty means every model |
| `label` | `std::string` | empty | the class, empty means every class |
| `min_score` | `float` | | the minimum score, in `[0, 1]` |
| `min_detections` | `int` | | the minimum number of detections in one result, at least 1 |
| `debounce_ms` | `int` | `1000` | the minimum delay between two firings; `0` means no debounce |

The **debounce** is what makes the trigger an event and not a state: a
condition that stays true would fire on every frame.

### `OnDemandTriggerConfig`

A trigger that **starts a run** of an episodic model.  It is not a
`TriggerConfig` with a flag, because the two do different things: a
`TriggerConfig` delivers an event to the application (which must be quick),
and an `OnDemandTriggerConfig` starts a run that takes the cores of the NPU
exclusively, and that **stops the detectors** while it lasts.

| field | type | default | meaning |
|---|---|---|---|
| `id` | `std::string` | | the key of the subscription |
| `model_id` | `std::string` | | the episodic model the trigger starts |
| `watched_model_id` | `std::string` | empty | the model it watches, empty means every model |
| `channels` | `std::vector<int>` | empty | the cameras, empty means every camera |
| `label` | `std::string` | empty | the class, empty means every class |
| `min_score` | `float` | | the minimum score |
| `min_detections` | `int` | | the minimum number of detections |
| `debounce_ms` | `int` | `5000` | the minimum delay between two runs, **it must be positive** |

The debounce of an on demand trigger is not optional: a trigger without one
fires on every matching frame, the episodic model then runs continuously,
the detectors are stopped for ever, and the product sees nothing.

### `TriggerEvent`

The event of a trigger: it carries the result that matched, so that the
application does not have to keep it.

| field | type | meaning |
|---|---|---|
| `trigger_id` | `std::string` | the trigger that fired |
| `channel` | `int` | the camera the event happened on |
| `result` | `FrameResult` | the result that matched |

### `OnDemandResult`

The result of a run of an episodic model.  It is delivered by the callback
of the results and by the callback of the on demand results.  It is told
apart from a detection result by its model id.

| field | type | meaning |
|---|---|---|
| `model_id` | `std::string` | the episodic model that ran |
| `channel` | `int` | the camera |
| `frame_index` | `int` | the frame |
| `pts_us` | `uint64_t` | the timestamp of the frame |
| `duration_us` | `int64_t` | the time the run took, **including** the borrow of the cores |
| `text` | `std::string` | the answer of the model (the description of a scene, the verdict of a recogniser) |
| `class_id` | `int` | the class of the answer, `-1` when there is none |
| `score` | `float` | the score of the answer |
| `failed` | `bool` | true when the run was refused |
| `error` | `std::string` | the reason of the refusal |

### `CameraStatus`

The snapshot of the health of one camera.  It is a **snapshot** of a moving
system: two calls in a row can return two different values.

The snapshot has one identity field and four groups of counters.

**The identity of the camera:**

| field | meaning |
|---|---|
| `channel` | the id of the camera.  It is the **only** way to tell which camera a status belongs to: `camera_statuses()` returns a vector, and this is the key. |

**The stream itself:**

| field | meaning |
|---|---|
| `decoded_frames` | the pictures the decoder published |
| `decoder_errors` | the errors of the decoder |
| `reconnections` | the times the pipeline reconnected the camera |
| `dropped_frames` | the pictures dropped by the backpressure |
| `fps`, `latency_ms` | the rate and the latency of the published stream |
| `stream_clients`, `stream_mounted` | the clients of the published stream |

**The health of the chain of the references** (from the cheapest failure to
the most expensive one):

| field | meaning |
|---|---|
| `broken_reference_drops` | the access units that were dropped because a RTP packet was missing |
| `decoder_key_frame_resyncs` | the cheap resynchronisations (the decoder waits for the next key frame) |
| `decoder_rebuilds` | the rebuilds of the channel of the decoder (the CMA was under pressure) |

**The coupling between the source and the consumer:**

| field | meaning |
|---|---|
| `rtsp_queue_depth` | the depth of the queue of the access units |
| `rtsp_queue_drops` | the access units that were dropped because the queue was full |

**The tracking** (the counters of the tracker of the models that the camera
watches):

| field | meaning |
|---|---|
| `detections` | the detections that were published |
| `tracked_objects` | the distinct objects that were ever seen |
| `track_matched` | the detections that **kept** their id |
| `track_created` | the detections that **started** a new object |
| `track_refused` | the associations that were refused (the IoU was too low) |
| `track_expired` | the trackers that were deleted (too old) |
| `track_recovered` | the ids that came back after a miss (the flapping) |
| `track_duplicated` | the new trackers that were born next to a live one (the split) |
| `track_duplicate_frames` | the calls that carried a picture the tracker had already seen |
| `track_stage2` | the matches that the second stage of the tracker repaired |

The ratio `track_matched / (track_matched + track_created)` is the health
of the association: it is close to 1 when the ids are stable, and it is
small when they churn.  The denominator is the number of the detections
that ENTERED the tracker, not `detections` (which counts every published
detection, once per stream).

### `PipelineStats`

The snapshot of the health of the whole pipeline.

| field | type | meaning |
|---|---|---|
| `camera_count` | `int` | the number of the cameras of the pipeline |
| `model_count` | `int` | the number of the models of the pipeline (the number of the sessions of the NPU) |
| `inferences` | `uint64_t` | the number of the inferences that were submitted to the NPU |
| `dropped` | `uint64_t` | the number of the frames that were dropped because the NPU could not keep up |
| `batch_fill_rate` | `double` | the ratio between the real frames and the slots of the batches, in `[0, 1]` |
| `fps` | `double` | the frame rate of the whole pipeline |
| `detection_latency_ms` | `double` | the average latency of the last results |
| `tracked_objects` | `uint64_t` | the distinct objects that were seen, over all the cameras |
| `track_matched` | `uint64_t` | the detections that kept their id |
| `track_created` | `uint64_t` | the detections that started a new object |
| `track_refused` | `uint64_t` | the associations that were refused (the IoU was too low) |
| `track_expired` | `uint64_t` | the trackers that were deleted (too old) |
| `track_recovered` | `uint64_t` | the ids that came back after a miss (the flapping) |
| `track_duplicated` | `uint64_t` | the new trackers that were born next to a live one (the split) |
| `track_duplicate_frames` | `uint64_t` | the calls that carried a picture the tracker had already seen |
| `track_stage2` | `uint64_t` | the matches that the second stage of the tracker repaired |

The `batch_fill_rate` is the number that shows the waste of the padding of
a batch: a batch that is half empty is half of the computation of the NPU
that is thrown away.

The counters of the tracking are **additive** over the models: each
detector has its own pool of trackers, and the id of the **model** is what
tells the two populations apart (`FrameResult::model_id`).

### `TriggerStatus`

The snapshot of a trigger.

| field | type | meaning |
|---|---|---|
| `id` | `std::string` | the id of the trigger |
| `fires` | `uint64_t` | the number of the times the trigger fired |
| `last_channel` | `int` | the id of the last camera the trigger fired on, `-1` when it never fired |
| `last_fire_us` | `uint64_t` | the timestamp of the last firing, in microseconds |

A trigger that fires is **not** counted in the results of the pipeline: the
counters of the results count every result, and the trigger is a filter on
top of them.

---

## The embedding

`vpsdk_embedding.h` is a **standalone** module for the two embedding inputs
of a search service: `clip_text` (text from an API, or text produced by a
VLM) and `clip_image` (a picture from an API, or a snapshot taken by a
trigger).  The core `Pipeline` deliberately owns **no** CLIP/BERT
tokenizer: the vocabulary belongs to the model bundle.  An application that
already has a tokenizer can ignore the whole module.

It does **not** pretend that a network run is synchronous:
`Pipeline::run_on_demand_model` is asynchronous, so the module builds the
named `TensorInput`s and the application submits them; the result is turned
into an `EmbeddingRecord` in the `OnDemandCallback`.

### `EmbeddingSource`

Where a vector came from, recorded with it, so a hit in a vector store can
be filtered:

| value | meaning |
|---|---|
| `ApiText` | text submitted through an API call |
| `VlmText` | text produced by a VLM model |
| `ApiImage` | a picture submitted through an API call |
| `TriggerSnapshot` | a picture captured when a trigger fired |

`const char* embedding_source_name(EmbeddingSource)` is never null.

### `EmbeddingProvenance`

| field | meaning |
|---|---|
| `int channel_index` | the camera, `-1` when the vector did not come from a camera |
| `int frame_index` | the frame the model ran on, `-1` when unknown |
| `uint64_t pts_us` | the timestamp of that frame, in microseconds |
| `std::string event_id` | the id of a trigger event, empty when there was none |

### `EmbeddingRecord`

One embedding ready to be stored in FTS5 **and** in a vector store.

| field | meaning |
|---|---|
| `std::string model_id` | the on-demand model that produced the vector |
| `EmbeddingSource source` | text or image, and from where |
| `std::string text` | the text that was embedded, empty for an image |
| `int chunk_index` | the index of a token chunk of a long text, `0` otherwise |
| `std::vector<float> vector` | the vector, normally 512 floats and L2 normalised |
| `bool normalized` | true when the vector is L2 normalised: the dot product of two of them is a cosine |
| `bool ok` | true when the run succeeded **and** the vector is usable |
| `std::string error` | the reason of a failure, empty on success |
| `EmbeddingProvenance provenance` | the frame / event the vector belongs to |

`bool healthy() const` is true when the vector has no NaN/Inf, is not all
zero, and has a norm of 1 within `1e-3`.  `ok` says that the run finished,
`healthy` says that the vector can be searched: check both before storing.

### `TextEmbedder`

A helper that turns text into the tensors of a CLIP/BERT text tower.  It is
not copyable, and it holds its implementation in a `unique_ptr`.

```cpp
struct TextEmbedder::Options {
    std::string model_dir;               // the directory that holds vocab.txt
    std::string vocab_file = "vocab.txt"; // relative to model_dir when not absolute
    int context_length = 52;             // the window of the text tower
    std::string ids_name = "input_ids";
    std::string mask_name = "attention_mask";
};
```

| method | meaning |
|---|---|
| `bool load(std::string& error)` | load the vocabulary; call once, idempotent on success |
| `size_t token_count(text)` | the RAW tokens, `[CLS]` and `[SEP]` included, without padding or truncation |
| `bool truncated(text)` | true when `token_count(text)` exceeds `context_length` |
| `size_t chunk_count(text)` | the chunks needed to keep the whole text: a chunk holds at most `context_length - 2` body tokens |
| `bool chunk_tensors(text, i, tensors, error)` | the named tensors of chunk `i`, padded and masked |
| `bool text_tensors(text, tensors, error)` | the first chunk: convenient when the text fits |

The tokenizer splits the text on **UTF-8 code points**, never on bytes: a
Chinese character is three bytes, and the old byte loop treated its lead
byte as punctuation and cut the character in half.  Whitespace separates
words, punctuation and every CJK character become a word of their own, and
the ASCII letters are lowercased.  Each word is then matched against the
vocabulary with a greedy longest match over code points, with the `##`
continuation pieces of WordPiece; a word that does not match falls back to
`[UNK]` instead of being dropped.

### The free functions

```cpp
EmbeddingRecord to_embedding_record(const OnDemandResult& result,
                                    EmbeddingSource source = EmbeddingSource::ApiText,
                                    const std::string& text = "",
                                    int chunk_index = 0,
                                    const EmbeddingProvenance& override = EmbeddingProvenance());

double cosine_similarity(const std::vector<float>& a, const std::vector<float>& b);

double best_chunk_match(const std::vector<EmbeddingRecord>& chunks,
                        const std::vector<float>& query);
```

- `to_embedding_record` is meant to be called from an `OnDemandCallback`:
  it runs no model and it does not block.  The channel / frame / pts of the
  `OnDemandResult` are copied into the provenance, and `override` fills what
  is set (`>= 0`, `!= 0`, non empty).  If the SDK did not normalise the
  vector, this function does, so every record returned with `ok == true`
  has a unit norm.
- `cosine_similarity` returns `0` when either vector is empty, not finite
  or degenerate; the vectors need not be normalised.
- `best_chunk_match` keeps the **maximum** cosine of a query against all the
  chunks of a document: a document matches when *some* part of it matches.
  It was measured to be better than averaging unrelated chunks.  Records
  that are not `ok` / `healthy` are ignored.

---

## The configuration

All the configuration is **data**: it is read from a file, it is filled by
the application, and it is copied into the pipeline.  Every structure is
flat and has no pointer to the internals.

### `Backend`

| value | meaning |
|---|---|
| `Backend::OnnxRuntime` | the ONNX Runtime, with the execution provider that is asked for (the default) |
| `Backend::OpenCvDnn` | the engine of the OpenCV, the historical fallback |

### `ModelConfig`

The configuration of the inference of **one** model.

| field | default | meaning |
|---|---|---|
| `id` | — | the **key of the sharing**: two cameras that declare the same id share the same session of the NPU.  It must be unique. |
| `model_path` | — | the path of the ONNX model |
| `labels_path` | empty | the path of the labels, one class per line (optional) |
| `model_config_path` | empty | the path of the configuration of the model (optional) |
| `input_width`, `input_height` | `640` | the size of the input of the network |
| `batch_size` | `0` | `0` means **auto**: the runtime picks the smallest batched model that covers the cameras.  It must be the batch that the model file declares otherwise. |
| `backend` | `OnnxRuntime` | the backend of the inference |
| `execution_provider` | `"Spacemit"` | the provider of the ONNX Runtime (`"Spacemit"` for the NPU, `"CPU"` for the processor) |
| `infer_interval_ms` | `0` | `0` is **adaptive** (the pressure of the queue decides), a negative value is **no limit**, a positive value is a fixed period |
| `per_channel_infer_interval_ms` | empty | the override of the interval, per camera |
| `score_threshold` | `0.25` | the confidence threshold, in `[0, 1]` |
| `nms_threshold` | `0.45` | the threshold of the NMS, in `[0, 1]` |
| `intra_op_threads` | `0` | the threads of the session; `0` is the default of the ONNX Runtime.  It must be set when several models run at the same time. |
| `provider_options` | empty | the options of the execution provider |
| `model_priority` | `0` | the order in which the models compete for the NPU |
| `max_cores` | `0` | the maximum number of NPU cores; `0` is no limit.  **A model that drives more cores than it can feed is slower, not faster.** |
| `enable_tracking` | `false` | the ids of the objects (the opt-in feature) |
| `fill_trajectories` | `false` | the trajectories of the objects.  It must stay off unless the deployment draws them: they force the OSD onto the slow path of the host. |
| `input_model` | empty | the **cascade**: the id of the model whose boxes this model eats.  Empty means a primary model. |
| `applies_to_class_ids` | empty | the classes the secondary model is applied to.  Empty means every class. |
| `crop_padding` | `10` | the padding of the crop, in pixels |
| `min_box_width`, `min_box_height` | `0` | the boxes that are too small are not cropped and not fed to the secondary model |
| `on_demand` | `false` | the **episodic** model: it runs only when the application asks for it |
| `reserved_cores` | `0` | the number of NPU cores the episodic model borrows; `0` is the default (2) |
| `borrow_timeout_ms` | `0` | the maximum duration of a borrow; `0` is the default (5000 ms) |
| `softmax` | `true` | the output of a secondary model is a set of logits |

### `CameraConfig`

The configuration of **one** camera.

| field | default | meaning |
|---|---|---|
| `channel` | `0` | the id of the camera: it is the channel of the frames and of the results.  It must be unique. |
| `url` | empty | the URL of the stream.  Empty means the frames are pushed by the application. |
| `model_id` | — | the model the camera watches.  Several cameras may watch the same model. |
| `model_ids` | empty | the **other** models the camera watches.  Empty means only `model_id`. |
| `publish_path` | empty | the path of the published stream.  Empty means the camera publishes nothing. |
| `publish_paths` | empty | the **additional** streams of the camera.  The streams of a camera **share their track ids**. |
| `publish_port` | `0` | the port of the RTSP server; `0` is the default (9000) |
| `bitrate_kbps` | `4096` | the target bitrate of the published stream |
| `gop_size` | `25` | the number of the frames between two key frames |
| `priority` | `0` | the priority of the camera inside its model |

The published picture is **always** the size of the source: a scaling
between the decoder and the encoder would have to be done on the host, and
the SDK does not have a resizer of the device in its pipeline.

### `OsdConfig`

The configuration of the drawing.

| field | default | meaning |
|---|---|---|
| `enabled` | `true` | when it is off, the OSD node is not created at all |
| `draw_models` | empty | the models whose boxes are drawn.  Empty means only the main model. |
| `show_bbox` | `true` | draw the boxes |
| `show_label` | `true` | draw the label |
| `show_track_id` | `true` | draw the id of the track in front of the label |
| `show_fps` | `true` | draw the status line |
| `show_tracks` | `false` | draw the trajectories (the **slow path** of the host) |
| `show_sub_targets` | `false` | draw the sub targets (the **slow path** of the host) |
| `bbox_thickness` | `2` | the thickness of the borders, in pixels |
| `label_font_size` | `20` | the size of the text, in pixels |
| `font_path` | empty | the font of the labels; empty means the Hershey font of the OpenCV (no Chinese text) |
| `draw_mode` | `InPlace` | the way the boxes are drawn (see below) |
| `fallback_to_cpu` | `true` | fall back on the drawing on the CPU when the device cannot draw |
| `wait_for_zero_copy` | `true` | wait for the readers of the picture before the borders are written |

The four `DrawMode` values are the generations of the drawing, and
they are **not** equivalent: they differ by the memory traffic and by the
latency.

| mode | where the boxes are drawn | the cost |
|---|---|---|
| `Overlay` | an RGBA overlay that the device blends | 30 MB of traffic, about 53 ms per frame on a 1080p picture of a K3 |
| `Device2d` | by the 2D engine of the device | 207 ms per frame on a K3: **not usable** for a live pipeline |
| `InPlace` | **in place**, directly in the picture of the device | a few microseconds, no DMA memory, the 2D engine is not used at all.  **The default.** |
| `ZeroCopy` | in the picture of the **decoder** itself, not even a copy is made | the fastest path, and it needs the detection to be asynchronous |

### `PipelineConfig`

The configuration of the whole pipeline.

| field | default | meaning |
|---|---|---|
| `cameras` | — | the cameras of the pipeline |
| `models` | — | the models of the pipeline |
| `osd` | the defaults | the drawing of the detections |
| `on_result` | empty | the callback of the results (optional) |
| `triggers` | empty | the triggers of the pipeline |
| `on_trigger` | empty | the callback of the events of the triggers (optional) |
| `on_demand_triggers` | empty | the on demand triggers of the pipeline |
| `on_demand_result` | empty | the callback of the results of the episodic models (optional) |
| `log_to_console` | `true` | the log of the framework goes to the console |
| `log_file` | empty | the log of the framework goes to this file.  It also receives the traces of the media SDK. |
| `log_level` | `"info"` | `"error"`, `"warn"`, `"info"`, `"debug"` or `"trace"` |
| `check_pipeline` | `true` | verify the structure of the pipeline before it is started |
| `random_seed` | `0` | the seed of the random generator of the engine |

The environment variables `VPSDK_LOG_LEVEL` and `VPSDK_LOG_FILE` override
the two fields of the log: an operator must be able to change them without
rebuilding the application.

---

## The pipeline

```cpp
class Pipeline {
public:
    explicit Pipeline(const PipelineConfig& config);
    ~Pipeline();

    Pipeline(const Pipeline&) = delete;
    Pipeline& operator=(const Pipeline&) = delete;

    void start();
    void stop();
    bool running() const;

    bool push_frame(int channel, const ImageView& image);
    std::string stream_url(int channel) const;

    bool run_on_demand_model(const std::string& model_id);
    bool on_demand_pending(const std::string& model_id) const;

    CameraStatus camera_status(int channel) const;
    std::vector<CameraStatus> camera_statuses() const;
    PipelineStats stats() const;
    std::vector<TriggerStatus> trigger_statuses() const;

    std::string report() const;
    int64_t uptime_ms() const;
};
```

### `Pipeline(const PipelineConfig&)`

Builds a pipeline from a configuration.  It does **not** start anything:
the pipeline is built, its structure is checked, and the application starts
it when it is ready.

It throws a `vpsdk::Error` with the code `InvalidConfiguration` when the
configuration is broken:

- a pipeline with no camera, or with no model,
- a model with no id, or with no `model_path`,
- two models with the same id,
- a camera that watches an unknown model, or that watches no model at all,
- a camera that watches a **cascade** (it must watch its primary model),
- a camera that watches an **episodic** model,
- a cascade of a cascade,
- an episodic model that is attached to nobody,
- a model that is both episodic and a cascade,
- two cameras with the same channel,
- the OSD that draws a model the camera does not watch,
- a trigger with no id, with a duplicate id, with fewer than one detection,
  or that watches an unknown camera or model,
- an on demand trigger with no debounce, or that asks for a model that is
  not episodic.

### `start()`

Starts the pipeline.  It is **idempotent**: starting a pipeline that is
already running does nothing.

It throws a `vpsdk::Error`:

| code | when |
|---|---|
| `InvalidState` | the pipeline was **stopped**: it cannot be started again (see below) |
| `HardwareUnavailable` | the camera publishes a stream, and the hardware device of the board is not available on this machine |
| `HardwareUnavailable` | the pipeline needs the hardware decoder of the board, and it is not available |
| `ModelLoadFailed` | the model cannot be loaded: the pipeline is **not** started |

A pipeline that was stopped **cannot** be started again: the stop released
the decoders, the encoders, the sessions of the NPU and the buffers of the
device, and they are gone.  The application must build a **new** pipeline.

It was measured on the board: without this check, the second `start()`
returned normally, the pipeline reported that it was running, and it
published **nothing** at all, for ever.  A silent pipeline is worse than a
refused one.

### `stop()`

Stops the pipeline.  It is **idempotent**, and it is called by the
destructor.  It waits for the threads to leave: the streams are closed and
the DMA buffers are given back to the device.

It is **final**: a stopped pipeline cannot be started again.

### `running()`

True when the pipeline is running.  It is the state of the pipeline and not
only a flag: a pipeline that was built and never started, and a pipeline
that was stopped, are **not** running.

### `push_frame(int channel, const ImageView& image)`

Pushes a picture into the pipeline.  It is the entry point of the
applications that have their own source of pictures (a camera driver, a
file, a network socket, a test harness).

It only works for the cameras whose `url` is **empty**: a camera with a URL
is fed by the decoder of the pipeline, and pushing a picture into it would
fight the decoder.

It returns `false` when the picture was refused (the camera is not a push
camera, the picture is empty, the pipeline is not running).

It **does not block**: the picture is put in the queue of the pipeline, and
the caller goes on.  The queue is bounded: when the pipeline is slower
than the caller, the **oldest** pictures are dropped, and a live pipeline
wants the freshest pictures.

### `ImageView`

A **view** of a picture: the SDK does **not** copy it (the copy is made
once, when the frame enters the pipeline).

| field | meaning |
|---|---|
| `data` | the first byte of the picture.  It must stay alive until `push_frame()` returns. |
| `width`, `height` | the geometry, in pixels |
| `stride` | the number of bytes of a row; `0` means `width * 3` |
| `pts_us` | the timestamp of the picture; `0` means the SDK stamps it itself |
| `effective_stride()` | the number of bytes of a row, resolved |
| `valid()` | true when the view holds a usable picture |

The pixels are in **BGR24**, 3 bytes per pixel.

### `stream_url(int channel)`

The URL of the stream of a camera.  It is empty when the camera publishes
nothing, or when its stream is not mounted yet.

The URL is only returned when the stream is **really** mounted: a URL that
does not serve anything is worse than no URL at all.

### `run_on_demand_model(const std::string& model_id)`

Asks an episodic model to run.  It starts a run of a model whose
`on_demand` is `true`.  The model takes the cores of the NPU **exclusively**
while it runs, and the detectors that run continuously **stop** submitting
during that time.

It **does not block**: the request is queued, and the run happens in the
worker of the model.  The result is delivered through the callback of the
results (or through the callback of the on demand results).

It returns `false` when the request was refused (the model is unknown, it
is not episodic, a run is already pending, ...).

### `on_demand_pending(const std::string& model_id)`

True when an episodic model is waiting for a run.  It is the answer to "is
the pipeline busy?": an application that pushes a stream of requests uses
it to avoid piling them up.

### `camera_status(int channel)` and `camera_statuses()`

The snapshot of the health of the cameras.  `camera_status()` throws a
`vpsdk::Error` with the code `InvalidArgument` when the channel is
unknown.

### `stats()`

The snapshot of the health of the pipeline.

### `trigger_statuses()`

The snapshot of the number of the firings of each trigger.

### `report()`

A human readable text: the allocation of the cores of the NPU, the
sessions that are alive, the counters of the detection, the health of the
tracking.  It is the answer to the question of the operator: "what is
running, and how fast is it?".

### `uptime_ms()`

The clock of the PTS of the frames, in milliseconds.  The application can
compare it with the PTS of a result to know the age of that result.

### The callbacks

```cpp
using ResultCallback   = std::function<void(const FrameResult&)>;
using TriggerCallback  = std::function<void(const TriggerEvent&)>;
using OnDemandCallback = std::function<void(const OnDemandResult&)>;
```

They are called from the threads of the pipeline.  They must return
**quickly**, they must not block, and they must be **thread safe**.

The exact thread model:

| callback | thread |
|---|---|
| `ResultCallback` (`on_result`) | the **single** watcher thread of the pipeline — the results of **every** model are delivered there |
| `TriggerCallback` (`on_trigger`) | the **same** watcher thread (the triggers are evaluated just before `on_result`) |
| `OnDemandCallback` (`on_demand_result`) | the worker thread of the episodic model — **a different thread** |

So the results and the triggers never race with each other, but the
episodic results do race with the detection results: an application that
shares a sink between them must synchronise it itself.

---

## The errors

Every failure of the public API is reported with **one** exception:
`vpsdk::Error`, which derives from `std::runtime_error`.

The SDK never throws the exceptions of the engine: the internals use their
own hierarchy, and the application must not have to know it.

### The code

The **message** is for the human, and the **code** is for the program.

```cpp
    try {
        pipeline.start();
    }
    catch (const vpsdk::Error& error) {
        switch (error.code()) {
            case vpsdk::ErrorCode::HardwareUnavailable:
                // the board is busy: a retry makes sense
                break;
            case vpsdk::ErrorCode::InvalidConfiguration:
                // the deployment is wrong: a retry does not help
                break;
            default:
                break;
        }
        VP_LOG("%s", error.code_name());
    }
```

| code | value | meaning | a retry helps? |
|---|---|---|---|
| `Unknown` | 0 | the failure is not classified (the default) | it depends |
| `InvalidConfiguration` | 1 | the configuration is broken; it was found when the pipeline was **built** | **no**: the application must fix the configuration |
| `HardwareUnavailable` | 2 | the hardware (the decoder, the encoder, the device) is not available | **yes**: it is about the machine, not about the program |
| `ModelLoadFailed` | 3 | the model could not be loaded (the path is wrong, the file is not an ONNX, the NPU provider is missing) | no, but a **different** model does |
| `InvalidState` | 4 | the pipeline is in the wrong state for the operation (it was stopped, it was never started) | no |
| `InvalidArgument` | 5 | the argument of a method is wrong (the channel does not exist, the id of the model is unknown, the picture is empty) | no |
| `ResourceExhausted` | 6 | the resource is exhausted (the CMA of the board is full, the pool of the device is exhausted) | **yes**, after a delay |
| `Timeout` | 7 | an operation took more time than it was allowed to | **yes** |
| `NotRunning` | 8 | the pipeline is not running, and the operation needs it | **yes** |

The code has a **default** (`Unknown`), and the addition is **additive**: an
application that does not use the codes behaves exactly as before.

`error.code_name()` returns the **name** of the code (`"InvalidState"`).
The name is a contract (it appears in the logs of the deployments), and the
number is not (it is an implementation detail that may change).

The same names are available without an exception at hand, through the free
function `vpsdk::error_code_name(vpsdk::ErrorCode)`:

```cpp
VP_LOG("%s", vpsdk::error_code_name(vpsdk::ErrorCode::InvalidState));
```

---

## The thread safety

| method | thread safe | blocks | notes |
|---|---|---|---|
| the constructor | **no** | — | the pipeline must be built before it is shared |
| the destructor | **no** | yes | it waits for the threads; it must not be called from a callback |
| `start()` | with respect to `stop()` | — | it must not be called concurrently with the other methods |
| `stop()` | with respect to `start()` | yes | it waits for the threads to leave |
| `running()` | **yes** | no | |
| `push_frame()` | **yes** | no | it does not block |
| `stream_url()` | **yes** | no | |
| `run_on_demand_model()` | **yes** | no | it does not block |
| `on_demand_pending()` | **yes** | no | |
| `camera_status()` | **yes** | no | |
| `camera_statuses()` | **yes** | no | |
| `stats()` | **yes** | no | the counters are approximate |
| `trigger_statuses()` | **yes** | no | |
| `report()` | **yes** | no | |
| `uptime_ms()` | **yes** | no | |

The callbacks must **not** call the methods that take the locks of the
pipeline (`stats()`, `camera_status()`, `report()`, ...): a callback that
calls them may deadlock against the thread that publishes the results.

---

## The ABI

The library is built with `-fvisibility=hidden`, and the public API is
annotated with `VPSDK_API` (`vpsdk/vpsdk_export.h`).

The **version script** (`cmake/vpsdk.map`) is the backstop and the
authority: it exports the namespace `vpsdk` under the tag `VPSDK_1.0`, and
**nothing else**.  Every symbol of the internal engine (the node graph, the
DMA buffers, the sessions of the NPU, the RTSP server) is invisible
outside of the library.

The measured effect: the library exported **1725** symbols before the
governance, and **72** after.  The 1675 symbols of the internal engine
were a real hazard: the framework that embeds the SDK exports the very
same symbols, and the loader resolves the internal calls of the SDK to the
symbols of the *other* library when the two are loaded in the same process.

(The 72 are the `T` and `W` symbols of the dynamic table.  35 of them are
the public API itself; the other 37 are the instantiations of the `std::`
templates and the internal symbols of `Pipeline::Impl` that the pattern of
the version script lets through.)

The ABI of the library is the one of the tag `VPSDK_1.0`, and it is
constant inside the major version 1.

The regression test `api.abi_visibility` reads the dynamic symbol table of
the library and it fails if a symbol of the engine escapes, or if a
const method of the public API is missing (the const methods are mangled
with the `K` qualifier, and a version script that is too narrow drops them
silently).
