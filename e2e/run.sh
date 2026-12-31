#!/usr/bin/env bash
# Copyright 2026 JC-Lab
# SPDX-License-Identifier: EPL-2.0

# End-to-end scenarios for the DuruPages stack. Assumes the stack is already up
# (scripts/e2e-up.sh). Deploys the static and worker fixtures with the duru CLI,
# then asserts behaviour through the router. Prints PASS/FAIL per check, dumps
# diagnostics on any failure, and exits non-zero if anything failed.
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=env.sh
source "${SCRIPT_DIR}/env.sh"

FIXTURES="${REPO_ROOT}/e2e/fixtures"
FAILED=0

c_pass() { printf '  \033[32mPASS\033[0m %s\n' "$*"; }
c_fail() { printf '  \033[31mFAIL\033[0m %s\n' "$*"; FAILED=1; }
scenario() { printf '\n\033[1;36m### %s\033[0m\n' "$*"; }

# curl_get <host> <path> [extra curl args...]
# Populates globals: CODE, BODY (file), HDRS (file), TIME
curl_get() {
  local host="$1" path="$2"; shift 2
  BODY="$(mktemp)"; HDRS="$(mktemp)"
  CODE="$(curl -s --max-time 90 -o "${BODY}" -D "${HDRS}" \
      -w '%{http_code} %{time_total}' -H "Host: ${host}" "$@" "${ROUTER_URL}${path}")"
  TIME="${CODE#* }"; CODE="${CODE%% *}"
}

# Retry a worker request until it returns 200 (covers the cold-start window).
curl_get_worker() {
  local host="$1" path="$2" i
  for i in $(seq 1 12); do
    curl_get "${host}" "${path}"
    [[ "${CODE}" == "200" ]] && return 0
    sleep 3
  done
  return 0
}

dump_diagnostics() {
  scenario "DIAGNOSTICS"
  echo "----- kubectl get pods -A -----";        k3s_kubectl get pods -A -o wide 2>&1 | sed 's/^/  /'
  echo "----- worker pods (describe) -----";      k3s_kubectl describe pods -n "${WORKER_NS}" 2>&1 | tail -60 | sed 's/^/  /'
  echo "----- controller logs (tail) -----";      docker logs --tail 80 durupages-controller 2>&1 | sed 's/^/  /'
  echo "----- router logs (tail) -----";          docker logs --tail 40 durupages-router 2>&1 | sed 's/^/  /'
  echo "----- hub logs (tail) -----";             docker logs --tail 40 durupages-hub 2>&1 | sed 's/^/  /'
  echo "----- worker pod logs (tail) -----"
  for p in $(k3s_kubectl get pods -n "${WORKER_NS}" -o name 2>/dev/null); do
    echo "  == ${p} =="; k3s_kubectl logs -n "${WORKER_NS}" "${p}" 2>&1 | tail -40 | sed 's/^/    /'
  done
}

# ---------------------------------------------------------------------------
# Deploy fixtures.
# ---------------------------------------------------------------------------
scenario "DEPLOY fixtures"
if duru_deploy --dir "${FIXTURES}/static-site" --tenant acme --page static; then
  c_pass "deployed static-site as static.${PAGES_DOMAIN}"
else
  c_fail "deploy static-site"; dump_diagnostics; exit 1
fi
if duru_deploy --dir "${FIXTURES}/worker-site" --tenant acme --page app; then
  c_pass "deployed worker-site as app.${PAGES_DOMAIN}"
else
  c_fail "deploy worker-site"; dump_diagnostics; exit 1
fi

# ---------------------------------------------------------------------------
# Scenario 1: static serving, 404, redirect, custom header.
# ---------------------------------------------------------------------------
scenario "1. Static site (serve / 404 / redirect / header)"

curl_get "static.${PAGES_DOMAIN}" "/"
if [[ "${CODE}" == "200" ]] && grep -q "DURUPAGES_STATIC_INDEX_OK" "${BODY}"; then
  c_pass "GET / -> 200 index.html (${TIME}s)"
