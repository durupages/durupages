#!/usr/bin/env bash
# Copyright 2026 JC-Lab
# SPDX-License-Identifier: EPL-2.0

# Builds durupages-workerd: the workerd release pinned in the Dockerfile plus
# patches/. Output: bin/workerd-<amd64|arm64>.
#
# Needs git and bazelisk. Bazel downloads its own compiler and sysroot, so the
# host's do not matter and the binary runs on old glibc versions too.
#
#   DURUPAGES_WORKERD_BUILD_DIR   sources and Bazel output (default .build)
#   DURUPAGES_WORKERD_DISK_CACHE  compiled objects, reused by later builds
#                                 (default ~/.cache/durupages-workerd)
#   DURUPAGES_BUILD_JOBS, DURUPAGES_BUILD_MEM_MB   limits for Bazel
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"

version="$(sed -n 's/^ARG WORKERD_VERSION=//p' ../../Dockerfile)"
work="$(realpath -m "${DURUPAGES_WORKERD_BUILD_DIR:-.build}")"
cache="${DURUPAGES_WORKERD_DISK_CACHE:-$HOME/.cache/durupages-workerd}"
case "$(uname -m)" in
  x86_64) arch=amd64 config=release_linux_x64 ;;
  aarch64) arch=arm64 config=release_linux_arm64 ;;
  *) echo "unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac

src="$work/workerd-$version"
if [[ ! -d "$src" ]]; then
  git clone --depth 1 --branch "v$version" https://github.com/cloudflare/workerd "$src.tmp"
  mv "$src.tmp" "$src"
fi
git -C "$src" reset -q --hard "v$version"
git -C "$src" clean -qfd
git -C "$src" apply "$PWD"/patches/*.patch

# Bazel looks for an Android SDK where these point, and fails if there is none.
# CI runners have them set.
unset "${!ANDROID_@}"

args=(--config="$config" --strip=always --disk_cache="$cache")
# CI runners may come with a remote cache. Ours refuses most uploads, and Bazel
# logs a stack trace for each. The disk cache is enough.
args+=(--remote_cache= --experimental_remote_downloader=)
[[ -z "${DURUPAGES_BUILD_JOBS:-}" ]] || args+=(--jobs="$DURUPAGES_BUILD_JOBS")
[[ -z "${DURUPAGES_BUILD_MEM_MB:-}" ]] || args+=(--local_resources=memory="$DURUPAGES_BUILD_MEM_MB")
(cd "$src" && bazelisk --output_user_root="$work/bazel" build //src/workerd/server:workerd "${args[@]}")

mkdir -p bin
install -m 0755 "$src/bazel-bin/src/workerd/server/workerd" "bin/workerd-$arch"
"bin/workerd-$arch" --version
