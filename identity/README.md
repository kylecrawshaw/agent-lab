# identity/

Kustomize roots for per-person identity (`LAB_IDENTITY`, see
[docs/identity.md](../docs/identity.md)). Each folder renders the base at the
same path in the repository plus that base's `identity/` component:

| Folder | Base | Component |
|---|---|---|
| `identity/company` | `company/` | `company/identity` (company-kb checks tokens) |
| `identity/agents/company` | `agents/company/` | `agents/company/identity` (token passthrough to company-kb) |
| `identity/triggers/slack-locked` | `triggers/slack/deploy/base/` with the `triggers/slack/deploy/identity` changes | `triggers/slack/deploy/locked` (`identity.tokenOnly`: no `X-User-Id` beside a token, hand-offs as the person; `LAB_IDENTITY=locked` only) |
| `identity/triggers/bridge` | `triggers/bridge/deploy/` | `triggers/bridge/deploy/identity` (a ServiceAccount token instead of `X-User-Id`) |
| `identity/agents/connectors/linear` | `agents/connectors/linear/` | `agents/connectors/linear/identity` (Linear through the access broker, as the person; with `LINEAR_PER_USER`) |

The changes themselves live in the components, next to what they patch.
These roots exist only because kustomize refuses an overlay that sits inside
the folder of its own base. The Tiltfile applies them instead of the bases
when `LAB_IDENTITY` is set; `make test` and the lint workflow render them.