else
  c_fail "GET / -> got ${CODE} in ${TIME}s, body: $(head -c120 "${BODY}")"
fi

if grep -qi '^X-Duru-Test: static-header-ok' "${HDRS}"; then
  c_pass "_headers rule applied (X-Duru-Test)"
else
  c_fail "_headers rule missing; headers: $(tr -d '\r' < "${HDRS}" | paste -sd'|')"
fi

curl_get "static.${PAGES_DOMAIN}" "/does-not-exist"
if [[ "${CODE}" == "404" ]] && grep -q "DURUPAGES_STATIC_404_OK" "${BODY}"; then
  c_pass "GET /does-not-exist -> 404 404.html (${TIME}s)"
else
  c_fail "unknown path -> got ${CODE} in ${TIME}s, body: $(head -c120 "${BODY}")"
fi

curl_get "static.${PAGES_DOMAIN}" "/old"
LOC="$(grep -i '^Location:' "${HDRS}" | tr -d '\r' | awk '{print $2}')"
if [[ "${CODE}" == "301" ]] && [[ "${LOC}" == *"/contact.html" ]]; then
  c_pass "GET /old -> 301 Location ${LOC} (${TIME}s)"
else
  c_fail "_redirects rule -> got ${CODE} in ${TIME}s, Location=${LOC}"
fi

# ---------------------------------------------------------------------------
# Scenario 2: worker dynamic path + static passthrough.
# ---------------------------------------------------------------------------
scenario "2. Worker site (dynamic /api/hello + static /)"

curl_get_worker "app.${PAGES_DOMAIN}" "/api/hello"
if [[ "${CODE}" == "200" ]] && grep -q '"message":"hello from worker"' "${BODY}" && grep -q '"version":"v1"' "${BODY}"; then
  c_pass "GET /api/hello -> 200 worker JSON v1 in ${TIME}s (cold start: pod create -> register -> lazy bundle load -> workerd)"
else
  c_fail "GET /api/hello -> got ${CODE} in ${TIME}s, body: $(head -c200 "${BODY}")"
  dump_diagnostics
fi

curl_get "app.${PAGES_DOMAIN}" "/"
if [[ "${CODE}" == "200" ]] && grep -q "DURUPAGES_WORKER_STATIC_INDEX_OK" "${BODY}"; then
  c_pass "GET / (excluded by _routes.json) -> 200 static from router (${TIME}s)"
else
  c_fail "GET / worker-site static -> got ${CODE} in ${TIME}s, body: $(head -c120 "${BODY}")"
fi

# ---------------------------------------------------------------------------
# Scenario 3: redeploy worker -> response changes, pod kept (restartCount 0).
# ---------------------------------------------------------------------------
scenario "3. Redeploy worker (in-place bundle swap, pod preserved)"

POD_BEFORE="$(k3s_kubectl get pods -n "${WORKER_NS}" -l durupages.io/tenant-id=acme -o jsonpath='{.items[0].metadata.name}' 2>/dev/null)"
RC_BEFORE="$(k3s_kubectl get pods -n "${WORKER_NS}" -l durupages.io/tenant-id=acme -o jsonpath='{.items[0].status.containerStatuses[0].restartCount}' 2>/dev/null)"
echo "  pod before redeploy: ${POD_BEFORE} (restartCount=${RC_BEFORE})"

V2="$(mktemp -d)"
cp -a "${FIXTURES}/worker-site/." "${V2}/"
sed -i 's/version: "v1"/version: "v2"/' "${V2}/_worker.js"
if ! grep -q 'version: "v2"' "${V2}/_worker.js"; then
  c_fail "fixture mutation for v2 did not apply"; exit 1
fi
if duru_deploy --dir "${V2}" --tenant acme --page app; then
  c_pass "redeployed worker-site (v2)"
