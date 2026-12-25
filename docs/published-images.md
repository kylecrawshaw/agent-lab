# Published images

`.github/workflows/images.yaml` builds `company-kb`, `design-studio`,
`trigger-bridge` (also used by the slack-bot) and `access-broker` (per-person
identity, [identity.md](identity.md)) and publishes them to GHCR as
`ghcr.io/kylecrawshaw/agent-lab/<image>`:

- every push to `main` is tagged `sha-<short sha>`;
- pushing a tag such as `v0.1.0` publishes `0.1.0` and `0.1`;
- pull requests build the images for both `linux/amd64` and `linux/arm64`
  but do not push.

To cut a release, follow [releasing.md](releasing.md).

The manifests keep bare image names so Tilt can substitute its local builds. To
deploy the published images without Tilt, override them in your own
kustomization:

```yaml
resources:
  - github.com/kylecrawshaw/agent-lab/company?ref=v0.1.0
images:
  - name: company-kb
    newName: ghcr.io/kylecrawshaw/agent-lab/company-kb
    newTag: 0.1.0
  - name: design-studio
    newName: ghcr.io/kylecrawshaw/agent-lab/design-studio
    newTag: 0.1.0
```

The same works for `triggers/bridge/deploy` and `triggers/slack/deploy` with
`trigger-bridge`, and for `platform/access-broker/deploy` with `access-broker`. After the first publish, set each package's visibility to
public in the GitHub package settings if clusters should pull without a secret.
