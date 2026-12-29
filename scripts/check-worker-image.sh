#!/usr/bin/env bash
# Copyright 2026 JC-Lab
# SPDX-License-Identifier: EPL-2.0

# Usage: check-worker-image.sh <image> [platform]
# Serves one request with the workerd in a worker image. `workerd --version` is
# not enough: it succeeds in an image where `workerd serve` refuses to start.
set -euo pipefail

image="$1" platform="${2:-linux/amd64}"
dir="$(mktemp -d)"
trap 'docker rm -f "${ctr:-}" >/dev/null 2>&1; rm -rf "$dir"' EXIT
cat > "$dir/config.capnp" <<'CONFIG'
using Workerd = import "/workerd/workerd.capnp";
const config :Workerd.Config = (
  services = [ ( name = "main", worker = (
    modules = [ ( name = "index.js", esModule = "export default { fetch() { return new Response('ready') } }" ) ],
    compatibilityDate = "2024-09-23" ) ) ],
  sockets = [ ( name = "http", address = "*:8080", http = (), service = "main" ) ]
);
CONFIG
chmod 755 "$dir" && chmod 644 "$dir/config.capnp"

ctr="$(docker run -d --platform "$platform" -p 127.0.0.1::8080 -v "$dir:/check:ro" \
  --entrypoint /usr/local/bin/workerd "$image" serve /check/config.capnp)"
url="http://$(docker port "$ctr" 8080/tcp | head -1)/"
for _ in $(seq 60); do
  if [[ "$(curl -s --max-time 5 "$url")" == ready ]]; then
    echo "$image ($platform): workerd serves requests"
    exit 0
  fi
  [[ "$(docker inspect -f '{{.State.Running}}' "$ctr")" == true ]] || break
  sleep 1
done
echo "$image ($platform): workerd did not serve a request" >&2
docker logs "$ctr" >&2
exit 1