else
  c_fail "redeploy worker-site v2"
fi

# Poll until the new deployment's output is observed (lease carries new deploymentId).
V2_OK=0
for _ in $(seq 1 12); do
  curl_get "app.${PAGES_DOMAIN}" "/api/hello"
  if [[ "${CODE}" == "200" ]] && grep -q '"version":"v2"' "${BODY}"; then V2_OK=1; break; fi
  sleep 2
done
if [[ "${V2_OK}" == "1" ]]; then
  c_pass "GET /api/hello -> now returns v2 in ${TIME}s (workerd graceful swap)"
else
  c_fail "worker response did not change to v2; last request ${TIME}s, body: $(head -c200 "${BODY}")"
fi

POD_AFTER="$(k3s_kubectl get pods -n "${WORKER_NS}" -l durupages.io/tenant-id=acme -o jsonpath='{.items[0].metadata.name}' 2>/dev/null)"
RC_AFTER="$(k3s_kubectl get pods -n "${WORKER_NS}" -l durupages.io/tenant-id=acme -o jsonpath='{.items[0].status.containerStatuses[0].restartCount}' 2>/dev/null)"
echo "  pod after redeploy:  ${POD_AFTER} (restartCount=${RC_AFTER})"
if [[ -n "${POD_BEFORE}" && "${POD_BEFORE}" == "${POD_AFTER}" && "${RC_AFTER}" == "0" ]]; then
  c_pass "same pod reused, restartCount 0 (no pod deletion/restart across redeploy)"
else
  c_fail "pod changed or restarted: before=${POD_BEFORE}/${RC_BEFORE} after=${POD_AFTER}/${RC_AFTER}"
fi

# ---------------------------------------------------------------------------
# Scenario 4: second request is served from the already-loaded worker (fast,
# no bundle re-download). Best effort.
# ---------------------------------------------------------------------------
scenario "4. Warm request latency / no re-download (best effort)"

curl_get "app.${PAGES_DOMAIN}" "/api/hello"
echo "  warm /api/hello: code=${CODE} time=${TIME}s"
# A warm, already-loaded worker should answer well under a second.
if [[ "${CODE}" == "200" ]] && awk "BEGIN{exit !(${TIME} < 2.0)}"; then
  c_pass "warm request served fast (${TIME}s) without re-download"
else
  c_fail "warm request slow/failed: code=${CODE} time=${TIME}s"
fi
echo "  hub bundle activity:"
docker logs durupages-hub 2>&1 | grep -iE "bundle|GET /|download" | tail -8 | sed 's/^/    /' || true

# ---------------------------------------------------------------------------
# Scenario 5: a binding reaches a private address, the page itself does not.
# ---------------------------------------------------------------------------
scenario "5. Binding to a server on the private network"

PG_ADDRESS="$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' durupages-postgres):5432"
if duru_deploy --dir "${FIXTURES}/bindings-site" --tenant acme --page bound; then
  c_pass "deployed bindings-site (tenant=acme, page=bound)"
else
  c_fail "deploy bindings-site"
fi
# This stack has no admin API, so configure the page where it is stored.
psql_out="$(docker exec -i durupages-postgres psql -qAt -U duru duru 2>&1 <<SQL
UPDATE pages SET config = '{
  "env": {"DB_ADDRESS": "${PG_ADDRESS}"},
  "secret": {"DB_PASSWORD": "duru"},
  "bindings": [{"name": "DB", "type": "hyperdrive", "address": "${PG_ADDRESS}",
                "database": "duru", "user": "duru", "passwordSecret": "DB_PASSWORD"}]
}' WHERE id = 'bound';
SQL
)" || c_fail "configure page bound: ${psql_out}"

