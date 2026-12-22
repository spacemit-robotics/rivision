#!/bin/bash
# the regression of the examples of the sdk on the board.
#
# every example is run, and the exit code is checked: a crash of the
# teardown (the sigsegv of the npu, the deadlock of the self join) shows
# up as a non zero exit code.
#
# usage: scripts/run_examples_regression.sh [the seconds of each example]

set -u

SECONDS_PER_EXAMPLE="${1:-25}"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT" || exit 1

source scripts/vpsdk_env.sh >/dev/null 2>&1

MODEL="./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx"
LABELS="./models/model_zoo/vision/yolov8/coco.names"
URLS=(
    "rtsp://10.5.90.121:8554/cam2"
    "rtsp://10.5.90.121:8554/cam3"
    "rtsp://10.5.90.121:8554/cam4"
    "rtsp://10.5.90.121:8554/cam5"
)

FAILED=0
PASSED=0

run_example() {
    local name="$1"
    shift

    echo ""
    echo "============================================================"
    echo "=== $name"
    echo "============================================================"

    local log="/tmp/regression_${name}.log"
    timeout $((SECONDS_PER_EXAMPLE + 90)) "$@" >"$log" 2>&1
    local code=$?

    if [ $code -eq 0 ]; then
        echo "  [PASS] $name (exit 0)"
        PASSED=$((PASSED + 1))
    else
        echo "  [FAIL] $name (exit $code)"
        FAILED=$((FAILED + 1))
        tail -20 "$log"
    fi

    # the useful lines of the run.
    grep -E "\[status\]|\[ALARM\]|\[EVENT\]|the pipeline|camera [0-9]|firing" "$log" | tail -8
}

# ---------------------------------------------------------------------
# 1. the simplest case.
# ---------------------------------------------------------------------
run_example single_camera \
    ./build/bin/example_single_camera \
    --url "${URLS[0]}" --model "$MODEL" --labels "$LABELS" \
    --seconds "$SECONDS_PER_EXAMPLE"

# ---------------------------------------------------------------------
# 2. several cameras that share one model.
# ---------------------------------------------------------------------
#
# the flag --publish turns on the RELAY of the streams: the regression
# must cover it, because the relay is a real path of the pipeline (the
# encoder of the npu, the rtsp server, and the dma buffers of the
# relay).
run_example multi_camera \
    ./build/bin/example_multi_camera \
    --urls "${URLS[@]}" --model "$MODEL" --labels "$LABELS" \
    --batch 4 --publish --seconds "$SECONDS_PER_EXAMPLE"

# ---------------------------------------------------------------------
# 3. the pictures come from the application.
# ---------------------------------------------------------------------
run_example push_source \
    ./build/bin/example_push_source \
    --model "$MODEL" --labels "$LABELS" \
    --seconds "$SECONDS_PER_EXAMPLE"

# ---------------------------------------------------------------------
# 4. several models, the limit of the cores and the priority of the
#    models.
# ---------------------------------------------------------------------
run_example multi_model \
    ./build/bin/example_multi_model \
    --urls "${URLS[@]}" --model "$MODEL" --labels "$LABELS" \
    --batch 4 --gate-cores 6 --yard-cores 2 --seconds "$SECONDS_PER_EXAMPLE"

# ---------------------------------------------------------------------
# 5. the priority of the cameras.
# ---------------------------------------------------------------------
run_example camera_priority \
    ./build/bin/example_camera_priority \
    --urls "${URLS[@]}" --model "$MODEL" --labels "$LABELS" \
    --batch 4 --seconds "$SECONDS_PER_EXAMPLE"

# ---------------------------------------------------------------------
# 6. the triggers.
# ---------------------------------------------------------------------
run_example trigger \
    ./build/bin/example_trigger \
    --urls "${URLS[@]}" --model "$MODEL" --labels "$LABELS" \
    --batch 4 --seconds "$SECONDS_PER_EXAMPLE"

