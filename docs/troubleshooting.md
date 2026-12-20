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
- **Port-forwards drop.** Tilt restarts them; `hack/port-forward.sh` retries in
  a loop if a pod restarts underneath.
