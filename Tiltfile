# -*- mode: Python -*-
#
# Local kagent + Agent Substrate lab on minikube.
#
#   make up      # cluster + `tilt up`
#   tilt up      # if the minikube cluster is already running
#
# Resources, in the order they come up:
#   cluster      checks the minikube node (Kubernetes 1.37, proxy ARP)
#   kagent       kagent 1.0 + Agent Substrate, installed by the kagent CLI
#   kagent-ui / kagent-api   port-forwards to the UI and the A2A/gRPC API
#                (with LAB_IDENTITY, kagent-ui is oauth2-proxy: Keycloak login;
#                with LAB_IDENTITY=locked, kagent-api is oauth2-proxy too)
#   lgtm         Grafana with Loki (logs), Tempo (traces) and Prometheus (metrics)
#   alloy        collects logs, metrics and traces into lgtm
#   kube-state-metrics / mcp-grafana   object-state metrics; Grafana's MCP server for agents
#   agents       example Agents (agents/), then agents-ready waits for them
#   trigger-bridge   Kubernetes Events and webhooks -> agent runs
#   registry / skills   the minikube registry and the skills library in it
#   company-kb   an MCP server over the company handbook (company/)
#   company-agents   people, finance, IT, marketing agents and a concierge
#   secrets      Slack and connector keys from .env, as Kubernetes Secrets
#   connector-*  Stripe, Linear and GitHub agents, when their key is in .env
#   slack-bot    Slack -> agents over Socket Mode, when its tokens are in .env
#   keycloak / keycloak-seed   per-person identity: Keycloak with alice and
#                bob, when LAB_IDENTITY is set in .env (docs/identity.md)
#   access-broker   sign-in pages and the token API the Slack bot calls
#                (platform/access-broker), with LAB_IDENTITY
#   try-identity alice and bob ask the same question (hack/demo-identity.sh)
#   kagent-policy   who may reach the kagent controller, UI and company-kb
#                (platform/kagent-policy), with LAB_IDENTITY=locked
#   flaky-api    a crash-looping demo workload (start it by hand)
#   try-*        buttons that send a prompt, a webhook or an alert

load('ext://uibutton', 'cmd_button', 'location', 'text_input')

PROFILE = os.getenv('MINIKUBE_PROFILE', 'agent-lab')
NS = os.getenv('KAGENT_NAMESPACE', 'kagent')
UI_PORT = os.getenv('KAGENT_UI_PORT', '8082')
API_PORT = os.getenv('KAGENT_API_PORT', '8083')
GRAFANA_PORT = os.getenv('GRAFANA_PORT', '3000')
BRIDGE_PORT = os.getenv('BRIDGE_PORT', '8090')
REGISTRY_PORT = os.getenv('REGISTRY_PORT', '5000')
KB_PORT = os.getenv('COMPANY_KB_PORT', '8091')
STUDIO_PORT = os.getenv('DESIGN_STUDIO_PORT', '8092')
KEYCLOAK_PORT = os.getenv('KEYCLOAK_PORT', '8094')
BROKER_PORT = os.getenv('ACCESS_BROKER_PORT', '8093')

def dotenv():
    """Keys in .env (gitignored). Reading it here also reloads the Tiltfile
    when it changes, so adding a connector key brings that connector up."""
    env = {}
    for line in str(read_file('.env', '')).splitlines():
        line = line.strip()
        if not line or line.startswith('#') or '=' not in line:
            continue
        key, value = line.split('=', 1)
        key = key.strip()
        if key.startswith('export '):
            key = key[len('export '):].strip()
        value = value.strip()
        if value[:1] in ('"', "'"):
            value = value[1:].split(value[0], 1)[0]
        elif value.startswith('#'):
            value = ''
        elif ' #' in value:
            value = value.split(' #', 1)[0].strip()
        env[key] = value
    return env

def objects_of(rendered, skip_kinds=('Deployment',)):
    """Tilt object selectors (name:kind:namespace) for everything in a
    rendered YAML stream except workloads, which Tilt groups on its own."""
    selectors = []
    for o in decode_yaml_stream(rendered):
        if o['kind'] in skip_kinds:
            continue
        sel = '%s:%s' % (o['metadata']['name'], o['kind'].lower())
        if o['metadata'].get('namespace'):
            sel += ':' + o['metadata']['namespace']
        selectors.append(sel)
    return selectors

ENV = dotenv()