# ---------------------------------------------------------------------
# 7. the multi model application template: the fan out of one stream to
#    several models, the heterogeneous layout, the routing of the results
#    and the trigger that filters on the model.
# ---------------------------------------------------------------------
run_example multi_model_app \
    ./build/bin/example_multi_model_app \
    --urls "${URLS[0]}" "${URLS[1]}" --model "$MODEL" --labels "$LABELS" \
    --batch 4 --layout "0,1|1" --seconds "$SECONDS_PER_EXAMPLE"

# ---------------------------------------------------------------------
# 8. the orchestration of several pipelines.
#
# it needs a longer run: the session of the npu of the job takes about
# ten seconds to load.
# ---------------------------------------------------------------------
run_example orchestration \
    ./build/bin/example_orchestration \
    --urls "${URLS[@]}" --model "$MODEL" --labels "$LABELS" \
    --batch 4 --seconds $((SECONDS_PER_EXAMPLE * 3))

# ---------------------------------------------------------------------
# 9. the cascade: a secondary model that eats the boxes of a primary one.
#
# the classifier is the SAME model as the detector in this regression
# (there is no dedicated colour model in the repository): the cascade is
# therefore exercised with the yolov8 itself, and the check is the
# MECHANISM (the boxes are cropped, the second stage runs, the secondary
# labels come back), not the accuracy of a colour classifier.
# ---------------------------------------------------------------------
run_example cascade \
    ./build/bin/example_cascade \
    --url "${URLS[0]}" --detector "$MODEL" \
    --classifier ./models/model_zoo/vision/resnet/classifier_ppresnet50.onnx \
    --classifier-labels ./models/model_zoo/vision/resnet/imagenet_classes.txt \
    --labels "$LABELS" --seconds "$SECONDS_PER_EXAMPLE"

# ---------------------------------------------------------------------
# 10. the episodic model: it runs on demand and it borrows the cores of
#     the npu exclusively.
# ---------------------------------------------------------------------
run_example on_demand \
    ./build/bin/example_on_demand \
    --url "${URLS[0]}" --detector "$MODEL" \
    --episodic ./models/model_zoo/vision/resnet/classifier_ppresnet50.onnx \
    --episodic-labels ./models/model_zoo/vision/resnet/imagenet_classes.txt \
    --labels "$LABELS" --mode trigger --seconds "$SECONDS_PER_EXAMPLE"

# ---------------------------------------------------------------------
# 11. the raw stream: the picture is published without any drawing, and
#     the detections are still delivered to the application.
# ---------------------------------------------------------------------
run_example raw_stream \
    ./build/bin/example_raw_stream \
    --url "${URLS[0]}" --model "$MODEL" \
    --labels "$LABELS" --seconds "$SECONDS_PER_EXAMPLE"

# ---------------------------------------------------------------------
# 12. the track id: the ids of the objects, and the sharing of the ids
#     by the streams of one camera.
# ---------------------------------------------------------------------
run_example track_id \
    ./build/bin/example_track_id \
    --url "${URLS[0]}" --model "$MODEL" \
    --labels "$LABELS" --streams 3 --seconds "$SECONDS_PER_EXAMPLE"

# ---------------------------------------------------------------------
# 13. the sinks: several outputs of the same results (json, text, kafka),
#     with the bounded queue that keeps the network out of the thread of
#     the detection.  the outputs go to the files of a temporary
#     directory: the example must not leave anything behind.
# ---------------------------------------------------------------------
SINK_DIR="$(mktemp -d)"
run_example sinks \
    ./build/bin/example_sinks \
    --url "${URLS[0]}" --model "$MODEL" \
    --labels "$LABELS" \
    --json-out "${SINK_DIR}/detections.jsonl" \
    --text-out "${SINK_DIR}/detections.log" \
    --kafka-out "${SINK_DIR}/kafka.log" \
    --kafka-topic detections --queue-size 100 \
    --seconds "$SECONDS_PER_EXAMPLE"
rm -rf "$SINK_DIR"

echo ""
echo "============================================================"
echo "=== the regression: $PASSED passed, $FAILED failed"
echo "============================================================"

exit $FAILED
