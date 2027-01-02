#!/usr/bin/env bash
# Deploys Hakoniwa into a kind cluster and starts the demo on
# http://127.0.0.1:3000. Arguments go to the demo: "-script examples/agents/demo.json"
# replays a script instead of running Claude Code. Ctrl-C ends it and deletes all
# that it deployed.
#
# Needs Claude Code with a login, Docker, Go, kubectl, openssl and a running kind
# cluster, which has to be the current kubectl context.
set -euo pipefail

cd "$(dirname "$0")/../.."

cluster="${KIND_CLUSTER_NAME:-kind}"
if [ "$(kubectl config current-context)" != "kind-${cluster}" ]; then
	echo "the current kubectl context is not kind-${cluster}" >&2
	exit 1
fi

# What is deleted in the end must not be of someone else. hakoniwa-demo is there if
# an earlier run was killed.
if kubectl get namespace hakoniwa-system >/dev/null 2>&1 && ! kubectl get namespace hakoniwa-demo >/dev/null 2>&1; then
	echo "kind-${cluster} already has a Hakoniwa installation" >&2
	exit 1
fi

if [ -z "${DEMO_SKIP_BUILD:-}" ]; then
	for target in server agent; do
		docker build --target "${target}" --tag "hakoniwa-${target}:demo" .
	done
	# Built only because kind cannot load images for several platforms.
	echo 'FROM node:24-bookworm' | docker build --tag hakoniwa-sandbox:demo -
fi
kind load docker-image --name "${cluster}" hakoniwa-server:demo hakoniwa-agent:demo hakoniwa-sandbox:demo

# Nothing here outlives the cluster, so all credentials are made up.
AWS_ACCESS_KEY_ID="$(openssl rand -hex 10)"
AWS_SECRET_ACCESS_KEY="$(openssl rand -hex 20)"
HAKONIWA_API_KEY="$(openssl rand -hex 32)"
key_hash="$(printf '%s' "${HAKONIWA_API_KEY}" | sha256sum | cut -d ' ' -f 1)"

tmp="$(mktemp -d)"
cleanup() {
	trap '' INT
	# shellcheck disable=SC2046 # one argument for each job
	kill $(jobs -p) 2>/dev/null || true
	rm -rf "${tmp:?}"
	echo "deleting the deployment"
	kubectl delete -k examples/agents/manifests --ignore-not-found --timeout=180s >/dev/null
}
trap cleanup EXIT
# Jobs get process groups of their own, out of the reach of Ctrl-C: the demo needs
# them to clean up.
set -m

# create_secret NAMESPACE NAME KEY=VALUE...
create_secret() {
	local namespace="$1" name="$2"
	shift 2
	kubectl create namespace "${namespace}" --dry-run=client -o yaml | kubectl apply -f -
	printf '%s\n' "$@" |
		kubectl create secret generic "${name}" -n "${namespace}" --from-env-file=/dev/stdin --dry-run=client -o yaml |
		kubectl apply -f -
}

create_secret hakoniwa-demo rustfs \
	"RUSTFS_ACCESS_KEY=${AWS_ACCESS_KEY_ID}" \
	"RUSTFS_SECRET_KEY=${AWS_SECRET_ACCESS_KEY}"
create_secret hakoniwa-system hakoniwa-server \
	"HAKONIWA_POD_TOKEN_SECRET=$(openssl rand -hex 32)" \
	"HAKONIWA_API_KEYS={\"demo\":\"${key_hash}\"}" \
	"AWS_ACCESS_KEY_ID=${AWS_ACCESS_KEY_ID}" \
	"AWS_SECRET_ACCESS_KEY=${AWS_SECRET_ACCESS_KEY}"
kubectl apply -k examples/agents/manifests

# In a cluster that was used before, this is what picks up the new Secrets and
# images.
kubectl rollout restart -n hakoniwa-demo deployment/rustfs
kubectl rollout status -n hakoniwa-demo deployment/rustfs --timeout=300s
kubectl port-forward -n hakoniwa-demo service/rustfs 39000:9000 >/dev/null &
AWS_ACCESS_KEY_ID="${AWS_ACCESS_KEY_ID}" AWS_SECRET_ACCESS_KEY="${AWS_SECRET_ACCESS_KEY}" \
	go run ./test/e2e/mkbucket -s3-endpoint http://127.0.0.1:39000 -s3-bucket hakoniwa
kubectl rollout restart -n hakoniwa-system deployment/hakoniwa-server
kubectl rollout status -n hakoniwa-system deployment/hakoniwa-server --timeout=180s
kubectl port-forward -n hakoniwa-system service/hakoniwa-server 38080:8080 >/dev/null &

GOWORK=off go build -C examples/agents -o "${tmp}/agents" .
HAKONIWA_URL=http://127.0.0.1:38080 HAKONIWA_API_KEY="${HAKONIWA_API_KEY}" "${tmp}/agents" "$@"