# Per-person identity (docs/identity.md): empty (off, the lab as before),
# 'demo' or 'locked'. Read from .env like the connector keys.
IDENTITY = ENV.get('LAB_IDENTITY', '')
if IDENTITY not in ('', 'demo', 'locked'):
    fail('LAB_IDENTITY in .env must be empty, demo or locked, not %r' % IDENTITY)

def identity_ports(rendered):
    """The identity manifests name the default local ports in the token
    issuer and the sign-in URLs (localhost:8094 for Keycloak, localhost:8093
    for the access broker). Rewrites them when .env moves either port."""
    text = str(rendered)
    if KEYCLOAK_PORT != '8094':
        text = text.replace('localhost:8094', 'localhost:' + KEYCLOAK_PORT)
    if BROKER_PORT != '8093':
        text = text.replace('localhost:8093', 'localhost:' + BROKER_PORT)
    return blob(text)

# Only ever act on the lab cluster.
allow_k8s_contexts(PROFILE)
if k8s_context() != PROFILE:
    fail('kubectl context is %r; run `make cluster` (or `kubectl config use-context %s`) first' % (k8s_context(), PROFILE))

update_settings(max_parallel_updates=4, k8s_upsert_timeout_secs=300)

# --- cluster ---------------------------------------------------------------

local_resource(
    'cluster',
    cmd='hack/cluster-up.sh',
    deps=['hack/cluster-up.sh'],
    labels=['platform'],
)

# --- kagent + Agent Substrate ---------------------------------------------

# Re-runs (a helm upgrade) when the kagent config, its values or .env change.
# With LAB_IDENTITY, the install also runs oauth2-proxy, which reads its
# Keycloak client secret from kagent/kagent-oidc (written by keycloak-seed).
local_resource(
    'kagent',
    cmd='hack/kagent-install.sh',
    deps=['platform/kagent', 'hack/kagent-install.sh', '.env'],
    resource_deps=['cluster'] + (['keycloak-seed'] if IDENTITY else []),
    labels=['platform'],
)

# With LAB_IDENTITY the UI's port is oauth2-proxy: a Keycloak login in front
# of the UI, and bearer tokens checked for the API (docs/identity.md).
local_resource(
    'kagent-ui',
    serve_cmd=('hack/port-forward.sh %s kagent-oauth2-proxy %s:4180' if IDENTITY else 'hack/port-forward.sh %s kagent-ui %s:8080') % (NS, UI_PORT),
    readiness_probe=probe(http_get=http_get_action(port=int(UI_PORT), path='/ping' if IDENTITY else '/')),
    resource_deps=['kagent'],
    links=[link('http://localhost:%s' % UI_PORT, 'kagent UI')],
    labels=['platform'],
)

# With LAB_IDENTITY=locked kagent trusts the claims of any JWT it is given
# (trusted-proxy), so nothing on localhost may reach the controller around
# oauth2-proxy: the API's port forwards the proxy too.
LOCKED = IDENTITY == 'locked'
if LOCKED:
    print('identity: locked; kagent-api (localhost:%s) forwards oauth2-proxy, not the controller, and needs a token (INVOKE_AS=alice)' % API_PORT)
local_resource(
    'kagent-api',
    serve_cmd=('hack/port-forward.sh %s kagent-oauth2-proxy %s:4180' if LOCKED else 'hack/port-forward.sh %s kagent-controller %s:8083') % (NS, API_PORT),
    readiness_probe=probe(tcp_socket=tcp_socket_action(port=int(API_PORT))),
    resource_deps=['kagent'],
    links=[link('http://localhost:%s/agents/%s/hello/.well-known/agent-card.json' % (API_PORT, NS), 'hello agent card')],
    labels=['platform'],
)

# --- observability -----------------------------------------------------------

# The Grafana stack (platform/observability): Alloy collects logs, metrics and
# traces into the lgtm pod; agents query it through mcp-grafana.
observability_yaml = kustomize('platform/observability')
k8s_yaml(observability_yaml)
k8s_resource(
    'lgtm',
    objects=['observability:namespace'],
    port_forwards=['%s:3000' % GRAFANA_PORT],
    resource_deps=['cluster'],
    links=[link('http://localhost:%s/explore' % GRAFANA_PORT, 'Grafana (logs, metrics, traces)')],
    labels=['observability'],
)
k8s_resource(
    'kube-state-metrics',
    objects=['kube-state-metrics:serviceaccount:observability', 'kube-state-metrics:clusterrole', 'kube-state-metrics:clusterrolebinding'],
    resource_deps=['lgtm'],
    labels=['observability'],
)
k8s_resource(
    'alloy',
    objects=[o for o in objects_of(observability_yaml, skip_kinds=('Deployment', 'Service', 'Namespace')) if o.startswith('alloy')],
    resource_deps=['lgtm', 'kube-state-metrics'],
    labels=['observability'],
)
k8s_resource('mcp-grafana', resource_deps=['lgtm'], labels=['observability'])

