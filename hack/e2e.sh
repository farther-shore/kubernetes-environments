#!/usr/bin/env bash
# End-to-end test: a throwaway kind cluster, the operator installed from the
# chart, and test/e2e driving it. Everything outside the cluster is faked
# inside it: the Git host, the database providers, the Farther Shore API and
# the connector.
#
#   ./hack/e2e.sh                 # create cluster, test, delete cluster
#   KEEP_CLUSTER=1 ./hack/e2e.sh  # leave the cluster up afterwards
#
# Needs docker, kind, kubectl, helm and go.
set -euo pipefail

cd "$(dirname "$0")/.."

CLUSTER="${KIND_CLUSTER:-envop-core}"
IMG="${IMG:-kubernetes-environments:e2e}"
FAKEGIT_IMG="${FAKEGIT_IMG:-environments-fakegit:e2e}"
FAKES_IMG="${FAKES_IMG:-environments-fakes:e2e}"
FAKECONNECTOR_IMG="${FAKECONNECTOR_IMG:-environments-fakeconnector:e2e}"
SERVICE_IMG="registry.k8s.io/e2e-test-images/agnhost:2.53"
WORK="$(mktemp -d)"
export KUBECONFIG="$WORK/kubeconfig"
FORWARD_PID=""
FAKES_FORWARD_PID=""

cleanup() {
  status=$?
  if [ -n "$FORWARD_PID" ]; then kill "$FORWARD_PID" 2>/dev/null || true; fi
  if [ -n "$FAKES_FORWARD_PID" ]; then kill "$FAKES_FORWARD_PID" 2>/dev/null || true; fi
  if [ "$status" -ne 0 ]; then
    echo "--- operator log (last 80 lines) ---"
    kubectl -n environments-system logs deploy/kubernetes-environments --tail=80 2>/dev/null || true
    echo "--- environments ---"
    kubectl get environments -o wide 2>/dev/null || true
    kubectl get environments -o jsonpath='{range .items[*]}{.metadata.name}{": "}{range .status.conditions[*]}{.type}={.status} {.message}{"; "}{end}{"\n"}{end}' 2>/dev/null || true
    echo "--- pods ---"
    kubectl get pods -A 2>/dev/null | grep -v kube-system || true
  fi
  if [ "${KEEP_CLUSTER:-}" = "1" ]; then
    echo "cluster kept: kind export kubeconfig --name $CLUSTER"
  else
    kind delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true
  fi
  rm -rf "$WORK"
  exit "$status"
}
trap cleanup EXIT

if kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  echo "kind cluster '$CLUSTER' already exists; refusing to reuse it" >&2
  trap - EXIT
  rm -rf "$WORK"
  exit 1
fi

echo "==> building images"
docker build -q -t "$IMG" .
docker build -q -t "$FAKEGIT_IMG" --build-arg TARGET=./test/fakegit/cmd .
docker build -q -t "$FAKES_IMG" --build-arg TARGET=./test/fakes/cmd .
docker build -q -t "$FAKECONNECTOR_IMG" --build-arg TARGET=./test/fakeconnector/cmd .

echo "==> creating kind cluster $CLUSTER"
kind create cluster --name "$CLUSTER" --kubeconfig "$KUBECONFIG" --wait 120s
kind load docker-image "$IMG" "$FAKEGIT_IMG" "$FAKES_IMG" "$FAKECONNECTOR_IMG" --name "$CLUSTER"
# Preloading the services' image keeps the test independent of pull speed;
# if it cannot be loaded the nodes pull it themselves.
(docker pull -q "$SERVICE_IMG" && kind load docker-image "$SERVICE_IMG" --name "$CLUSTER") ||
  echo "could not preload $SERVICE_IMG; the cluster will pull it"

echo "==> starting the fake Git host"
kubectl create namespace fakegit
kubectl -n fakegit create deployment fakegit --image="$FAKEGIT_IMG" --port=8080
kubectl -n fakegit expose deployment fakegit --port=8080
kubectl -n fakegit rollout status deployment/fakegit --timeout=120s
FORWARD_PORT="${FORWARD_PORT:-18473}"
kubectl -n fakegit port-forward service/fakegit "$FORWARD_PORT:8080" >"$WORK/port-forward.log" 2>&1 &
FORWARD_PID=$!
for _ in $(seq 1 50); do
  curl -fsS "http://127.0.0.1:$FORWARD_PORT/healthz" >/dev/null 2>&1 && break
  sleep 0.2
done

echo "==> starting the other fakes (database providers, Farther Shore API)"
kubectl create namespace fakes
kubectl -n fakes create deployment fakes --image="$FAKES_IMG" --port=8080
kubectl -n fakes expose deployment fakes --port=8080
kubectl -n fakes rollout status deployment/fakes --timeout=120s
FAKES_FORWARD_PORT="${FAKES_FORWARD_PORT:-18474}"
kubectl -n fakes port-forward service/fakes "$FAKES_FORWARD_PORT:8080" >"$WORK/fakes-port-forward.log" 2>&1 &
FAKES_FORWARD_PID=$!
for _ in $(seq 1 50); do
  curl -fsS "http://127.0.0.1:$FAKES_FORWARD_PORT/healthz" >/dev/null 2>&1 && break
  sleep 0.2
done

echo "==> running the test"
E2E_FAKES_ADMIN_URL="http://127.0.0.1:$FAKES_FORWARD_PORT" \
E2E_FAKES_CLUSTER_URL="http://fakes.fakes.svc:8080" \
E2E_CONNECTOR_IMAGE="$FAKECONNECTOR_IMG" \
E2E_FAKEGIT_ADMIN_URL="http://127.0.0.1:$FORWARD_PORT" \
E2E_FAKEGIT_CLUSTER_URL="http://fakegit.fakegit.svc:8080" \
E2E_IMAGE="$IMG" \
E2E_SERVICE_IMAGE="$SERVICE_IMG" \
E2E_CHART="$PWD/chart" \
  go test -tags e2e -count=1 -timeout 30m -v ./test/e2e/
