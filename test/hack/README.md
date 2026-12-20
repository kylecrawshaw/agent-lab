# Tests for hack/

[bats](https://bats-core.readthedocs.io/) tests for the shell scripts, written
so they need no cluster, no network and no keys. Run them with:

```bash
bats test/hack        # or: make test-hack
```

Each test works on a copy of `hack/` in a temporary directory so that
`lib.sh` does not read your real `.env`, and puts stub commands first on
`PATH` where a script would otherwise call `minikube`.

bats is `apt install bats` on Debian and Ubuntu and `brew install bats-core` on
macOS.