# --- agents ----------------------------------------------------------------

k8s_yaml(kustomize('agents'))
k8s_resource(
    new_name='agents',
    objects=[
        'hello:agenttemplate', 'hello:agent',
        'k8s-triage:agenttemplate', 'k8s-triage:agent', 'grafana:remotemcpserver',
        'incident-report:agenttemplate', 'incident-report:agent',
    ],
    resource_deps=['kagent'],
    labels=['agents'],
)

# --- skills library + company agents ---------------------------------------

# The minikube registry addon (hack/cluster-up.sh enables it). Skills are
# pushed here; atelet pulls them in-cluster (platform/kagent/atelet-values.yaml).
local_resource(
    'registry',
    serve_cmd='hack/port-forward.sh kube-system registry %s:80' % REGISTRY_PORT,
    readiness_probe=probe(http_get=http_get_action(port=int(REGISTRY_PORT), path='/v2/')),
    resource_deps=['cluster'],
    labels=['company'],
)

# Packs skills/acme into an OCI image, pushes it, and pins its digest in
# agents/skills-library/skills-digest.yaml. Editing a SKILL.md re-runs this,
# and the new digest rolls out to every agent that uses the library.
local_resource(
    'skills',
    cmd='hack/skills-publish.sh',
    deps=['skills', 'tools/skillpack', 'hack/skills-publish.sh'],
    resource_deps=['registry'],
    labels=['company'],
)

custom_build(
    'company-kb',
    'docker build -t $EXPECTED_REF company/mcp-kb && minikube -p %s image load $EXPECTED_REF' % PROFILE,
    deps=['company/mcp-kb'],
    ignore=['company/mcp-kb/deploy'],
    disable_push=True,
    # Deploy $EXPECTED_REF as built. Without this, Tilt re-tags the image in
    # the host's Docker under a content hash that was never loaded into the
    # node, and the pod fails with ErrImagePull from docker.io.
    skips_local_docker=True,
)
custom_build(
    'design-studio',
    'docker build -t $EXPECTED_REF company/mcp-studio && minikube -p %s image load $EXPECTED_REF' % PROFILE,
    deps=['company/mcp-studio'],
    ignore=['company/mcp-studio/deploy'],
    disable_push=True,
    skips_local_docker=True,
)
# With LAB_IDENTITY, company-kb checks each caller's Keycloak token and shows
# pages by group (identity/company adds the company/identity component).
company_yaml = identity_ports(kustomize('identity/company')) if IDENTITY else kustomize('company')
k8s_yaml(company_yaml)
k8s_resource(
    'company-kb',
    objects=objects_of(company_yaml, skip_kinds=('Deployment', 'Service')),
    port_forwards=['%s:8080' % KB_PORT],
    resource_deps=['cluster'] + (['keycloak'] if IDENTITY else []),
    links=[link('http://localhost:%s/healthz' % KB_PORT, 'company-kb (MCP at /mcp)')],
    labels=['company'],
)

# Image generation for the brand-designer agent. People open the images it
# returns through this port-forward.
k8s_resource(
    'design-studio',
    port_forwards=['%s:8080' % STUDIO_PORT],
    resource_deps=['company-kb'],
    links=[link('http://localhost:%s/healthz' % STUDIO_PORT, 'design-studio (images at /images/)')],
    labels=['company'],
)

# Each connector pack (further down) is applied only when its key is in .env.
CONNECTORS = [('stripe', 'STRIPE_API_KEY'), ('linear', 'LINEAR_API_KEY'), ('github', 'GITHUB_TOKEN')]

# Linear can also run as the person asking (step 3, docs/identity.md): with
# LAB_IDENTITY and LINEAR_PER_USER it calls the access broker's MCP gateway
# with each caller's token, needs no LINEAR_API_KEY, and ignores one.
LINEAR_PER_USER = bool(IDENTITY and ENV.get('LINEAR_PER_USER'))
if ENV.get('LINEAR_PER_USER') and not IDENTITY:
    print('connector linear: LINEAR_PER_USER needs LAB_IDENTITY; it is ignored')

