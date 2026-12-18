#!/usr/bin/env bash
set -euo pipefail

action=${1:-}
network=${2:-}
digest=${3:-}
tools=${4:-}
guard=${5:-}
if [[ ! $action =~ ^(wait|deploy)$ || ! $network =~ ^(testnet|mainnet)$ ||
      ! $digest =~ ^sha256:[0-9a-f]{64}$ || ! $tools =~ ^[0-9a-f]{64}$ ||
      ( $action == wait && $# != 4 ) ||
      ( $action == deploy && ( $# != 5 || ! $guard =~ ^[0-9a-f]{64}$ ) ) ]]; then
  echo 'Use wait or deploy, a network, a checked digest and tool hash. Deploy also needs the route guard.' >&2
  exit 1
fi
if [[ ! ${DEPLOY_HOST:-} =~ ^[A-Za-z0-9][A-Za-z0-9.:-]*$ || ! ${DEPLOY_USER:-} =~ ^[A-Za-z_][A-Za-z0-9_-]*$ ||
      -z ${DEPLOY_SSH_KEY:-} || -z ${DEPLOY_KNOWN_HOSTS:-} ]]; then
  echo 'Set the deployment address, SSH key and pinned host key first.' >&2
  exit 1
fi

umask 077
keys=$(mktemp -d)
trap 'rm -rf -- "$keys"' EXIT
printf '%s\n' "$DEPLOY_SSH_KEY" > "$keys/key"
printf '%s\n' "$DEPLOY_KNOWN_HOSTS" > "$keys/known_hosts"
unset DEPLOY_SSH_KEY DEPLOY_KNOWN_HOSTS

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
origin() {
  ssh -T -F /dev/null -i "$keys/key" -l "$DEPLOY_USER" \
    -o BatchMode=yes -o IdentitiesOnly=yes -o StrictHostKeyChecking=yes \
    -o "UserKnownHostsFile=$keys/known_hosts" -o GlobalKnownHostsFile=/dev/null \
    -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=3 \
    -- "$DEPLOY_HOST" "python3 - $action $network $digest $tools${guard:+ $guard}" < "$script_dir/release.py"
}
if [[ $action == wait ]]; then
  guard=$(origin)
  if [[ ! $guard =~ ^[0-9a-f]{64}$ ]]; then
    echo 'The origin did not return an eligible route.' >&2
    exit 1
  fi
  printf '%s\n' "$guard"
else
  origin
fi
