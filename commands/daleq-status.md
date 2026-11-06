---
description: Show daleq's queue, running jobs and recent results
allowed-tools: Bash(daleq list:*), Bash(daleq status:*)
---

Run `daleq list --limit 15` and summarise it for the user in a few lines: what is running (and for how long, and
whether it has gone quiet), what is queued, and recent failures with their kill reasons. If `daleq` is not found,
say it can be installed with /daleq-setup.
