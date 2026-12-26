#!/usr/bin/env bash
# Print the content key of the PostgreSQL route sweep fixtures.
#
# The fixtures are built by the internal/app test binary: its generator
# writes a SQLite library and the product's own restore path loads it into
# PostgreSQL. Everything that can change their content is in that binary's
# build: the Go files, test files and embedded files of every package of this
# module it links, the pinned third-party modules, the Go toolchain and the
# PostgreSQL image. The key covers exactly those inputs, so a change outside
# them (documentation, the web console's sources, workflows) reuses the
# fixtures and any change inside them rebuilds them.
#
# Usage: route-sweep-fixture-key.sh <postgres image>
set -euo pipefail

image=${1:?usage: route-sweep-fixture-key.sh <postgres image>}
root=$(git rev-parse --show-toplevel)
cd "$root"

# Bump when the build or dump procedure changes without a Go change.
procedure=1

files=$(
    go list -deps -test -f '{{if .Module}}{{if .Module.Main}}{{$dir := .Dir}}{{range .GoFiles}}{{$dir}}/{{.}}
{{end}}{{range .CgoFiles}}{{$dir}}/{{.}}
{{end}}{{range .TestGoFiles}}{{$dir}}/{{.}}
{{end}}{{range .XTestGoFiles}}{{$dir}}/{{.}}
{{end}}{{range .EmbedFiles}}{{$dir}}/{{.}}
{{end}}{{range .TestEmbedFiles}}{{$dir}}/{{.}}
{{end}}{{range .XTestEmbedFiles}}{{$dir}}/{{.}}
{{end}}{{end}}{{end}}' ./internal/app |
        # The test binary's generated main package lives in the build cache.
        grep -F "$root/" | grep -v // | sed "s|^$root/||" | LC_ALL=C sort -u
)
if [[ -z "$files" ]]; then
    echo "route-sweep-fixture-key: go list found no files" >&2
    exit 1
fi

digests=$(printf '%s\n' "$files" | tr '\n' '\0' | xargs -0 sha256sum)
{
    printf 'procedure %s\n' "$procedure"
    printf 'postgres %s\n' "$image"
    printf 'go %s %s/%s\n' "$(go env GOVERSION)" "$(go env GOOS)" "$(go env GOARCH)"
    sha256sum go.mod go.sum scripts/ci/route-sweep-fixture-key.sh
    printf '%s\n' "$digests"
} | sha256sum | cut -d' ' -f1
