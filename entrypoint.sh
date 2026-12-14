#!/bin/bash
# Keep PID 1 alive while all three children drain.
pids=()
shutdown() {
    trap '' TERM INT
    kill -TERM "${pids[@]}" 2>/dev/null
    for ((i=0; i<80; i++)); do
        kill -0 "${pids[@]}" 2>/dev/null || break
        sleep 0.1
    done
    if kill -0 "${pids[@]}" 2>/dev/null; then
        echo 'Child shutdown timed out' >&2
        kill -KILL "${pids[@]}" 2>/dev/null
    fi
    wait
    exit "$1"
}
trap 'shutdown 0' TERM INT
cd /app || exit 1
./Impostor.Server &
pids+=("$!")
/usr/local/bin/among-us &
pids+=("$!")
dotnet /opt/dtls-front/dtls-front.dll &
pids+=("$!")
wait -n
# An unexpected child exit must still trigger a restart.
shutdown 1
