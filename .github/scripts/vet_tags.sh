#!/usr/bin/env bash
# Vets the packages once with every build tag at once, after checking that this covers every
# file a vet per tag would. One vet with live,kind,... takes about 25 s where six took 235 s
# (run 52529082515), and it type-checks the same files only while no file needs a tag to be
# absent (//go:build !kind) and no two tags declare the same name: a missing file fails here,
# a name declared twice fails the vet.
#
#   vet_tags.sh <comma-separated tags> <package patterns...>
set -euo pipefail

tags="$1"
shift
files='{{range .GoFiles}}{{$.Dir}}/{{.}}{{"\n"}}{{end}}{{range .CgoFiles}}{{$.Dir}}/{{.}}{{"\n"}}{{end}}{{range .TestGoFiles}}{{$.Dir}}/{{.}}{{"\n"}}{{end}}{{range .XTestGoFiles}}{{$.Dir}}/{{.}}{{"\n"}}{{end}}'
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

go list -tags "${tags}" -f "${files}" "$@" | sort -u >"${work}/together"
IFS=, read -r -a each <<<"${tags}"
for tag in "${each[@]}"; do
  go list -tags "${tag}" -f "${files}" "$@"
done | sort -u >"${work}/apart"

missing="$(comm -23 "${work}/apart" "${work}/together")"
if [ -n "${missing}" ]; then
  echo "::error::vetting with -tags ${tags} at once skips files that a vet with one of the tags reads; vet those tags apart:"
  echo "${missing}"
  exit 1
fi
echo "-tags ${tags} reads all $(wc -l <"${work}/apart") files of the single-tag vets"
go vet -tags "${tags}" "$@"
