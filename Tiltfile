# -*- mode: Python -*-
# Local dev loop for SagarSetu. Run through Taskfile:
#   task up    # create cluster, install operators, deploy everything, run smoke test (non-interactive)
#   task dev   # same, with Tilt's live UI and rebuild-on-save
#
# Layers:
#   1. Operators with large CRDs (CloudNativePG) are installed by `task operators`
#      with Helm, before Tilt starts. CRD size and lifecycle don't suit Tilt's apply.
#   2. Platform: namespace, generated secrets, Postgres (CNPG), NATS, Garage,
#      tusd, Martin, Keycloak.
#   3. SagarSetu services, each from the shared chart deploy/helm/sagarsetu-service.
#   4. smoke-test: the Phase 0 acceptance check, run after everything is ready.

version_settings(constraint='>=0.37.0')
allow_k8s_contexts('k3d-sagarsetu')
# 2 parallel builds keeps peak memory inside a 4 GB Docker VM on a 16 GB host.
update_settings(max_parallel_updates=2, k8s_upsert_timeout_secs=300)

NS = 'sagarsetu'
NATS_CHART_VERSION = '2.15.3'
SECRETS = 'deploy/local/.generated/secrets.yaml'

if not os.path.exists(SECRETS):
    fail('missing %s: run `task secrets` (or `task up`) first' % SECRETS)

# ---------- platform config ----------
# The namespace is created by `task namespace` before Tilt starts, because Tilt
# applies independent resources in parallel and nothing may race the namespace.
# It also means `tilt down` never deletes the namespace (or its PVCs).
k8s_yaml(SECRETS)

watch_file('deploy/local/infra/sagarsetu-realm.json')
k8s_yaml(local(
    'kubectl create configmap keycloak-realm -n %s --from-file=deploy/local/infra/sagarsetu-realm.json --dry-run=client -o yaml' % NS,
    quiet=True,
))

k8s_resource(
    new_name='platform-config',
    objects=[
        'garage-secrets:secret', 's3-credentials:secret', 'keycloak-db:secret',
        'keycloak-admin:secret', 'keycloak-realm-secrets:secret', 'moderation-web-oidc:secret', 'push-token-key:secret',
        'keycloak-realm:configmap', 'garage-config:configmap',
    ],
    labels=['platform'],
)

# ---------- PostgreSQL + PostGIS (CloudNativePG) ----------
k8s_yaml('deploy/local/infra/postgres.yaml')
k8s_resource(
    new_name='postgres',
    objects=['pg:cluster', 'keycloak:database'],
    extra_pod_selectors=[{'cnpg.io/cluster': 'pg', 'cnpg.io/podRole': 'instance'}],
    pod_readiness='wait',
    resource_deps=['platform-config'],
    labels=['platform'],
)

# ---------- NATS JetStream (official chart, pinned) ----------
def in_namespace(yaml, ns):
    """Set metadata.namespace on every object. `helm template --namespace`
    only sets .Release.Namespace; charts that don't template
    metadata.namespace (the NATS chart) would otherwise land in `default`."""
    objs = decode_yaml_stream(yaml)
    for o in objs:
        o['metadata']['namespace'] = ns
    return encode_yaml_stream(objs)

watch_file('deploy/local/infra/nats-values.yaml')
k8s_yaml(in_namespace(local(
    'helm template nats nats --repo https://nats-io.github.io/k8s/helm/charts/ --version %s --namespace %s --skip-tests -f deploy/local/infra/nats-values.yaml'
    % (NATS_CHART_VERSION, NS),
    quiet=True,
), NS))
k8s_resource('nats', resource_deps=['platform-config'], labels=['platform'])

# ---------- Garage object storage ----------
docker_build('sagarsetu/garage-bootstrap', '.', build_args={'CMD': 'tools/garage-bootstrap'})
k8s_yaml('deploy/local/infra/garage.yaml')
k8s_resource('garage', resource_deps=['platform-config'], labels=['platform'])
k8s_resource('garage-bootstrap', resource_deps=['garage'], labels=['platform'])

# ---------- tusd, Martin, Keycloak ----------
k8s_yaml('deploy/local/infra/tusd.yaml')
# tusd authorises every upload through api's internal hook endpoint.
k8s_resource('tusd', resource_deps=['garage-bootstrap', 'api'], labels=['platform'], port_forwards=['1080:1080'])

k8s_yaml('deploy/local/infra/martin.yaml')
# Martin discovers tile sources (the incidents_map view) at start-up, so it
# must start after the migrations.
k8s_resource('martin', objects=['martin-config:configmap'], resource_deps=['db-migrate'], labels=['platform'])

k8s_yaml('deploy/local/infra/keycloak.yaml')
k8s_resource('keycloak', resource_deps=['postgres'], labels=['platform'], port_forwards=['8180:8080'])

# ---------- database migrations ----------
docker_build('sagarsetu/migrate', '.', build_args={'CMD': 'tools/migrate'})
k8s_yaml('deploy/local/migrate.yaml')
k8s_resource('db-migrate', resource_deps=['postgres'], labels=['platform'])

# ---------- SagarSetu services ----------
# api deliberately does not depend on postgres or db-migrate (ADR-0003).
SERVICES = {
    # name: (resource deps, local port-forward)
    'api': (['nats'], '8090:8080'),
    'ingest-worker': (['nats', 'db-migrate'], None),
    'media-worker': (['nats', 'db-migrate', 'garage-bootstrap'], None),
    'cluster-worker': (['nats', 'db-migrate'], None),
    'alerts': (['nats', 'db-migrate'], None),
    'moderation-web': (['db-migrate', 'keycloak'], '8088:8080'),
}

for svc, (deps, pf) in SERVICES.items():
    docker_build('sagarsetu/' + svc, '.', build_args={'CMD': 'services/' + svc})
    k8s_yaml(helm(
        'deploy/helm/sagarsetu-service',
        name=svc,
        namespace=NS,
        values=['deploy/helm/values/%s.yaml' % svc],
    ))
    k8s_resource(svc, resource_deps=deps, labels=['services'], port_forwards=[pf] if pf else [])

# ---------- acceptance: smoke test (platform health + end-to-end core loop) ----------
docker_build('sagarsetu/smoke', '.', build_args={'CMD': 'tools/smoke'})
k8s_yaml('deploy/local/smoke.yaml')
k8s_resource('smoke', new_name='smoke-template', labels=['tests'], resource_deps=['platform-config'])
local_resource(
    'smoke-test',
    cmd='task smoke',
    resource_deps=['smoke-template', 'tusd', 'martin'] + list(SERVICES.keys()),
    labels=['tests'],
    auto_init=True,
    trigger_mode=TRIGGER_MODE_MANUAL,
)
