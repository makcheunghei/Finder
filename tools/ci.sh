#!/usr/bin/env bash
# Local and hosted builders use the same checkout. No devices are launched.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"
mkdir -p .build
work=$(mktemp -d "$root/.build/ci.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
(
  cd frontend-finder
  npm ci --no-fund --no-audit
  npm run build
)
(
  cd backend
  export FINDER_TEST_WEB_DIST="$PWD/internal/web/dist"
  go mod verify
  go vet ./...
  go test ./...
  go test -race ./...
  CGO_ENABLED=0 go build -trimpath -o "$work/finder" ./cmd/finder
)
python3 -B tests/operations/archive/matrix.py --binary "$work/finder"
if [[ -e frontend-finder/tests/workspace-smoke.mjs ]]; then
  (cd frontend-finder && FINDER_TEST_BINARY="$work/finder" node tests/workspace-smoke.mjs)
fi
if [[ -f tests/operations/archive-web/run.py ]]; then
  python3 -B tests/operations/archive-web/run.py --binary "$work/finder" --out "$work/archive-web"
fi
if [[ "$(uname -s)" == Darwin ]]; then
  xcodebuild -project apps/apple/WebFinder.xcodeproj -scheme WebFinder \
    -configuration Release -destination generic/platform=iOS \
    -derivedDataPath "$work/apple" CODE_SIGNING_ALLOWED=NO build
fi