def connector_on(name, var):
    return bool(ENV.get(var)) or (name == 'linear' and LINEAR_PER_USER)

CONNECTORS_ON = [name for name, var in CONNECTORS if connector_on(name, var)]

def with_connector_subagents(rendered):
    """Adds the agents in agents/connectors/<name>/concierge.yaml to the
    concierge template, for the connectors that are on."""
    extra = []
    for name in CONNECTORS_ON:
        extra += read_yaml('agents/connectors/%s/concierge.yaml' % name, default=[])
    if not extra:
        return rendered
    objs = decode_yaml_stream(rendered)
    for o in objs:
        if o['kind'] == 'AgentTemplate' and o['metadata']['name'] == 'concierge':
            o['spec']['systemPrompt'] += '\nThese teams are also available:\n' + ''.join(
                ['- %s%s: %s\n' % (e.get('agent', e['name']), ' (separate agent)' if e.get('agent') else '', e['route']) for e in extra])
            o['spec']['tools'] += [{'subAgent': {
                'name': e['name'],
                'description': e['description'],
                'templateRef': {'name': e['template']},
            }} for e in extra if e.get('template')]
    return encode_yaml_stream(objs)

# With LAB_IDENTITY, kagent passes the caller's token on to company-kb
# (identity/agents/company adds the agents/company/identity component).
company_agents_yaml = with_connector_subagents(kustomize('identity/agents/company' if IDENTITY else 'agents/company'))
k8s_yaml(company_agents_yaml)
k8s_resource(
    new_name='company-agents',
    objects=objects_of(company_agents_yaml),
    resource_deps=['kagent', 'skills', 'company-kb', 'design-studio'] + ['connector-' + c for c in CONNECTORS_ON],
    labels=['company'],
)

# Slack and connector keys from .env -> Secrets. Never committed.
# With LAB_IDENTITY, kagent waits for keycloak-seed, which needs these
# Secrets, so they come first (secrets.sh creates the namespaces it writes to).
local_resource(
    'secrets',
    cmd='hack/secrets.sh',
    deps=['.env', 'hack/secrets.sh'],
    resource_deps=['cluster'] if IDENTITY else ['kagent'],
    labels=['company'],
)

# --- per-person identity (optional) ------------------------------------------

# Keycloak (realm acme) and the users alice and bob. Off unless LAB_IDENTITY
# is set in .env; see docs/identity.md.
if IDENTITY:
    keycloak_yaml = identity_ports(kustomize('platform/keycloak'))
    k8s_yaml(keycloak_yaml)
    k8s_resource(
        'keycloak',
        objects=objects_of(keycloak_yaml, skip_kinds=('Deployment', 'Service')),
        port_forwards=['%s:8080' % KEYCLOAK_PORT],
        resource_deps=['secrets'],
        links=[
            link('http://localhost:%s/realms/acme/.well-known/openid-configuration' % KEYCLOAK_PORT, 'realm acme (OIDC discovery)'),
            link('http://localhost:%s/admin/master/console/#/acme' % KEYCLOAK_PORT, 'Keycloak admin console'),
        ],
        labels=['identity'],
    )
    # Users, groups and client secrets; safe to re-run (tilt trigger keycloak-seed).
    local_resource(
        'keycloak-seed',
        cmd='hack/keycloak.sh',
        deps=['hack/keycloak.sh', 'platform/keycloak/realm.json', '.env'],
        resource_deps=['keycloak'],
        labels=['identity'],
    )

    # The access broker: Slack sign-in pages (people open them on
    # localhost:8093) and the token API the bot calls. Built like trigger-bridge.
    custom_build(
        'access-broker',
        'docker build -t $EXPECTED_REF platform/access-broker && minikube -p %s image load $EXPECTED_REF' % PROFILE,
        deps=[
            'platform/access-broker/cmd', 'platform/access-broker/internal',
            'platform/access-broker/go.mod', 'platform/access-broker/go.sum', 'platform/access-broker/Dockerfile',
        ],
        disable_push=True,
        skips_local_docker=True,  # see company-kb above
    )
    broker_yaml = identity_ports(kustomize('platform/access-broker/deploy'))
    k8s_yaml(broker_yaml)
    k8s_resource(
        'access-broker',
        objects=objects_of(broker_yaml, skip_kinds=('Deployment', 'Service')),
        port_forwards=['%s:8080' % BROKER_PORT],
        # keycloak-seed writes the broker's OIDC_CLIENT_SECRET.
        resource_deps=['keycloak-seed'],
        links=[link('http://localhost:%s/healthz' % BROKER_PORT, 'access-broker (sign-in pages)')],
        labels=['identity'],
    )
