set -euo pipefail

repo_root=$(git rev-parse --show-toplevel)
cd "$repo_root/src/go"
export CGO_ENABLED=0 GOOS=linux GOARCH=amd64

local_package_paths() {
  go list -deps -f '{{if and .Module .Dir}}{{if .Module.Main}}{{.Dir}}{{end}}{{end}}' "$@" \
    | sed -n "s|^$repo_root/\(.*\)$|\1/**|p" \
    | jq -Rsc 'split("\n") | map(select(length > 0)) | unique'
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
