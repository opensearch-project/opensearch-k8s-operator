#!/bin/bash
CLUSTER_NAME=opensearch-operator-tests

## Setup k3d cluster and prepare kubeconfig
k3d cluster create $CLUSTER_NAME \
    --servers 1 --agents 2 \
    -p "30000-30005:30000-30005@agent:0" \
    --k3s-arg "--kubelet-arg=eviction-hard=nodefs.available<1Mi@all" \
    --kubeconfig-switch-context=false \
    --kubeconfig-update-default=false \
    --image=rancher/k3s:v1.34.1-k3s1
k3d kubeconfig get $CLUSTER_NAME > kubeconfig
export KUBECONFIG=$(pwd)/kubeconfig

## Install cert-manager
kubectl apply -f https://github.com/cert-manager/cert-manager/releases/download/v1.19.2/cert-manager.yaml || exit $?
sleep 2
kubectl wait --for=condition=ready pod -l app.kubernetes.io/instance=cert-manager -n cert-manager --timeout=300s || exit $?

## Build controller docker image
cd ..
make docker-build

## Import controller docker image
k3d image import -c $CLUSTER_NAME controller:latest

## Install helm chart
helm install opensearch-operator ../charts/opensearch-operator \
          -f functionaltests/helmtests/ci-operator-values.yml \
          --namespace default --wait

helm install opensearch-cluster ../charts/opensearch-cluster \
            -f functionaltests/helmtests/ci-cluster-values.yml \
            --wait

cd functionaltests

## Run tests
TEST_STATUS=0
run_operator_test() {
    local focus=$1
    local timeout=$2
    shift 2

    echo "Running operator tests focused on: $focus"
    env "$@" go test ./operatortests \
        -ginkgo.focus="$focus" -timeout "$timeout" -test.v -ginkgo.v
    local status=$?
    if [ "$status" -ne 0 ] && [ "$TEST_STATUS" -eq 0 ]; then
        TEST_STATUS=$status
    fi
}

run_operator_test "DataIntegrityUpgrade" "60m"
run_operator_test "DataIntegritySingleNodeUpgrade" "60m" "SKIP_SUITE_SETUP=true"
run_operator_test "DataIntegrityScaling" "60m"
run_operator_test "DataIntegrityMasterScaling" "60m"
run_operator_test "DataIntegrityMultipleOperations" "60m"
run_operator_test "SearchableSnapshots" "40m" "SKIP_SUITE_SETUP=true"
run_operator_test "dummy" "10m"
run_operator_test "APIGroupMigration" "40m" "SKIP_SUITE_SETUP=true"
go test ./helmtests -timeout 20m -test.v -ginkgo.v
## Delete k3d cluster
k3d cluster delete $CLUSTER_NAME
exit "$TEST_STATUS"
