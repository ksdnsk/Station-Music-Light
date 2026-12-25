#!/bin/sh
set -eu
cd "$(dirname "$0")"
export LC_ALL=C
umask 022
version=$(awk '/^version:/ {print $2}' yam.yaml)
plugin=$(awk -F'"' '/^version =/ {print $2}' plugin.toml)
models=$(sed -n 's/^targets: \[\(.*\)\]/\1/p' yam.yaml | tr -d '\",')
case "$version" in ''|*[!0-9A-Za-z.+-]*|.*) echo 'Invalid package version' >&2; exit 1;; esac
[ "$version" = "$plugin" ] || { echo 'Plugin and package versions differ' >&2; exit 1; }
grep -Fxq 'depends: ["yam/luna >=0.2.43"]' yam.yaml || { echo 'Unexpected Luna requirement' >&2; exit 1; }
expected='bergamot cucumber mango orion pickle plum yandexmicro yandexmidi yandexmini yandexmini_2 yandexplum yandexstation_2'
[ "$models" = "$expected" ] || { echo 'Check package targets' >&2; exit 1; }
for part in panel/web.toml panel/command.toml; do
    grep -Fxq "version = \"$version\"" "$part" || { echo "Check $part version" >&2; exit 1; }
done
test -s panel/main.lua && test -s panel/index.html || exit 1
if [ "${1:-}" = --check ]; then exit 0; fi
: "${YAM_PROFILES:?set YAM_PROFILES to the YAM platforms directory}"
: "${DIST_DIR:=dist}"
: "${SOURCE_DATE_EPOCH:=0}"
out=$DIST_DIR/$version
if [ -e "$out" ]; then
    echo "$out already exists; choose an empty DIST_DIR for a new build" >&2
    exit 1
fi
mkdir -p "$DIST_DIR" build
stage=$(mktemp -d build/.pack.XXXXXX)
trap 'rm -rf -- "$stage"' EXIT
packages=$(mktemp -d "$DIST_DIR/.packages.XXXXXX")
trap 'rm -rf -- "$stage" "$packages"' EXIT
# yam-publish reads file times and modes from the source. Normalize only
# the staging copies; never touch source timestamps or repack an old ELF.
mkdir "$stage/licenses" "$stage/panel"
cp panel/web.toml panel/command.toml panel/main.lua panel/index.html "$stage/panel/"
cp yam.yaml plugin.toml LICENSE "$stage/"
cp licenses/x-sys.txt "$stage/licenses/"
find "$stage" -type f -exec chmod 644 {} +
for pair in 'arm64 aarch64-unknown-linux-musl' 'arm armv7-unknown-linux-musleabihf'; do
    set -- $pair
    mkdir -p "$stage/build/$2" "build/$2"
    for target in music-light music-command; do
        src=.
        if [ "$target" = music-command ]; then src=./cmd/music-command; fi
        binary="$stage/build/$2/$target"
        CGO_ENABLED=0 GOOS=linux GOARCH=$1 GOARM=7 go build -trimpath -buildvcs=false -ldflags='-s -w' -o "$binary" "$src"
        upx --best --lzma "$binary"
        upx -t "$binary"
        install -m 755 "$binary" "build/$2/$target"
    done
done
find "$stage" -type f -exec touch -d "@$SOURCE_DATE_EPOCH" {} +
for model in $models; do
    yam-publish check --source "$stage" --platform "$model" --profiles "$YAM_PROFILES"
    file="$packages/music-light-$version-$model.yampkg"
    yam-publish pack --source "$stage" --platform "$model" --profiles "$YAM_PROFILES" --output "$file"
    test -s "$file"
done
(cd "$packages" && sha256sum ./*.yampkg > SHA256SUMS && sha256sum -c SHA256SUMS)
chmod 755 "$packages"
mv -T "$packages" "$out"