else:
    print('identity: off (set LAB_IDENTITY=demo in .env, see docs/identity.md)')

# Locked mode only: standard NetworkPolicies so that only the listed callers
# reach the kagent controller (8083 and 8444), the UI and company-kb
# (platform/kagent-policy). hack/cluster-up.sh makes sure the cluster's CNI
# enforces them; docs/security.md lists every caller.
if IDENTITY == 'locked':
    policy_yaml = kustomize('platform/kagent-policy')
    k8s_yaml(policy_yaml)
    k8s_resource(
        new_name='kagent-policy',
        objects=objects_of(policy_yaml),
        # The policies live in the kagent and company namespaces.
        resource_deps=['kagent', 'company-kb'],
        labels=['identity'],
    )

connector_resources = []
for name, var in CONNECTORS:
    if not connector_on(name, var):
        print('connector %s: off (set %s in .env to turn it on)' % (name, var))
        continue
    # Per person, the connector needs the broker and no shared-key Secret
    # (hack/secrets.sh removes kagent/mcp-linear then).
    per_user = name == 'linear' and LINEAR_PER_USER
    if per_user:
        print('connector linear: per person, through the access broker (LINEAR_PER_USER)')
        connector_yaml = kustomize('identity/agents/connectors/linear')
    else:
        connector_yaml = kustomize('agents/connectors/' + name)
    k8s_yaml(connector_yaml)
    k8s_resource(
        new_name='connector-' + name,
        objects=objects_of(connector_yaml),
        resource_deps=(['access-broker'] if per_user else ['secrets']) + ['skills', 'kagent'],
        labels=['connectors'],
    )
    connector_resources.append('connector-' + name)

# Agents compile and prepare on Substrate before they take work.
local_resource(
    'agents-ready',
    cmd='kubectl --context %s -n %s wait --for=condition=Ready agent --all --timeout=15m && kubectl --context %s -n %s get agents' % (PROFILE, NS, PROFILE, NS),
    resource_deps=['agents', 'company-agents'] + connector_resources,
    labels=['agents'],
)

# --- triggers ----------------------------------------------------------------

# minikube runs containerd, so build on the host and load the image into the node.
custom_build(
    'trigger-bridge',
    'docker build -t $EXPECTED_REF triggers/bridge && minikube -p %s image load $EXPECTED_REF' % PROFILE,
    deps=['triggers/bridge/cmd', 'triggers/bridge/internal', 'triggers/bridge/go.mod', 'triggers/bridge/go.sum', 'triggers/bridge/Dockerfile'],
    disable_push=True,
    skips_local_docker=True,  # see company-kb above
)
# With LAB_IDENTITY, the bridge sends kagent a projected ServiceAccount token
# (audience kagent-invocation) instead of the shared X-User-Id header
# (identity/triggers/bridge adds the triggers/bridge/deploy/identity component).
bridge_yaml = kustomize('identity/triggers/bridge' if IDENTITY else 'triggers/bridge/deploy')
k8s_yaml(bridge_yaml)
# The rules ConfigMap name carries a content hash (see its kustomization.yaml).
rules_cm = [o['metadata']['name'] for o in decode_yaml_stream(bridge_yaml) if o['kind'] == 'ConfigMap'][0]
k8s_resource(
    'trigger-bridge',
    objects=[
        'kagent-triggers:namespace',
        'trigger-bridge:serviceaccount',
        'trigger-bridge:clusterrole',
        'trigger-bridge:clusterrolebinding',
        rules_cm + ':configmap',
    ],
    port_forwards=['%s:8080' % BRIDGE_PORT],
    resource_deps=['kagent'],
    links=[link('http://localhost:%s/webhooks' % BRIDGE_PORT, 'webhook rules')],
    labels=['triggers'],
)

# Slack -> agents over Socket Mode (no public URL needed). Runs only when both
# tokens are in .env; see triggers/slack/README.md to create the Slack app.
# With LAB_IDENTITY, the identity overlay asks people to sign in and sends
# each request with their own token from the access broker. With
# LAB_IDENTITY=locked, identity/triggers/slack-locked also sets
# identity.tokenOnly: the token goes without X-User-Id, and hand-offs run as
# the person who asked.
if ENV.get('SLACK_BOT_TOKEN') and ENV.get('SLACK_APP_TOKEN'):
    if LOCKED:
        slack_yaml = kustomize('identity/triggers/slack-locked')
    else:
        slack_yaml = kustomize('triggers/slack/deploy/identity' if IDENTITY else 'triggers/slack/deploy')
    k8s_yaml(slack_yaml)
    k8s_resource(
        'slack-bot',
        # Tilt groups the Service with the Deployment it selects.
        objects=objects_of(slack_yaml, skip_kinds=('Deployment', 'Service')),
        resource_deps=['secrets', 'trigger-bridge', 'company-agents'] + (['access-broker'] if IDENTITY else []),
        labels=['triggers'],
    )
