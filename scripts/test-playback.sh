#!/bin/sh
# All sinks and streams live on a throwaway server with no hardware modules.
set -eu
cd "$(dirname "$0")/.."
dir=$(mktemp -d)
export XDG_RUNTIME_DIR="$dir" PULSE_RUNTIME_PATH="$dir/run"
export AUDIOMUX_TEST_PULSE="$dir/socket" PULSE_SERVER="unix:$dir/socket"
mkdir -m 700 "$PULSE_RUNTIME_PATH"
pulseaudio --daemonize=no -n --use-pid-file=false --exit-idle-time=-1 \
  --load="module-native-protocol-unix socket=$dir/socket auth-anonymous=1" \
  --load="module-null-sink sink_name=bluez_output.10_20_30_40_50_6A.1 rate=48000 channels=2" \
  --load="module-null-sink sink_name=bluez_output.10_20_30_40_50_6B.1 rate=48000 channels=2" >"$dir/log" 2>&1 &
pid=$!
trap 'kill "$pid" 2>/dev/null || true; wait "$pid" || true; rm -rf "$dir"' EXIT
i=0
until pactl info >/dev/null 2>&1; do
  i=$((i+1))
  if [ "$i" -ge 50 ];then cat "$dir/log"; exit 1;fi
  sleep 0.1
done
go test -count=1 -v -run '^TestPlaybackIsolated' ./cmd/audiomux
if pactl list short sinks | grep -q audiomux; then
  echo "Virtual sink remained after Stop"
  exit 1
fi
