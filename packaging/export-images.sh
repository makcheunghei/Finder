#!/bin/sh
# Export two single-platform Docker-loadable archives from the public checkout.
set -eu
root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
output=${1:-"$PWD"}
revision=${FINDER_REVISION:-build-23}
case "$revision" in ''|*[!A-Za-z0-9._-]*) echo "Invalid public revision" >&2; exit 2;; esac
mkdir -p "$output"
output=$(cd "$output" && pwd)
scratch=$(mktemp -d "$output/.web-finder-export.XXXXXX")
trap 'rm -rf "$scratch"' EXIT
trap 'exit 1' HUP INT TERM
for arch in amd64 arm64; do
    name="web-finder-0.10.0-linux-$arch"
    docker buildx build --platform "linux/$arch" --provenance=false --sbom=false \
        --build-arg "SOURCE_DATE_EPOCH=0" --build-arg "FINDER_REVISION=$revision" \
        --tag web-finder:0.10.0 --output "type=docker,rewrite-timestamp=true,dest=$scratch/$name.tar" "$root"
    gzip -n -1 -c "$scratch/$name.tar" > "$scratch/$name.tar.gz"
    rm "$scratch/$name.tar"
done
for archive in "$scratch"/*.tar.gz; do mv -f "$archive" "$output/"; done
