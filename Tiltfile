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
#   jaeger       OTLP endpoint and trace UI
#   agents       example Agents (agents/), then agents-ready waits for them
#   trigger-bridge   Kubernetes Events and webhooks -> agent runs
#   flaky-api    a crash-looping demo workload (start it by hand)
#   try-*        buttons that send a prompt, a webhook or an alert

load('ext://uibutton', 'cmd_button', 'location', 'text_input')

PROFILE = os.getenv('MINIKUBE_PROFILE', 'inference')
NS = os.getenv('KAGENT_NAMESPACE', 'kagent')
UI_PORT = os.getenv('KAGENT_UI_PORT', '8082')
API_PORT = os.getenv('KAGENT_API_PORT', '8083')
JAEGER_PORT = os.getenv('JAEGER_UI_PORT', '16686')
BRIDGE_PORT = os.getenv('BRIDGE_PORT', '8090')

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
local_resource(
    'kagent',
    cmd='hack/kagent-install.sh',
    deps=['platform/kagent', 'hack/kagent-install.sh', '.env'],
    resource_deps=['cluster'],
    labels=['platform'],
)

local_resource(
    'kagent-ui',
    serve_cmd='hack/port-forward.sh %s kagent-ui %s:8080' % (NS, UI_PORT),
    readiness_probe=probe(http_get=http_get_action(port=int(UI_PORT), path='/')),
    resource_deps=['kagent'],
    links=[link('http://localhost:%s' % UI_PORT, 'kagent UI')],
    labels=['platform'],
)

local_resource(
    'kagent-api',
    serve_cmd='hack/port-forward.sh %s kagent-controller %s:8083' % (NS, API_PORT),
    readiness_probe=probe(tcp_socket=tcp_socket_action(port=int(API_PORT))),
    resource_deps=['kagent'],
    links=[link('http://localhost:%s/agents/%s/hello/.well-known/agent-card.json' % (API_PORT, NS), 'hello agent card')],
    labels=['platform'],
)

# --- observability -----------------------------------------------------------

k8s_yaml('platform/observability/jaeger.yaml')
k8s_resource(
    'jaeger',
    objects=['observability:namespace'],
    port_forwards=['%s:16686' % JAEGER_PORT],
    resource_deps=['cluster'],
    links=[link('http://localhost:%s' % JAEGER_PORT, 'Jaeger traces')],
    labels=['observability'],
)

# --- agents ----------------------------------------------------------------

k8s_yaml(kustomize('agents'))
k8s_resource(
    new_name='agents',
    objects=[
        'hello:agenttemplate', 'hello:agent',
        'k8s-triage:agenttemplate', 'k8s-triage:agent',
        'incident-report:agenttemplate', 'incident-report:agent',
    ],
    resource_deps=['kagent'],
    labels=['agents'],
)

# Agents compile and prepare on Substrate before they take work.
local_resource(
    'agents-ready',
    cmd='kubectl --context %s -n %s wait --for=condition=Ready agent --all --timeout=15m && kubectl --context %s -n %s get agents' % (PROFILE, NS, PROFILE, NS),
    resource_deps=['agents'],
    labels=['agents'],
)

# --- triggers ----------------------------------------------------------------

# minikube runs containerd, so build on the host and load the image into the node.
custom_build(
    'trigger-bridge',
    'docker build -t $EXPECTED_REF triggers/bridge && minikube -p %s image load $EXPECTED_REF' % PROFILE,
    deps=['triggers/bridge/cmd', 'triggers/bridge/internal', 'triggers/bridge/go.mod', 'triggers/bridge/go.sum', 'triggers/bridge/Dockerfile'],
    disable_push=True,
)
bridge_yaml = kustomize('triggers/bridge/deploy')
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

local_resource(
    'try-hello',
    cmd='hack/invoke.sh hello "Say hello and tell me where you are running."',
    auto_init=False,
    trigger_mode=TRIGGER_MODE_MANUAL,
    resource_deps=['agents-ready', 'kagent-api'],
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

# A prompt box on the k8s-triage agent: type a question, press the button.
cmd_button(
    'ask-k8s-triage',
    argv=['sh', '-c', 'hack/invoke.sh k8s-triage "$PROMPT"'],
    location=location.RESOURCE,
    resource='agents-ready',
    text='Ask k8s-triage',
    icon_name='smart_toy',
    inputs=[text_input('PROMPT', 'Prompt', 'What is unhealthy in the demo namespace?')],
)
