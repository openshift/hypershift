#!/usr/bin/env bash
set -euo pipefail

cache_root=${1:?pass an absolute cache directory}
if [[ "$cache_root" != /* ]]; then
    printf 'CAPI cache directory must be absolute: %s\n' "$cache_root" >&2
    exit 1
fi
version=$(GOWORK=off go list -mod=vendor -m -f '{{.Version}}' sigs.k8s.io/cluster-api)
host_os=$(go env GOHOSTOS)
host_arch=$(go env GOHOSTARCH)
cache="$cache_root/$version-$host_os-$host_arch-loopback"

if [[ -e "$cache" || -L "$cache" ]]; then
    if [[ -x "$cache/core" && -d "$cache/crds" ]]; then
        printf '%s\n' "$cache"
        exit 0
    fi
    printf 'Incomplete CAPI cache at %s; remove it or supply explicit CAPI assets\n' "$cache" >&2
    exit 1
fi

mkdir -p "$cache_root"
staging=$(mktemp -d "$cache_root/.build.XXXXXX")
published=false
trap 'if [[ "$published" == false ]]; then rm -rf -- "$staging"; fi' EXIT
mkdir "$staging/source"

# The full upstream tree contains the nested api module that ./core replaces
# locally. The Go module zip alone cannot build this binary.
printf 'Building CAPI %s for %s/%s (first run)\n' "$version" "$host_os" "$host_arch" >&2
curl --fail --silent --show-error --location \
    "https://codeload.github.com/kubernetes-sigs/cluster-api/tar.gz/refs/tags/$version" |
    tar -xz -C "$staging/source" --strip-components=1
(
    cd "$staging/source"
    # The pinned CAPI binary accepts a webhook port but not a bind address.
    awk '
        /^[[:space:]]*WebhookServer: webhook\.NewServer\($/ { inWebhook = 1 }
        inWebhook && /^[[:space:]]*webhook\.Options\{$/ {
            print
            print "\t\t\t\tHost:     \"127.0.0.1\","
            patched++
            inWebhook = 0
            next
        }
        { print }
        END { if (patched != 1) exit 1 }
    ' core/main.go > core/main.go.hcpsim || {
        printf 'Could not locate the webhook server options in CAPI %s\n' "$version" >&2
        exit 1
    }
    mv core/main.go.hcpsim core/main.go
    GOWORK=off GOFLAGS='' GOOS="$host_os" GOARCH="$host_arch" go build -o "$staging/core" ./core
)
mv "$staging/source/core/config/crd/bases" "$staging/crds"
rm -rf -- "$staging/source"

# Publish binary and CRDs together. Another concurrent build may win the link.
if ln -sn "$staging" "$cache"; then
    published=true
elif [[ ! -x "$cache/core" || ! -d "$cache/crds" ]]; then
    exit 1
fi
printf '%s\n' "$cache"
