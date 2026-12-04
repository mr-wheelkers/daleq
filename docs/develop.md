# Develop

```bash
go vet ./... && go test -race ./...
```

CI (`.github/workflows/build.yml`) vets and cross-compiles every push to `main` and every pull request for macOS,
Linux and Windows on amd64 and arm64 (`scripts/dist.sh`, kept as a build artifact for 7 days); it does not run the
test suite, which runs locally. It does run three checks, and fails on any of them:

- `scripts/check-docs.sh`: every `daleq …` command and flag, MCP tool and argument, `.daleq.toml` and `config.json`
  key, `DALEQ_*` variable, link and repository path in the README, `docs/`, `SECURITY.md`, the skill and the slash
  commands must exist in the program. It is the `TestDocs` test; `scripts/check-docs.sh -v` lists what it could not
  check.
- `npx agnix@0.61.0 .` lints the skill, the hook configuration and the MCP configuration.
- `claude plugin validate --strict .` checks the plugin and marketplace manifests. It needs Claude Code installed,
  not signed in.

Pushing a `v*` tag publishes those binaries and their `SHA256SUMS` as a GitHub release, which `/daleq-setup` and
`scripts/install-release.sh` install from.

The supervisor tests cover:
- hangs, silent commands, chatty commands
- commands that ignore SIGTERM
- grandchildren holding the pipe
- fail_on, ready_on, cancel
- ready probes (HTTP, TCP, command): which check made the job ready, and that a probe never outlives its job

The daemon tests cover:
- pools, weights, locks, aging
- idempotency, bounded waits
- logs by offset, orphans, restarts
