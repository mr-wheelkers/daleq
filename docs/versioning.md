# Versioning

From 1.0.0 on, daleq follows [Semantic Versioning 2.0.0](https://semver.org/spec/v2.0.0.html). A version is
`MAJOR.MINOR.PATCH`, a release is the git tag `vMAJOR.MINOR.PATCH`, and `daleq version` prints the one you run.

- **MAJOR** changes when something the version covers stops working as it did.
- **MINOR** adds to it; what worked keeps working.
- **PATCH** fixes bugs and changes nothing else.

The version covers what people and agents build on: the CLI's commands, flags and exit codes, the MCP tools with
their arguments and result fields, and the keys of `.daleq.toml` and `config.json`. It does not cover the wording
of messages and other text meant for reading, the Go packages (all of them are internal), or cluster mode while
[cluster.md](cluster.md) calls it experimental.

`daleq version` also prints a schema number: the version of the JSON that clients, the daemon and nodes exchange.
A daemon refuses a request with a newer schema than its own and says to update.
