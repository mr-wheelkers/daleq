#!/bin/sh
# Checks the documentation against the program: every `daleq …` command and flag in README.md, SECURITY.md, docs/,
# the skill and the slash commands against `daleq <command> --help`; MCP tools and their arguments against what
# `daleq mcp` lists; .daleq.toml examples and key lists against the project parser; config.json keys against the
# daemon's; DALEQ_* variables and field names against the source; relative links and repository paths against the
# files. The check is TestDocs in cmd/daleq/docs_test.go, which also says how to teach it an exception. CI runs
# this on every push to main and every pull request.
#
#   scripts/check-docs.sh       failures only
#   scripts/check-docs.sh -v    also how much it checked, and each code span it could not check ("assumption")
set -eu
cd "$(dirname "$0")/.."
exec go test -count=1 -run '^TestDocs' "$@" ./cmd/daleq
