# ck-train Tilt setup for local dev in the devcontainer.
# Tilt ist der primaere Steuerungspunkt fuer lokale Entwicklung.

default_cluster_name = '%s-kind' % local('basename "$PWD" | tr -d "\\n"', quiet=True)
cluster_name = os.getenv('CKTRAIN_KIND_CLUSTER', default_cluster_name)
expected_context = 'kind-%s' % cluster_name

allow_k8s_contexts(expected_context)

watch_settings(ignore=['.git', '.devcontainer'])

local_resource(
    'cluster-health',
    cmd='make cluster-health',
    auto_init=True,
)

local_resource(
    'ck-train-server',
    serve_cmd='make run',
    resource_deps=['cluster-health'],
    deps=[
        'Makefile',
        'cmd/ck-train/main.go',
        'internal',
        'challenges',
        'go.mod',
        'go.sum',
    ],
)

local_resource(
    'cluster-info',
    cmd='make cluster-info',
    auto_init=False,
    trigger_mode=TRIGGER_MODE_MANUAL,
)

local_resource(
    'kind-create',
    cmd='make kind-create CKTRAIN_KIND_CLUSTER=%s' % cluster_name,
    auto_init=False,
    trigger_mode=TRIGGER_MODE_MANUAL,
)

local_resource(
    'kind-delete',
    cmd='make kind-delete CKTRAIN_KIND_CLUSTER=%s' % cluster_name,
    auto_init=False,
    trigger_mode=TRIGGER_MODE_MANUAL,
)

local_resource(
    'kubectl-get-nodes',
    cmd='make get-nodes',
    auto_init=False,
    trigger_mode=TRIGGER_MODE_MANUAL,
)

local_resource(
    'integration-tests',
    cmd='make test-integration',
    resource_deps=['cluster-health'],
    auto_init=False,
    trigger_mode=TRIGGER_MODE_MANUAL,
)

local_resource(
    'checks',
    cmd='make check',
    auto_init=False,
    trigger_mode=TRIGGER_MODE_MANUAL,
)
