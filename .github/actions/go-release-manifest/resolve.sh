set -euo pipefail

repo_root=$(git rev-parse --show-toplevel)
export CGO_ENABLED=0 GOOS=linux GOARCH=amd64

local_package_paths() {
  local root=$1 command=$2
  shift 2
  if [[ ! -d "$root/src/go/$command" ]]; then
    printf '[]\n'
    return
  fi
  go -C "$root/src/go" list -deps -json=Dir,Module,GoFiles,HFiles,SFiles,SysoFiles,EmbedFiles "$@" "$command" \
    | jq -sc --arg prefix "$root/" '
      map(select(.Module.Main == true) | (.Dir | ltrimstr($prefix) + "/") as $dir |
        [(.GoFiles[]?, .HFiles[]?, .SFiles[]?, .SysoFiles[]?, .EmbedFiles[]?) | $dir + .]
      ) | (add // []) | unique
    '
}

before_tree=
renames='[]'
if [[ -n "${1:-}" ]]; then
  before_tree=$(mktemp -d)
  before_tree=$(cd "$before_tree" && pwd -P)
  trap 'find "$before_tree" -depth -delete' EXIT
  git -C "$repo_root" archive "$1" src/go | tar -x -C "$before_tree"
  renames=$(git -C "$repo_root" diff --find-renames --diff-filter=R --name-status -z "$1" HEAD \
    | jq -Rsc 'split("\u0000") | [range(0; length - 1; 3) as $i | {from: .[$i+1], to: .[$i+2]}]')
fi

artifact_paths() {
  local current previous='[]'
  current=$(local_package_paths "$repo_root" "$@")
  if [[ -n "$before_tree" ]]; then
    previous=$(local_package_paths "$before_tree" "$@" -e)
  fi
  jq -nc --argjson current "$current" --argjson previous "$previous" --argjson renames "$renames" '
    $current + $previous + [$renames[] | select(.from as $from | $previous | index($from) != null) | .to] | unique
  '
}

api=$(artifact_paths ./cmd/stride -tags swagger)
worker=$(artifact_paths ./cmd/stride)
gateway=$(artifact_paths ./cmd/stride-gateway)

jq --argjson api "$api" --argjson worker "$worker" --argjson gateway "$gateway" '
  .packages[] |= (
    if .name == "stride-api" then .paths += $api
    elif .name == "stride-worker" then .paths += $worker
    elif .name == "stride-gateway" then .paths += $gateway
    else .
    end
  )
' "$repo_root/.github/release-packages.json"
