#!/usr/bin/env bash
# Deploys Hakoniwa into a kind cluster and starts the demo on
# http://127.0.0.1:3000. Arguments go to the demo: "-script examples/duet/demo.json"
# replays a script instead of running Claude Code.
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

if [ -z "${DUET_SKIP_BUILD:-}" ]; then
	for target in server agent; do
		docker build --target "${target}" --tag "hakoniwa-${target}:duet" .
	done
	# Built only because kind cannot load images for several platforms.
	echo 'FROM node:24-bookworm' | docker build --tag hakoniwa-sandbox:duet -
fi
kind load docker-image --name "${cluster}" hakoniwa-server:duet hakoniwa-agent:duet hakoniwa-sandbox:duet

# Nothing here outlives the cluster, so all credentials are made up.
AWS_ACCESS_KEY_ID="$(openssl rand -hex 10)"
AWS_SECRET_ACCESS_KEY="$(openssl rand -hex 20)"
HAKONIWA_API_KEY="$(openssl rand -hex 32)"
key_hash="$(printf '%s' "${HAKONIWA_API_KEY}" | sha256sum | cut -d ' ' -f 1)"

# create_secret NAMESPACE NAME KEY=VALUE...
create_secret() {
	local namespace="$1" name="$2"
	shift 2
	kubectl create namespace "${namespace}" --dry-run=client -o yaml | kubectl apply -f -
	printf '%s\n' "$@" |
		kubectl create secret generic "${name}" -n "${namespace}" --from-env-file=/dev/stdin --dry-run=client -o yaml |
		kubectl apply -f -
}

create_secret hakoniwa-duet rustfs \
	"RUSTFS_ACCESS_KEY=${AWS_ACCESS_KEY_ID}" \
	"RUSTFS_SECRET_KEY=${AWS_SECRET_ACCESS_KEY}"
create_secret hakoniwa-system hakoniwa-server \
	"HAKONIWA_POD_TOKEN_SECRET=$(openssl rand -hex 32)" \
	"HAKONIWA_API_KEYS={\"duet\":\"${key_hash}\"}" \
	"AWS_ACCESS_KEY_ID=${AWS_ACCESS_KEY_ID}" \
	"AWS_SECRET_ACCESS_KEY=${AWS_SECRET_ACCESS_KEY}"
kubectl apply -k examples/duet/manifests

# In a cluster that was used before, this is what picks up the new Secrets and
# images.
kubectl rollout restart -n hakoniwa-duet deployment/rustfs
kubectl rollout status -n hakoniwa-duet deployment/rustfs --timeout=300s
trap 'kill $(jobs -p) 2>/dev/null || true' EXIT
kubectl port-forward -n hakoniwa-duet service/rustfs 39000:9000 >/dev/null &
AWS_ACCESS_KEY_ID="${AWS_ACCESS_KEY_ID}" AWS_SECRET_ACCESS_KEY="${AWS_SECRET_ACCESS_KEY}" \
	go run ./test/e2e/mkbucket -s3-endpoint http://127.0.0.1:39000 -s3-bucket hakoniwa
kubectl rollout restart -n hakoniwa-system deployment/hakoniwa-server
kubectl rollout status -n hakoniwa-system deployment/hakoniwa-server --timeout=180s
kubectl port-forward -n hakoniwa-system service/hakoniwa-server 38080:8080 >/dev/null &

binary="$(mktemp -d)/duet"
GOWORK=off go build -C examples/duet -o "${binary}" .
HAKONIWA_URL=http://127.0.0.1:38080 HAKONIWA_API_KEY="${HAKONIWA_API_KEY}" "${binary}" "$@"
