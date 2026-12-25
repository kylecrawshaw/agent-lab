# Architecture

How the lab's pieces connect. For setup see the [README](../README.md); for the parts that do not run on minikube see [What does not run on minikube](../README.md#what-does-not-run-on-minikube).

```mermaid
flowchart LR
  subgraph inputs
    ev[Kubernetes Events]
    wh[Webhooks / Alertmanager]
    cli[make invoke / kagent CLI / UI]
    sl[Slack]
  end
  subgraph minikube ["minikube (Kubernetes 1.37)"]
    br[trigger-bridge<br/>kagent-triggers]
    sb[slack-bot<br/>Socket Mode]
    kb[company-kb<br/>handbook MCP]
    subgraph identity ["per-person identity (LAB_IDENTITY)"]
      kc[Keycloak<br/>realm acme :8094]
      ab[access-broker<br/>sign-in, tokens :8093]
    end
    reg[(registry<br/>skills images)]
    subgraph kagent ["kagent 1.1.0 (namespace kagent)"]
      ctl[kagent-controller<br/>A2A gateway :8083]
      ui[kagent-ui :8080]
      tools[kagent-tool-server<br/>MCP]
      pg[(PostgreSQL)]
    end
    subgraph substrate ["Agent Substrate 1.1.0 (ate-system)"]
      api[ate-api / router]
      wk[gVisor worker pods<br/>one actor per Session]
    end
    al[Alloy<br/>collector]
    gf[Grafana stack<br/>Loki, Tempo, Prometheus]
    mg[mcp-grafana<br/>MCP]
  end
  ev --> br
  wh --> br
  sl <--> sb
  br -- A2A SendMessage --> ctl
  sb -- A2A --> ctl
  cli -- A2A --> ctl
  ui --> ctl
  ctl --> api --> wk
  wk -- MCP --> tools
  wk -- MCP --> kb
  wk -- MCP --> saas[(Stripe / Linear / GitHub<br/>hosted MCP)]
  reg -- skills by digest --> wk
  sb -. token per person .-> ab
  ab -. sign-in, refresh .-> kc
  kb -. JWKS .-> kc
  wk -- model API --> llm[(OpenAI / Anthropic / ...)]
  ctl -. OTLP .-> al
  wk -. OTLP .-> al
  al -. logs, metrics, traces .-> gf
  wk -- MCP --> mg --> gf
```

**How the pieces fit.** kagent decides *what* an agent does: Agents, their
templates, models and MCP tools are CRDs (`api.kagent.dev/v1alpha3`). Agent
Substrate decides *where* it runs: each conversation (Session) is an actor in
a gVisor sandbox on a worker pod, suspended to a snapshot when idle and resumed
on the next message. kagent 1.0 installs and drives Substrate itself.

**Per-person identity (optional).** With `LAB_IDENTITY` set in `.env`, two
more services run ([identity.md](identity.md)):

| Service | Namespace | Does |
|---|---|---|
| Keycloak | `keycloak` | the realm `acme`: people (`alice`, `bob`), their groups, and the tokens that name them |
| access-broker | `access-broker` | the sign-in pages people open from Slack; keeps each person's refresh token encrypted and gives the Slack bot a fresh access token per request |

The Slack bot sends each request to kagent with the person's token, kagent
passes it on to company-kb (`tokenPassthrough`), and company-kb checks it
against Keycloak's keys and shows that person only the handbook pages their
groups may read. kagent itself does not check the token in this step.
