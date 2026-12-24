#!/usr/bin/env bash
set -euo pipefail

deployment_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
repository_dir="$(cd -- "$deployment_dir/../.." && pwd)"
env_file="${MULTICA_HARNESS_ENV_FILE:-$deployment_dir/.env}"

# Pin the instance configuration even when the caller exports other projects' variables.
set -a
source "$env_file"
set +a

compose=(docker compose --project-directory "$repository_dir" \
  --env-file "$env_file" --project-name multica-harness \
  -f "$repository_dir/docker-compose.selfhost.yml" \
  -f "$deployment_dir/compose.yml")

command="${1:-}"
cleanup=false
if [[ "$command" == build && "${MULTICA_HARNESS_SKIP_CLEANUP:-}" != 1 ]]; then
  cleanup=true
elif [[ "$command" == up && "${MULTICA_HARNESS_SKIP_CLEANUP:-}" != 1 ]]; then
  for argument in "$@"; do
    [[ "$argument" != --wait ]] || cleanup=true
  done
fi
for argument in "$@"; do
  case "$argument" in
    -h|--help|--dry-run) cleanup=false ;;
  esac
done

if [[ "$cleanup" == true ]]; then
  "${compose[@]}" "$@"
  # Only successful builds and healthy deployments can discard old versions.
  python3 "$deployment_dir/cleanup.py"
else
  exec "${compose[@]}" "$@"
fi
