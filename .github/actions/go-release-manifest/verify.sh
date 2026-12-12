set -euo pipefail

repo_root=$(git rev-parse --show-toplevel)
fixture=$(mktemp -d)
trap 'find "$fixture" -depth -delete' EXIT
cd "$fixture"
mkdir -p .github src/go/cmd/stride src/go/cmd/stride-gateway/testdata
cp "$repo_root/.github/release-packages.json" .github/
git init -q
printf 'module example.invalid/release-fixture\n\ngo 1.25\n' > src/go/go.mod
printf 'package main\nfunc main() {}\n' > src/go/cmd/stride/main.go
printf 'package main\nfunc main() {}\n' > src/go/cmd/stride-gateway/main.go
printf 'package main\nconst disabled = 1\n' > src/go/cmd/stride-gateway/disable.go
printf 'package main\nconst removed = 2\n' > src/go/cmd/stride-gateway/remove.go
printf 'package main\nconst renamed = 3\n' > src/go/cmd/stride-gateway/rename.go
printf 'fixture\n' > src/go/cmd/stride-gateway/testdata/example.json
git add .
git -c user.name=Fixture -c user.email=fixture@example.invalid commit -qm before

printf '//go:build windows\n\npackage main\nconst disabled = 1\n' > src/go/cmd/stride-gateway/disable.go
git mv src/go/cmd/stride-gateway/rename.go moved.txt
git rm -q src/go/cmd/stride-gateway/remove.go src/go/cmd/stride-gateway/testdata/example.json
git add .
git -c user.name=Fixture -c user.email=fixture@example.invalid commit -qm after

bash "$repo_root/.github/actions/go-release-manifest/resolve.sh" HEAD^ | jq -e '
  [.packages[] | select(.name == "stride-gateway") | .paths[]] as $gateway |
  ($gateway | index("src/go/cmd/stride-gateway/disable.go") != null) and
  ($gateway | index("src/go/cmd/stride-gateway/remove.go") != null) and
  ($gateway | index("moved.txt") != null) and
  ($gateway | index("src/go/cmd/stride-gateway/testdata/example.json") == null) and
  ([.packages[] | select(.name != "stride-gateway") | .paths[]] | index("moved.txt") == null)
'
