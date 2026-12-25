#!/usr/bin/env bash
set -euo pipefail

if [[ ! ${VERSION:-} =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
    echo 'Set VERSION to a stable tag, for example make release VERSION=v0.2.0' >&2
    exit 1
fi

case "$(uname -sm)" in
    'Linux x86_64') native_arch=amd64 ;;
    'Linux aarch64') native_arch=arm64 ;;
    *) echo 'Run release packaging on Linux amd64 or arm64.' >&2; exit 1 ;;
esac

commit=$(git rev-parse HEAD)
commit_time=$(git show -s --format=%ct "$commit")
stage=$(mktemp -d)
server_pid=
cleanup() {
    if [[ -n $server_pid ]]; then
        kill -TERM "$server_pid" 2>/dev/null || true
        wait "$server_pid" || true
    fi
    rm -r -- "$stage"
}
trap cleanup EXIT

archives=()
expected_files=$'Switchyard\nLICENSE\nswitchyard.json'
for arch in amd64 arm64; do
    bundle="$stage/bundle-$arch"
    unpacked="$stage/unpacked-$arch"
    archive="switchyard_${VERSION}_linux_${arch}.tar.gz"
    mkdir "$bundle" "$unpacked"
    CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -buildvcs=false \
        -ldflags "-X main.version=$VERSION -X main.commit=$commit" \
        -o "$bundle/Switchyard" ./cmd/switchyard/
    cp LICENSE "$bundle/LICENSE"
    cp examples/release.json "$bundle/switchyard.json"
    chmod 0755 "$bundle/Switchyard"
    chmod 0644 "$bundle/LICENSE" "$bundle/switchyard.json"
    tar --format=ustar --mtime="@$commit_time" --owner=0 --group=0 --numeric-owner \
        -czf "$stage/$archive" -C "$bundle" Switchyard LICENSE switchyard.json
    [[ $(tar -tzf "$stage/$archive") == "$expected_files" ]]
    tar -xzf "$stage/$archive" -C "$unpacked"
    case "$arch" in
        amd64) expected_arch=x86-64 ;;
        arm64) expected_arch=aarch64 ;;
    esac
    binary_type=$(file -b "$unpacked/Switchyard")
    if [[ $binary_type != "ELF 64-bit"*"$expected_arch"* ]]; then
        echo "Unexpected binary type for $arch: $binary_type" >&2
        exit 1
    fi
    archives+=("$archive")
done

(
    cd "$stage"
    sha256sum "${archives[@]}" > SHA256SUMS
    sha256sum --check SHA256SUMS
)

native="$stage/unpacked-$native_arch"
go_version=$(go env GOVERSION)
[[ $("$native/Switchyard" version) == "Switchyard $VERSION (commit $commit, $go_version)" ]]
"$native/Switchyard" check -config "$native/switchyard.json"
# Use an ephemeral loopback port for the smoke test.
sed 's/127\.0\.0\.1:8091/127.0.0.1:0/' "$native/switchyard.json" > "$stage/smoke.json"
"$native/Switchyard" -config "$stage/smoke.json" -pidfile "" > "$stage/server.log" 2>&1 &
server_pid=$!
healthy=false
for ((attempt = 0; attempt < 50; attempt++)); do
    address=$(sed -n 's/.*listening on http:\/\/\(127\.0\.0\.1:[0-9][0-9]*\)$/\1/p' "$stage/server.log")
    if [[ -n $address ]] &&
        body=$(curl --noproxy '*' --fail --silent --max-time 1 "http://$address/health") &&
        [[ $body == 'Switchyard is running' ]]; then
        healthy=true
        break
    fi
    kill -0 "$server_pid" 2>/dev/null || break
    sleep 0.1
done
if [[ $healthy != true ]]; then
    cat "$stage/server.log" >&2
    exit 1
fi
kill -TERM "$server_pid"
wait "$server_pid"
server_pid=

mkdir -p dist
for archive in "${archives[@]}" SHA256SUMS; do
    cp "$stage/$archive" dist/
done
echo "Verified Linux archives and checksums in dist/"
