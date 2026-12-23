#!/usr/bin/env bash
set -euo pipefail
repo=${1:?path to Agent Sandbox Git clone required}
harness="$(cd "$(dirname "$0")" && pwd)/sandbox_kind_worker_test.go"
base=6a4704c9020f12aa97c3d80dddc951773ce7053f
head=fe4200c6d58774e1020de11e8a9b957b86b4b12e
cluster=agent-sandbox-worker-qa
for bin in docker kind kubectl go git; do
  command -v "$bin" >/dev/null || { echo "Required runtime tool not available: $bin" >&2; exit 2; }
done
docker info >/dev/null
if kind get clusters | grep -Fxq "$cluster"; then
  echo "Refusing to reuse or delete existing cluster: $cluster" >&2; exit 2
fi
test "$(git -C "$repo" rev-parse "$head^")" = "$base"
temp=$(mktemp -d)
created=0
cleanup() {
  if [ "$created" = 1 ]; then kind delete cluster --name "$cluster"; fi
  git -C "$repo" worktree remove --force "$temp/baseline" 2>/dev/null || true
  git -C "$repo" worktree remove --force "$temp/patched" 2>/dev/null || true
  rm -rf "$temp"
}
trap cleanup EXIT
cat > "$temp/kind.yaml" <<'YAML'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
- role: control-plane
- role: worker
YAML
export KUBECONFIG="$temp/kubeconfig"
created=1
kind create cluster --name "$cluster" --kubeconfig "$KUBECONFIG" --config "$temp/kind.yaml" --wait 180s --image kindest/node:v1.36.1@sha256:3489c7674813ba5d8b1a9977baea8a6e553784dab7b84759d1014dbd78f7ebd5
test "$(kubectl config current-context)" = "kind-$cluster"
kubectl wait nodes --all --for=condition=Ready --timeout=120s
kubectl label node "$cluster-worker" qa.agents.x-k8s.io/worker=true
# Pull before bounded reconcile tests, then keep all test workloads on the worker.
docker pull registry.k8s.io/pause:3.10
kind load docker-image --name "$cluster" registry.k8s.io/pause:3.10
git -C "$repo" worktree add --detach "$temp/patched" "$head"
git -C "$repo" worktree add --detach "$temp/baseline" "$base"
kubectl apply -f "$temp/patched/k8s/crds/agents.x-k8s.io_sandboxes.yaml"
kubectl wait crd/sandboxes.agents.x-k8s.io --for=condition=Established --timeout=90s
for version in baseline patched; do cp "$harness" "$temp/$version/controllers/"; done
(run_baseline=0
 cd "$temp/baseline"
 go test -p 2 -tags integration ./controllers -run '^TestKindWorkerSuspendMissingPod$' -count=1 -v > "$temp/baseline.log" 2>&1 || run_baseline=$?
 cat "$temp/baseline.log"
 test "$run_baseline" != 0
 grep -Fq 'failed to delete pod: pods "gone-404" not found' "$temp/baseline.log"
 grep -Fq 'Pod gone-404 ran Ready on worker agent-sandbox-worker-qa-worker' "$temp/baseline.log"
 test "$(grep -c -- '--- FAIL: TestKindWorkerSuspendMissingPod/' "$temp/baseline.log")" = 1
)
(cd "$temp/patched"
 go test -p 2 -tags integration ./controllers -run '^TestKindWorkerSuspendMissingPod$' -count=1 -v | tee "$temp/patched.log"
 grep -Fq 'Pod gone-404 ran Ready on worker agent-sandbox-worker-qa-worker' "$temp/patched.log"
)
