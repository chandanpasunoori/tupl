#!/usr/bin/env bash
# Builds a release's archives of the tupl server and CLI, as make tupl builds
# it (with the playground): Linux, macOS and Windows, each for amd64 and
# arm64, each with LICENSE, NOTICE and README.md, and a checksums file. Run it
# from a clean checkout of the tag: the binaries take their version from it,
# so `tupl version` prints the tag. The Release workflow runs it.
# Usage: scripts/release.sh vX.Y.Z OUTDIR
set -euo pipefail

fail() {
	echo "release: $*" >&2
	exit 1
}

[[ $# -eq 2 ]] || {
	echo "usage: scripts/release.sh vX.Y.Z OUTDIR" >&2
	exit 2
}
tag=$1
out=$2

[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "$tag is not a tag like v1.2.3"
cd "$(git rev-parse --show-toplevel)"
root=$(pwd -P)
[[ $(git rev-parse HEAD) == "$(git rev-parse -q --verify "refs/tags/$tag^{commit}")" ]] ||
	fail "this checkout is not at $tag"
[[ -z $(git status --porcelain) ]] ||
	fail "this checkout has changes, so the binaries would say +dirty"
mkdir -p "$out"
out=$(cd "$out" && pwd -P)
case "$out/" in
"$root"/*) fail "$out is inside the checkout, which the builds after the first would then call +dirty" ;;
esac
[[ -z $(ls -A "$out") ]] || fail "$out is not empty"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

make site
[[ -z $(git status --porcelain) ]] || fail "make site changed files git tracks"

version=${tag#v}
hostos=$(go env GOHOSTOS)
hostarch=$(go env GOHOSTARCH)
ran=
for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do
	os=${target%/*}
	arch=${target#*/}
	name=tupl_${version}_${os}_${arch}
	exe=tupl
	if [[ $os == windows ]]; then exe=tupl.exe; fi
	mkdir "$work/$name"
	bin=$work/$name/$exe
	CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -tags playground -ldflags='-s -w' -o "$bin" ./cmd/tupl

	# Every binary, whatever it runs on, says what it was built from.
	info=$(go version -m "$bin")
	got=$(awk '$1 == "mod" { print $3 }' <<<"$info")
	[[ $got == "$tag" ]] || fail "$name says it is ${got:-unversioned}, not $tag"
	awk '$1 == "build" && $2 == "-tags=playground" { found = 1 } END { exit !found }' <<<"$info" ||
		fail "$name was built without the playground"
	if [[ $os == "$hostos" && $arch == "$hostarch" ]]; then
		said=$("$bin" version)
		[[ $said == "tupl $tag "* ]] || fail "$name's tupl version printed \"$said\""
		ran=$name
	fi

	cp LICENSE NOTICE README.md "$work/$name/"
	if [[ $os == windows ]]; then
		(cd "$work" && zip -q -r -X "$out/$name.zip" "$name")
	else
		tar -C "$work" -czf "$out/$name.tar.gz" "$name"
	fi
done
[[ -n $ran ]] || fail "none of the builds runs on $hostos/$hostarch, so none was run"

cd "$out"
sums=tupl_${version}_checksums.txt
if command -v sha256sum >/dev/null; then
	sha256sum -- *.tar.gz *.zip >"$sums"
else
	shasum -a 256 -- *.tar.gz *.zip >"$sums"
fi
echo "release: $tag in $out, $ran run"
ls -l "$out"
