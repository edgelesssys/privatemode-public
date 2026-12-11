#!/bin/bash
# Bootstrap private serving containers before dropping privileges. With no
# PRIVATEMODE_* bootstrap settings, this also supports standalone vLLM CLI use.
set -euo pipefail

# Privatemode GPUs run in NVIDIA Confidential Computing mode. Forcing it keeps vLLM
# off pinned UVA buffers, which read zeros there, if NVML detection fails.
export VLLM_CONFIDENTIAL_COMPUTE=1

if [[ -n ${PRIVATEMODE_SHM_SIZE:-} ]]; then
  mount -o "remount,size=$PRIVATEMODE_SHM_SIZE" /dev/shm
fi
if [[ -n ${PRIVATEMODE_START_MARKER:-} ]]; then
  # Atomic replacement lets the inference proxy detect container restarts.
  cat /proc/sys/kernel/random/uuid >"$PRIVATEMODE_START_MARKER.tmp"
  mv "$PRIVATEMODE_START_MARKER.tmp" "$PRIVATEMODE_START_MARKER"
  mkdir -p /vllm-workspace
  # The per-model emptyDir replaces the image's sticky /tmp.
  chmod 1777 /tmp
fi

# Fails before vLLM starts if vLLM ignores the override above.
python3 -I /usr/share/vllm/assets/check_confidential_compute.py

if [[ ${PRIVATEMODE_DEV:-0} == 1 ]]; then
  printf 'vllm' >start.sh
  printf ' %q' "$@" >>start.sh
  printf '\n' >>start.sh
  chmod +x start.sh
  command=(sleep inf)
else
  command=(vllm "$@")
fi

if [[ ${PRIVATEMODE_RESTRICT_NETWORK:-0} == 1 ]]; then
  uid=${PRIVATEMODE_UID:?Network restriction requires a per-model UID}
  python3 -I -S /usr/share/vllm/assets/restrict-vllm-network.py "$uid" --numeric-credentials
  export USER="vllm-$uid" LOGNAME="vllm-$uid" HOME=/vllm-workspace
  exec setpriv --reuid="$uid" --regid="$uid" --clear-groups \
    --bounding-set=-all --inh-caps=-all --ambient-caps=-all --no-new-privs "${command[@]}"
elif [[ -n ${PRIVATEMODE_SHM_SIZE:-} ]]; then
  exec setpriv --bounding-set=-sys_admin --inh-caps=-sys_admin --ambient-caps=-sys_admin "${command[@]}"
else
  exec "${command[@]}"
fi
