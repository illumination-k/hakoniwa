#!/usr/bin/env bash
# Kubernetes e2e: deploys the server and object storage into a kind cluster and
# runs the Go tests in this directory against it: on RustFS, then the checkpoint
# part again on Azurite, and then all of them on RustFS with shared_volume on.
# This script only prepares; what is checked is in the tests.
#
# Needs Docker, Go, kubectl, openssl and a running kind cluster (kind create
# cluster), which has to be the current kubectl context. The shared volume is on
# NFS, so the kernel needs the modules nfs and nfsv4. HAKONIWA_E2E_RUNTIME_CLASS
# runs the sandboxes with that RuntimeClass, which must be there, in VMs.
set -euo pipefail

cd "$(dirname "$0")/../.."

cluster="${KIND_CLUSTER_NAME:-kind}"
if [ "$(kubectl config current-context)" != "kind-${cluster}" ]; then
	echo "the current kubectl context is not kind-${cluster}" >&2
	exit 1
fi

for target in server agent sandbox; do
	docker build --target "${target}" --tag "hakoniwa-${target}:e2e" .
done
kind load docker-image --name "${cluster}" hakoniwa-server:e2e hakoniwa-agent:e2e hakoniwa-sandbox:e2e

# Nothing here outlives the cluster, so all credentials are made up.
AWS_ACCESS_KEY_ID="$(openssl rand -hex 10)"
AWS_SECRET_ACCESS_KEY="$(openssl rand -hex 20)"
AZURE_ACCOUNT_NAME=hakoniwa
AZURE_ACCOUNT_KEY="$(openssl rand -base64 64 | tr -d '\n')"
HAKONIWA_E2E_API_KEY="$(openssl rand -hex 32)"
HAKONIWA_E2E_OTHER_API_KEY="$(openssl rand -hex 32)"
export AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AZURE_ACCOUNT_NAME AZURE_ACCOUNT_KEY
HAKONIWA_E2E_S3_ENDPOINT=http://127.0.0.1:39000 # forwarded below
export HAKONIWA_E2E_API_KEY HAKONIWA_E2E_OTHER_API_KEY HAKONIWA_E2E_S3_ENDPOINT

key_hash() {
	printf '%s' "$1" | sha256sum | cut -d ' ' -f 1
}

# create_secret NAMESPACE NAME KEY=VALUE...
create_secret() {
	local namespace="$1" name="$2"
	shift 2
	printf '%s\n' "$@" |
		kubectl create secret generic "${name}" -n "${namespace}" --from-env-file=/dev/stdin --dry-run=client -o yaml |
		kubectl apply -f -
}

kubectl apply -f deploy/namespaces.yaml
kubectl create namespace hakoniwa-e2e --dry-run=client -o yaml | kubectl apply -f -
create_secret hakoniwa-e2e rustfs \
	"RUSTFS_ACCESS_KEY=${AWS_ACCESS_KEY_ID}" \
	"RUSTFS_SECRET_KEY=${AWS_SECRET_ACCESS_KEY}"
create_secret hakoniwa-e2e azurite \
	"AZURITE_ACCOUNTS=${AZURE_ACCOUNT_NAME}:${AZURE_ACCOUNT_KEY}"
create_secret hakoniwa-system hakoniwa-server \
	"HAKONIWA_POD_TOKEN_SECRET=$(openssl rand -hex 32)" \
	"HAKONIWA_API_KEYS={\"e2e\":\"$(key_hash "${HAKONIWA_E2E_API_KEY}")\",\"other\":\"$(key_hash "${HAKONIWA_E2E_OTHER_API_KEY}")\"}" \
	"AWS_ACCESS_KEY_ID=${AWS_ACCESS_KEY_ID}" \
	"AWS_SECRET_ACCESS_KEY=${AWS_SECRET_ACCESS_KEY}" \
	"HAKONIWA_AZURE_ACCOUNT_KEY=${AZURE_ACCOUNT_KEY}"
kubectl apply -k test/e2e/manifests

# In a cluster that was used before, this is what picks up the new Secrets and
# images.
kubectl rollout restart -n hakoniwa-e2e deployment/rustfs deployment/azurite
kubectl rollout status -n hakoniwa-e2e deployment/rustfs --timeout=300s
kubectl rollout status -n hakoniwa-e2e deployment/azurite --timeout=300s

kubectl port-forward -n hakoniwa-e2e service/rustfs 39000:9000 >/dev/null &
forwards=($!)
kubectl port-forward -n hakoniwa-e2e service/azurite 31000:10000 >/dev/null &
forwards+=($!)
trap 'kill "${forwards[@]}" 2>/dev/null || true' EXIT
go run ./test/e2e/mkbucket \
	-s3-endpoint "${HAKONIWA_E2E_S3_ENDPOINT}" -s3-bucket hakoniwa \
	-azure-container-url "http://127.0.0.1:31000/${AZURE_ACCOUNT_NAME}/hakoniwa"

# configure_server NAME=VALUE... sets variables, or removes them with NAME-.
configure_server() {
	kubectl set env -n hakoniwa-system deployment/hakoniwa-server "$@"
	kubectl rollout restart -n hakoniwa-system deployment/hakoniwa-server
	kubectl rollout status -n hakoniwa-system deployment/hakoniwa-server --timeout=180s
}

echo "--- RustFS"
configure_server HAKONIWA_STORAGE=s3 HAKONIWA_SHARED_VOLUME- \
	"HAKONIWA_RUNTIME_CLASS=${HAKONIWA_E2E_RUNTIME_CLASS:-}"
go test -tags e2e -count=1 -timeout 20m -v ./test/e2e

echo "--- Azurite"
configure_server HAKONIWA_STORAGE=azureblob
go test -tags e2e -count=1 -v -run '^TestCheckpoints$' ./test/e2e

echo "--- RustFS and the shared volume"
kubectl apply -f test/e2e/manifests/nfs.yaml
kubectl rollout status -n hakoniwa-e2e deployment/nfs-provisioner --timeout=300s
configure_server HAKONIWA_STORAGE=s3 HAKONIWA_SHARED_VOLUME=true \
	HAKONIWA_USER_VOLUME_STORAGE_CLASS=hakoniwa-e2e-nfs HAKONIWA_USER_VOLUME_SIZE=1Gi \
	HAKONIWA_SHARED_SWEEP_INTERVAL=5s
HAKONIWA_E2E_SHARED_VOLUME=true go test -tags e2e -count=1 -timeout 20m -v ./test/e2e
