#!/bin/sh
# Supervised-mode lifeline: with --exit-with-parent, EOF on stdin (the parent
# closed its end of the pipe or died) must produce a clean voluntary shutdown
# (session_stop + exit 0), not a lingering process.
set -e
BIN="$1"
if [ -z "$BIN" ]; then
    echo "usage: lifeline_test.sh <dbgeng-rest binary>" >&2
    exit 2
fi

"$BIN" --listen 127.0.0.1:5917 --exit-with-parent </dev/null &
PID=$!

for _ in $(seq 1 100); do
    if ! kill -0 "$PID" 2>/dev/null; then
        break
    fi
    sleep 0.1
done

if kill -0 "$PID" 2>/dev/null; then
    kill -9 "$PID"
    echo "FAIL: helper still running 10s after lifeline EOF" >&2
    exit 1
fi

RC=0
wait "$PID" || RC=$?
if [ "$RC" -ne 0 ]; then
    echo "FAIL: helper exited with $RC after lifeline EOF, want 0" >&2
    exit 1
fi
echo "PASS: helper exited cleanly on lifeline EOF"