curl_get_worker "bound.${PAGES_DOMAIN}" "/"
if [[ "${CODE}" == "200" && "$(cat "${BODY}")" =~ ^\{\"binding\":\"[SN]\",\"direct\":\"refused\"\}$ ]]; then
  c_pass "PostgreSQL answers through the binding, a direct connection is refused (${TIME}s)"
else
  c_fail "bindings -> got ${CODE} in ${TIME}s, body: $(head -c200 "${BODY}")"
  dump_diagnostics
fi

# ---------------------------------------------------------------------------
# Scenario 6: tenants that share a pool, run by a Deployment and an HPA.
# ---------------------------------------------------------------------------
scenario "6. Shared worker pool"

# The chart insists on these even though the pool does not use them.
pool_values=(--set workerJwt.existingSecret=unused --set postgres.existingSecret=unused --set s3.existingSecret=unused --set s3.bucket=unused
  --set sharedPools.free.minReplicas=2 --set workerNamespace="${WORKER_NS}"
  --set sharedPoolDefaults.resources.requests.cpu=50m --set sharedPoolDefaults.resources.requests.memory=64Mi
  --set worker.image.repository="${WORKER_IMAGE%:*}" --set worker.image.tag="${WORKER_IMAGE##*:}"
  --set controller.advertiseAddr="${CONTROLLER_IP}:9440" --set hub.advertiseAddr="http://${HUB_IP}:9080")
if [[ "${E2E_TLS}" == "1" ]]; then
  k3s_kubectl create configmap durupages-ca -n "${WORKER_NS}" --from-file=ca.crt=/dev/stdin --dry-run=client -o yaml < "${CERTS_DIR}/ca.crt" | k3s_kubectl apply -f - >/dev/null
  pool_values+=(--set tls.enabled=true --set tls.controller.existingSecret=unused --set tls.hub.existingSecret=unused --set tls.caSecret.name=unused --set hub.advertiseAddr="https://${HUB_IP}:9080"
    --set sharedPools.free.caConfigMap.name=durupages-ca)
fi
POOL_LABEL="durupages.io/pool=free"
if helm template e2e "${REPO_ROOT}/deploy/chart/durupages" -s templates/shared-pools.yaml "${pool_values[@]}" | k3s_kubectl apply -f - >/dev/null &&
  k3s_kubectl wait -n "${WORKER_NS}" --for=jsonpath='{.status.readyReplicas}'=2 deployment/e2e-durupages-pool-free --timeout=120s >/dev/null; then
  c_pass "pool deployed; the HPA brought it to 2 pods, which joined the controller"
else
  c_fail "the pool did not become ready"
  k3s_kubectl describe hpa,deployment -n "${WORKER_NS}" 2>&1 | tail -40
  dump_diagnostics
fi

for t in shared-a shared-b; do
  duru_deploy --dir "${FIXTURES}/worker-site" --tenant "${t}" --page "${t}" || c_fail "deploy ${t}"
done
docker exec -i durupages-postgres psql -q -U duru duru <<< "UPDATE tenants SET config = '{\"pool\": \"free\"}' WHERE id LIKE 'shared-%';"
for t in shared-a shared-b; do
  curl_get_worker "${t}.${PAGES_DOMAIN}" "/api/hello"
  if [[ "${CODE}" == "200" ]]; then c_pass "${t} answers from the pool (${TIME}s, first request)"; else
    c_fail "${t} -> got ${CODE}, body: $(head -c200 "${BODY}")"; dump_diagnostics; fi
done
# How many processes of tenants the pool runs.
pool_running() {
  local p n sum=0
  for p in $(k3s_kubectl get pods -n "${WORKER_NS}" -l "${POOL_LABEL}" -o jsonpath='{.items[*].metadata.name}'); do
    n="$(k3s_kubectl get --raw "/api/v1/namespaces/${WORKER_NS}/pods/${p}:9090/proxy/metrics" | sed -n 's/^durupages_worker_tenants_running //p')"
    sum=$((sum + n))
  done
  echo "${sum}"
}
own_pods="$(k3s_kubectl get pods -n "${WORKER_NS}" -l 'durupages.io/tenant-id in (shared-a,shared-b)' -o name)"
running="$(pool_running)"
if [[ -z "${own_pods}" && "${running}" == "2" ]]; then
  c_pass "no pods of their own; one process per tenant in the pool"
else
  c_fail "own pods: '${own_pods}', processes in the pool: ${running}, want none and 2"
fi

# Requests that only wait stay on one pod, however many. Ones that compute hold each
# other up there, and the tenant gets a second pod.
load() { # path requests-at-a-time seconds: prints the statuses
  local end=$((SECONDS + $3)) i
  for ((i = 0; i < $2; i++)); do
    (while ((SECONDS < end)); do
      curl -s --max-time 60 -o /dev/null -w '%{http_code}\n' -H "Host: shared-a.${PAGES_DOMAIN}" "${ROUTER_URL}$1"
    done) &
  done
  wait
}
for step in "/api/wait 12 2" "/api/burn 4 3"; do
  read -r path at_once want <<< "${step}"
  statuses="$(load "${path}" "${at_once}" 6)"
  running="$(pool_running)"
  failed="$(grep -vc '^200$' <<< "${statuses}")"
  if [[ "${running}" == "${want}" && "${failed}" == "0" ]]; then
    c_pass "${path}, ${at_once} at a time: $(wc -l <<< "${statuses}") requests, tenant on $((running - 1)) pod(s)"
  else
    c_fail "${path}: ${running} processes in the pool, want ${want}; ${failed} requests failed"
    dump_diagnostics
  fi
done

# Requests that keep coming while something is done to the stack. Each page gets one
# after the other.
traffic_start() { # page...
  local t
  TRAFFIC="$(mktemp -d)"; TRAFFIC_PIDS=()
  for t in "$@"; do
    (while [[ ! -e "${TRAFFIC}/stop" ]]; do
      curl -s --max-time 60 -o /dev/null -w '%{http_code} %{time_total}\n' -H "Host: ${t}.${PAGES_DOMAIN}" "${ROUTER_URL}/api/hello" >> "${TRAFFIC}/${t}"
      sleep 0.05
    done) & TRAFFIC_PIDS+=($!)
  done
}
traffic_stop() { # what happened, slowest answer allowed in seconds
  local total failed slowest
  touch "${TRAFFIC}/stop"; wait "${TRAFFIC_PIDS[@]}"; rm "${TRAFFIC}/stop"
  total="$(cat "${TRAFFIC}"/* | wc -l)"
  failed="$(cat "${TRAFFIC}"/* | grep -vc '^200 ')"
  slowest="$(cat "${TRAFFIC}"/* | cut -d' ' -f2 | sort -g | tail -1)"
  if [[ "${total}" -gt 50 && "${failed}" == "0" ]] && awk "BEGIN{exit !(${slowest} < $2)}"; then
    c_pass "$1: ${total} requests, none failed, the slowest took ${slowest}s"
  else
    c_fail "$1: ${failed} of ${total} requests failed, the slowest took ${slowest}s ($(cut -d' ' -f1 "${TRAFFIC}"/* | sort | uniq -c | tr '\n' ' '))"
    dump_diagnostics
  fi
}

traffic_start shared-a shared-b
before="$(k3s_kubectl get pods -n "${WORKER_NS}" -l "${POOL_LABEL}" -o name | sort)"
k3s_kubectl rollout restart -n "${WORKER_NS}" deployment/e2e-durupages-pool-free >/dev/null
k3s_kubectl rollout status -n "${WORKER_NS}" deployment/e2e-durupages-pool-free --timeout=120s >/dev/null || c_fail "rollout did not finish"
for p in ${before}; do k3s_kubectl wait -n "${WORKER_NS}" --for=delete "${p}" --timeout=90s >/dev/null 2>&1; done
sleep 1
traffic_stop "all pods of the pool replaced" 10

# ---------------------------------------------------------------------------
# Scenario 7: sites go on while parts of the platform are gone.
# ---------------------------------------------------------------------------
scenario "7. Controller and worker pods disappear"

app_pod() { k3s_kubectl get pods -n "${WORKER_NS}" -l durupages.io/tenant-id=acme --field-selector=status.phase=Running -o jsonpath='{.items[*].metadata.name}'; }

curl_get "static.${PAGES_DOMAIN}" "/"
curl_get_worker "app.${PAGES_DOMAIN}" "/api/hello"
pod="$(app_pod)"
traffic_start app shared-a
sleep 1
stopping=${SECONDS}
docker stop -t 30 durupages-controller >/dev/null
stopping=$((SECONDS - stopping))
sleep 14 # longer than routers cache a host
curl_get "static.${PAGES_DOMAIN}" "/"
if [[ "${CODE}" == "200" ]]; then c_pass "static page without a controller (${TIME}s)"; else c_fail "static page without a controller -> ${CODE}"; fi
docker start durupages-controller >/dev/null
sleep 6
traffic_stop "controller gone for 14s" 5
if ((stopping <= 5)); then c_pass "the controller stopped within ${stopping}s"; else c_fail "the controller took ${stopping}s to stop"; fi
if [[ "$(app_pod)" == "${pod}" ]]; then c_pass "the controller found its worker pod again"; else c_fail "worker pod before: ${pod}, after: $(app_pod)"; fi

traffic_start app
sleep 1
k3s_kubectl delete pod -n "${WORKER_NS}" "${pod}" --wait=false >/dev/null
k3s_kubectl wait -n "${WORKER_NS}" --for=delete "pod/${pod}" --timeout=90s >/dev/null 2>&1
sleep 1
traffic_stop "worker pod deleted" 5

pod="$(app_pod)"
traffic_start app
sleep 1
k3s_kubectl delete pod -n "${WORKER_NS}" "${pod}" --force --grace-period=0 >/dev/null 2>&1
sleep 12
traffic_stop "worker pod killed" 12

# The address of the pod goes dead without a FIN or RST, as when its machine or
# microVM is gone: nothing tells the router that its connections are.
silence() { # add|del pod-ip...
  local ip op="$1"; shift
  for ip in "$@"; do
    docker exec "${K3S_CTR}" ip rule "${op}" from "${ip}" blackhole &&
      docker exec "${K3S_CTR}" ip rule "${op}" to "${ip}" blackhole || c_fail "ip rule ${op} ${ip}"
  done
}
vanish() { # description, command...
  local what="$1" ips posts failed slowest noticed; shift
  noticed="$(docker logs durupages-router 2>&1 | grep -c "no longer answers")"
  read -ra pods <<< "$(app_pod)"
  read -ra ips <<< "$(k3s_kubectl get pods -n "${WORKER_NS}" "${pods[@]}" -o jsonpath='{.items[*].status.podIP}{.status.podIP}')"
  ((${#ips[@]} > 0 && ${#ips[@]} == ${#pods[@]})) || c_fail "addresses of ${pods[*]}: ${ips[*]}"
  traffic_start app
  posts="$(mktemp)"
  (while [[ ! -e "${TRAFFIC}/stop" ]]; do
    curl -s --max-time 60 -o /dev/null -w '%{http_code} %{time_total}\n' -d x=1 -H "Host: app.${PAGES_DOMAIN}" "${ROUTER_URL}/api/hello" >> "${posts}"
    sleep 0.05
  done) & TRAFFIC_PIDS+=($!)
  sleep 1
  silence add "${ips[@]}"
  "$@" >/dev/null 2>&1
  sleep 20
  traffic_stop "${what}" 12
  # It is unknown whether the pod got to a POST, so that one may fail, but soon.
  failed="$(grep -vc '^200 ' "${posts}")"
  slowest="$(cut -d' ' -f2 "${posts}" | sort -g | tail -1)"
  if ((failed <= 1)) && ! grep -q '^000 ' "${posts}" && awk "BEGIN{exit !(${slowest} < 12)}"; then
    c_pass "${what}: $(wc -l < "${posts}") POST requests, ${failed} failed, the slowest took ${slowest}s"
  else
    c_fail "${what}: ${failed} of $(wc -l < "${posts}") POST requests failed, the slowest took ${slowest}s"
  fi
  if (($(docker logs durupages-router 2>&1 | grep -c "no longer answers") > noticed)); then
    c_pass "${what}: the router noticed"
  else
    c_fail "${what}: the router did not notice"
  fi
  silence del "${ips[@]}"
}
delete_app_pods() { k3s_kubectl delete pod -n "${WORKER_NS}" "${pods[@]}" --force --grace-period=0; }
vanish "worker pod deleted and silent" delete_app_pods
vanish "worker pod silent" true

# ---------------------------------------------------------------------------
# Scenario 8 (TLS runs only): prove the traffic between components was actually
# encrypted. Without this the TLS run could pass while silently falling back to
# plaintext, which is precisely the failure mode it exists to catch.
# ---------------------------------------------------------------------------
if [[ "${E2E_TLS}" == "1" ]]; then
  scenario "8. TLS actually in use between components"

  # Not grep -q: it stops reading at the first match, which makes docker logs, and
  # with pipefail the whole pipe, fail when the log is long.
  if docker logs durupages-hub 2>&1 | grep -E '"msg":"bundle HTTP listening".*"tls":true' >/dev/null; then
    c_pass "hub bundle listener served TLS"
  else
    c_fail "hub bundle listener did not report TLS: $(docker logs durupages-hub 2>&1 | grep -m1 'bundle HTTP listening')"
  fi

  if docker logs durupages-hub 2>&1 | grep -E '"msg":"log ingest gRPC listening".*"tls":true' >/dev/null; then
    c_pass "hub log ingest listener served TLS"
  else
    c_fail "hub log ingest listener did not report TLS"
  fi

  if docker logs durupages-controller 2>&1 | grep "tls=true" >/dev/null; then
    c_pass "controller gRPC served TLS"
  else
    c_fail "controller did not report TLS: $(docker logs durupages-controller 2>&1 | grep -m1 'controller listening')"
  fi

  # The worker is the end that proves it end to end: it was configured to
  # verify, and the scenarios above only passed because its handshakes with the
  # controller (registration) and the hub (bundle download) succeeded.
  WORKER_TLS_LINE=""
  for p in $(k3s_kubectl get pods -n "${WORKER_NS}" -o name 2>/dev/null); do
    line="$(k3s_kubectl logs -n "${WORKER_NS}" "${p}" 2>/dev/null | grep -m1 'client TLS configured' || true)"
    [[ -n "${line}" ]] && WORKER_TLS_LINE="${line}" && break
  done
  if [[ -z "${WORKER_TLS_LINE}" ]]; then
    c_fail "no worker pod reported its TLS configuration; the pod may predate TLS support"
  elif echo "${WORKER_TLS_LINE}" | grep -q '"controller":true' && echo "${WORKER_TLS_LINE}" | grep -q '"hub":true'; then
    c_pass "worker verified the controller and the hub over TLS"
    echo "    ${WORKER_TLS_LINE}"
  else
    c_fail "worker ran with TLS off on at least one hop: ${WORKER_TLS_LINE}"
  fi
fi

# ---------------------------------------------------------------------------
# Result.
# ---------------------------------------------------------------------------
if [[ "${FAILED}" -ne 0 ]]; then
  dump_diagnostics
  printf '\n\033[1;31mE2E RESULT: FAIL\033[0m\n'
  exit 1
fi
printf '\n\033[1;32mE2E RESULT: PASS\033[0m\n'
