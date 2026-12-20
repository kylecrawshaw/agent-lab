# Good first issues

Starting points that were true when this file was written. Check the code
first; someone may have done them. Open an issue before starting so we do not
duplicate work. None of these need a cluster unless noted.

1. **Test the Slack live view.** `triggers/bridge/internal/slackbot/live.go`
   has no `live_test.go`. Its `stepTitle`/`stepStatus` helpers are good first
   targets. (`policy.go` and `store.go` got tests in the same change that added
   this file.)
2. **Harden `mcp-grafana`.** Its pod in
   `platform/observability/mcp-grafana.yaml` sets a seccomp profile and drops
   capabilities but not `runAsNonRoot` or `readOnlyRootFilesystem`, unlike the
   bridge and the MCP servers. Needs a cluster to check the image still starts.
3. **Look at `lgtm` and `alloy` security contexts.** Neither manifest in
   `platform/observability/` sets one. They may need root; find out and
   document or fix. Needs a cluster.
4. **Pin Docker base images by digest.** See the TODO in
   [maintainers.md](maintainers.md#pinned-actions-and-images).
5. **Improve a skill.** Pick one under `skills/acme/`, tighten its
   description so the right tasks match it, run `make skills`, and commit the
   digest file.
