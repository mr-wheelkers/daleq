# daleq v1 issues

Issues and feature requests found while dogfooding daleq v1 (`main`, e49e416)
during Phase 4 development. One line per item.

Status: `fixed in <commit>` · `recorded in IDEAS.md / PLAN.md` · `won't fix (why)`.

| # | Item | Source | Status |
|---|------|--------|--------|
| 1 | `version`/`ping` can't tell builds apart (an old daemon looks like current main): add the VCS revision + dirty flag to `version`, `ping`, the daemon start log and `doctor`; doctor warns on a CLI/daemon build mismatch | Phase 4 session | fixed in aeea4a2 |
| 2 | `startLocked` (internal/server/daemon.go) leases pool slots before `pickNodeLocked`; when no node is available it returns false without releasing them, so the slots stay busy | Phase 4 session | fixed in phase 4 (scheduler rewrite on `phase4-step2`; not touched on v1 to avoid conflicts) |