else:
    print('slack-bot: off (set SLACK_BOT_TOKEN and SLACK_APP_TOKEN in .env, see triggers/slack/README.md)')

# --- demo + buttons ----------------------------------------------------------

k8s_yaml('demo/crashloop.yaml')
k8s_resource(
    'flaky-api',
    objects=['demo:namespace'],
    auto_init=False,
    trigger_mode=TRIGGER_MODE_MANUAL,
    resource_deps=['trigger-bridge'],
    labels=['demo'],
)

# With LAB_IDENTITY=locked every call to kagent needs a person's token, so
# these ask as alice (hack/token.sh) too.
LOCKED_AS = 'INVOKE_AS=alice ' if LOCKED else ''

local_resource(
    'try-hello',
    cmd=LOCKED_AS + 'hack/invoke.sh hello "Say hello and tell me where you are running."',
    auto_init=False,
    trigger_mode=TRIGGER_MODE_MANUAL,
    resource_deps=['agents-ready', 'kagent-api'] + (['keycloak-seed'] if LOCKED else []),
    labels=['demo'],
)

local_resource(
    'try-webhook',
    cmd="curl -sS --fail-with-body -d 'In one paragraph, what does Agent Substrate do for an agent?' 'http://localhost:%s/webhooks/ask?wait=true' | jq ." % BRIDGE_PORT,
    auto_init=False,
    trigger_mode=TRIGGER_MODE_MANUAL,
    resource_deps=['agents-ready', 'trigger-bridge'],
    labels=['demo'],
)

local_resource(
    'try-alert',
    cmd="curl -sS --fail-with-body -H 'Content-Type: application/json' --data @demo/alert.json 'http://localhost:%s/webhooks/alert' | jq ." % BRIDGE_PORT,
    auto_init=False,
    trigger_mode=TRIGGER_MODE_MANUAL,
    resource_deps=['agents-ready', 'trigger-bridge'],
    labels=['demo'],
)

# With LAB_IDENTITY, a run without a token gets no handbook tools, so the
# company buttons ask as alice (hack/token.sh).
INVOKE_AS = 'INVOKE_AS=alice ' if IDENTITY else ''

local_resource(
    'try-company',
    cmd=INVOKE_AS + 'hack/invoke.sh concierge "I just joined. How many PTO days do I get, and what is the hotel cap for a trip to New York?"',
    auto_init=False,
    trigger_mode=TRIGGER_MODE_MANUAL,
    resource_deps=['agents-ready', 'kagent-api'] + (['keycloak-seed'] if IDENTITY else []),
    labels=['demo'],
)

if IDENTITY:
    # Alice (people-ops) and Bob (finance) ask People Ops the same question;
    # fails unless only Alice gets the restricted page. No Slack needed.
    local_resource(
        'try-identity',
        cmd='hack/demo-identity.sh',
        auto_init=False,
        trigger_mode=TRIGGER_MODE_MANUAL,
        resource_deps=['agents-ready', 'kagent-api', 'keycloak-seed'],
        labels=['identity'],
    )

cmd_button(
    'ask-concierge',
    argv=['sh', '-c', INVOKE_AS + 'hack/invoke.sh concierge "$PROMPT"'],
    location=location.RESOURCE,
    resource='company-agents',
    text='Ask the concierge',
    icon_name='support_agent',
    inputs=[text_input('PROMPT', 'Prompt', 'Can I expense a team dinner for six, and who approves it?')],
)

# A prompt box on the k8s-triage agent: type a question, press the button.
cmd_button(
    'ask-k8s-triage',
    argv=['sh', '-c', LOCKED_AS + 'hack/invoke.sh k8s-triage "$PROMPT"'],
    location=location.RESOURCE,
    resource='agents-ready',
    text='Ask k8s-triage',
    icon_name='smart_toy',
    inputs=[text_input('PROMPT', 'Prompt', 'What is unhealthy in the demo namespace?')],
)
