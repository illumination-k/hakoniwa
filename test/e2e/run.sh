#!/usr/bin/env bash
# Kubernetes e2e smoke test: build the hakoniwa image, load it into the
# local kind cluster (when kind is in use), run deploy/job.yaml as a Job and
# assert that `hakoniwa version` prints the version line.
#
# Prerequisites: docker, kubectl pointing at a cluster; kind is optional but
# is what CI uses (.github/workflows/e2e_k8s.yml). Environment:
#   IMAGE              image tag to build and run (default: hakoniwa:e2e,
#                      must match deploy/job.yaml)
#   KIND_CLUSTER_NAME  kind cluster to load the image into (default: the
#                      first cluster reported by `kind get clusters`)
set -euo pipefail

cd "$(dirname "$0")/../.."

IMAGE="${IMAGE:-hakoniwa:e2e}"
JOB="hakoniwa-e2e-version"

docker build -t "${IMAGE}" .

if command -v kind >/dev/null 2>&1 && [ -n "$(kind get clusters 2>/dev/null)" ]; then
	cluster="${KIND_CLUSTER_NAME:-$(kind get clusters | head -n 1)}"
	kind load docker-image "${IMAGE}" --name "${cluster}"
fi

kubectl delete job "${JOB}" --ignore-not-found
kubectl apply -f deploy/job.yaml
kubectl wait --for=condition=complete "job/${JOB}" --timeout=180s

logs="$(kubectl logs "job/${JOB}")"
echo "${logs}"
grep -q '^hakoniwa ' <<<"${logs}"
echo "e2e passed: hakoniwa version ran on Kubernetes"
