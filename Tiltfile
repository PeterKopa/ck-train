# ck-train Tilt setup for local dev in the devcontainer.
# Tilt ist der primaere Steuerungspunkt fuer lokale Entwicklung.

def _is_valid_kind_cluster_name(name):
    allowed = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-"
    if not name:
        return False
    for ch in name.elems():
        if ch not in allowed:
            return False
    return True

def _resolve_kind_cluster_name(default_name):
    direct = os.getenv('KIND_CLUSTER_NAME', '')
    if direct:
        if not _is_valid_kind_cluster_name(direct):
            fail('invalid kind cluster name from KIND_CLUSTER_NAME: must match [A-Za-z0-9._-]+')
        return direct
    configured = os.getenv('CKTRAIN_KIND_CLUSTER', '')
    if configured:
        if not _is_valid_kind_cluster_name(configured):
            fail('invalid kind cluster name from CKTRAIN_KIND_CLUSTER: must match [A-Za-z0-9._-]+')
        return configured
    if _is_valid_kind_cluster_name(default_name):
        return default_name
    return 'ck-train-kind'

default_cluster_name = '%s-kind' % local('basename "$PWD" | tr -d "\\n"', quiet=True)
cluster_name = _resolve_kind_cluster_name(default_cluster_name)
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
    serve_env={'CKTRAIN_KIND_CLUSTER': cluster_name},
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
    cmd='make kind-create',
    env={'CKTRAIN_KIND_CLUSTER': cluster_name},
    auto_init=False,
    trigger_mode=TRIGGER_MODE_MANUAL,
)

local_resource(
    'kind-delete',
    cmd='make kind-delete',
    env={'CKTRAIN_KIND_CLUSTER': cluster_name},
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
    env={'CKTRAIN_KIND_CLUSTER': cluster_name},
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
