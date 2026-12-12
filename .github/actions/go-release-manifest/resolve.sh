set -euo pipefail

repo_root=$(git rev-parse --show-toplevel)
cd "$repo_root/src/go"
export CGO_ENABLED=0 GOOS=linux GOARCH=amd64

removed='[]'
if [[ -n "${1:-}" ]]; then
  removed=$(git -C "$repo_root" diff --no-renames --name-only --diff-filter=D -z "$1" HEAD -- src/go \
    | jq -Rsc 'split("\u0000") | map(select(length > 0 and (endswith("_test.go") | not)))')
fi

local_package_paths() {
  go list -deps -json=Dir,Module,GoFiles,HFiles,SFiles,SysoFiles,EmbedFiles "$@" \
    | jq -sc --arg prefix "$repo_root/" --argjson removed "$removed" '
      map(select(.Module.Main == true) | (.Dir | ltrimstr($prefix) + "/") as $dir |
        [(.GoFiles[], .HFiles[]?, .SFiles[]?, .SysoFiles[]?, .EmbedFiles[]?) | $dir + .] +
        [$removed[] | select(startswith($dir))]
      ) | add | unique
    '
}

api=$(local_package_paths -tags swagger ./cmd/stride)
worker=$(local_package_paths ./cmd/stride)
gateway=$(local_package_paths ./cmd/stride-gateway)

jq --argjson api "$api" --argjson worker "$worker" --argjson gateway "$gateway" '
  .packages[] |= (
    if .name == "stride-api" then .paths += $api
    elif .name == "stride-worker" then .paths += $worker
    elif .name == "stride-gateway" then .paths += $gateway
    else .
    end
  )
' "$repo_root/.github/release-packages.json"
