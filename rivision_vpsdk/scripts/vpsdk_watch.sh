#!/usr/bin/env bash
#
# ############################################################################
# vpsdk_watch.sh
#
# it RUNS a vpsdk application and it RESTARTS it when it dies.
#
# ############################################################################
# WHY IT EXISTS:
#
# a deployment of twelve cameras runs for days, and a process that dies
# takes the twelve streams with it: the operator sees twelve black
# screens and nothing in the console, because the console of a service is
# a log file that nobody reads.
#
# the comparison is what made this script necessary: video_pipe is started
# by a watchdog (start_prod12_watchdog.sh) that restarts the pipeline when
# it disappears, so a crash of video_pipe is INVISIBLE -- the streams come
# back in a few seconds.  the sdk example is started by hand, so a crash
# of the sdk is a PERMANENT outage, and the "reconnect" messages of the
# log are the only trace of it.
#
# the difference that the user sees is therefore NOT a difference of
# stability: it is a difference of SUPERVISION.  this script gives the
# sdk the same supervision.
#
# usage:
#     ./scripts/vpsdk_watch.sh -- <the command of the application>
#
# example:
#     ./scripts/vpsdk_watch.sh -- ./build/bin/example_multi_camera \
#         --urls rtsp://10.5.90.121:8554/cam6 ... \
#         --model ./models/model_zoo/vision/yolov8/yolov8n.q_b4.onnx --batch 4 --publish
#
# environment:
#     VPSDK_WATCH_LOG      the log of the runs (default: ./vpsdk_watch.log)
#     VPSDK_WATCH_BACKOFF  the first delay before a restart, in seconds (5)
#     VPSDK_WATCH_MAX      the maximum of the delay, in seconds (60)
#     VPSDK_WATCH_STABLE   the uptime that resets the delay, in seconds (120)
# ############################################################################

set -u

VPSDK_WATCH_LOG="${VPSDK_WATCH_LOG:-./vpsdk_watch.log}"
VPSDK_WATCH_BACKOFF="${VPSDK_WATCH_BACKOFF:-5}"
VPSDK_WATCH_MAX="${VPSDK_WATCH_MAX:-60}"
VPSDK_WATCH_STABLE="${VPSDK_WATCH_STABLE:-120}"

# the command is what follows "--".
if [ "${1:-}" = "--" ]; then
    shift
fi
if [ "$#" -eq 0 ]; then
    echo "usage: $0 -- <the command of the application>" >&2
    exit 2
fi

# the directory of the sdk: the environment of the board is installed by
# vpsdk_env.sh, and it must be sourced by the shell that starts the
# application (the variables are inherited by the children).
_here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=vpsdk_env.sh
. "$_here/vpsdk_env.sh" > /dev/null

log() {
    # the line is written BOTH on the console and in the log of the runs:
    # the console is what a human watches, and the log is what survives
    # after the session.
    echo "$(date '+%Y-%m-%d %H:%M:%S') $*" | tee -a "$VPSDK_WATCH_LOG"
}

delay="$VPSDK_WATCH_BACKOFF"

# the loop of the supervision.  it never exits: the only way to stop it is
# to stop the script (a signal), and the child is then stopped with it.
while true; do
    started=$(date +%s)
    log "[watch] starting: $*"
    "$@"
    code=$?
    ended=$(date +%s)
    uptime=$(( ended - started ))

    # A LONG RUN IS A SUCCESS: a process that lived for minutes did its
    # job, and the next one must start at once instead of waiting for a
    # delay that was grown by an earlier crash loop.
    if [ "$uptime" -ge "$VPSDK_WATCH_STABLE" ]; then
        delay="$VPSDK_WATCH_BACKOFF"
    fi

    log "[watch] exited with $code after ${uptime}s, restarting in ${delay}s"
    sleep "$delay"
    # the exponential backoff: it is bounded, so a board that cannot run
    # the application keeps trying instead of giving up.
    delay=$(( delay * 2 ))
    if [ "$delay" -gt "$VPSDK_WATCH_MAX" ]; then
        delay="$VPSDK_WATCH_MAX"
    fi
done
