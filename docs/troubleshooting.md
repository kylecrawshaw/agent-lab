# Troubleshooting

Problems seen while bringing the lab up. If yours is not here, open a [bug report](https://github.com/kylecrawshaw/agent-lab/issues/new/choose) without any keys or tokens in it.

- **`kubeadm init` fails with `connection refused` on `:8443` and the kubelet
  log (`minikube -p agent-lab ssh -- sudo journalctl -u kubelet`) says
  `unknown flag`.** Kubernetes 1.37's kubelet dropped some command-line flags.
  Don't pass kubelet flags with `--extra-config` in `MINIKUBE_START_ARGS`; run
  `minikube delete -p agent-lab` and `make cluster` again.
- **`make cluster` fails in `kubeadm init` with `connection refused` on
  `:8443`.** minikube is older than 1.39, which can't run Kubernetes 1.37.
  `cluster-up.sh` now stops early with this message. Upgrade minikube
  (`brew upgrade minikube`), then `minikube delete -p agent-lab` so the node is
  recreated from the newer image, and run `make cluster` again.
- **`kagent CLI is '1.0.2', this repo pins 1.1.0`.** The CLI in `./bin` (or on
  your `PATH`) is older than the version in `hack/lib.sh`. Run
  `make kagent-cli`, which downloads the pinned release and checks its SHA-256.
- **`this cluster runs kagent 1.0.2`.** The cluster was made before the lab
  moved to kagent 1.1.0, and the lab crosses a minor version on a fresh
  cluster: `make nuke && make up`. To keep the cluster, set
  `KAGENT_UPGRADE_IN_PLACE=1` and re-run the `kagent` resource. That path is
  untested here. Expect every worker pod to roll (each sandbox gets `SIGTERM`
  and is suspended), the development PostgreSQL to be re-applied with a new
  certificate, and every existing Session to stay on its 1.0.2 runtime until
  you run `kagent agent session upgrade <id>` for it. There is no rollback. If you try
  it, add what you saw here.
- **`kagent` fails at the Substrate step with `context deadline exceeded`.**
  The `kagent` namespace needs the `ate.dev/api-access=true` label; the CLI sets
  it. Check with `kubectl get ns kagent --show-labels`, then re-run the `kagent`
  resource in Tilt.
- **An Agent stays not Ready.** `kubectl -n kagent describe agent <name>`: the
  conditions name the unresolved reference (model config, harness, tool server).
- **A tool or model call returns 403 from inside a run.** That is Substrate's
  egress policy. Use a full DNS name (`svc.namespace.svc.cluster.local`), or
  add an `EgressPolicy` and list it in the Agent's `egressPolicyRefs`.
- **Runs hang with no answer.** Set `timeout` (and optionally `maxTokens`) on the
  ModelConfig; kagent does not bound a turn by default.
- **`skills` fails to push on macOS.** AirPlay Receiver listens on port 5000.
  Set `REGISTRY_PORT=5001` in `.env`; agents keep referencing `localhost:5000`,
  which atelet rewrites to the in-cluster registry either way.
- **An agent's skills don't load.** `kubectl -n kagent describe agent <name>`
  and the logs of the atelet pods in `ate-system` show pull errors; check the `registry` resource is up and `make skills` was run.
- **Slack shows :x:.** `kubectl -n kagent-triggers logs deploy/slack-bot`: an
  unknown agent (a connector alias whose key is not set) or the gateway's error.
- **401 from kagent after switching to `LAB_IDENTITY=locked`.** kagent now
  takes the caller only from a checked token, and both local ports
  (`localhost:8082` and `localhost:8083`) are oauth2-proxy. Send a token:
  `INVOKE_AS=alice hack/invoke.sh hello "hi"` (or `KAGENT_BEARER`). Tokens
  last 15 minutes, so get a fresh one rather than reusing an old
  `KAGENT_BEARER`. `make sessions` cannot work in this mode (the kagent CLI
  has no option to send a token); use the UI. A request with no token, only
  `X-User-Id`, an unsigned or expired token is refused on purpose;
  `make smoke-auth` shows which case you hit. If Slack gets 401s, check that
  `tilt trigger kagent` finished after the switch (`kubectl --context
  agent-lab -n kagent logs deploy/kagent-oauth2-proxy | tail` shows the
  proxy's view) and that the person's sign-in has not ended.
- **My old Slack thread started a new conversation.** Expected once, after
  switching to `LAB_IDENTITY=locked`. kagent records a Session's owner
  differently in that mode (from the token's issuer and email instead of the
  bare email), so a Session made in demo mode cannot be continued. The bot
  starts a new one with the thread's earlier messages and says so in one
  line; the old Session stays in kagent's database, unreachable.
- **An approval or question from before the switch fails.** Runs, approvals
  and questions started before a switch of `LAB_IDENTITY` belong to their
  earlier owner: a demo-mode run to the person's bare email, and a
  trigger-bridge run started before `LAB_IDENTITY` was set to kagent's
  default user `admin@kagent.dev` (the bridge sends its ServiceAccount token
  only from then on). kagent lets only the owner decide them, so their
  buttons stop working; ask again, and the new run belongs to the current
  owner. The old runs stay in kagent's database.
- **Port-forwards drop.** Tilt restarts them; `hack/port-forward.sh` retries in
  a loop if a pod restarts underneath.
