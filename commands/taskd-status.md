---
description: Show taskd's queue, running jobs and recent results
allowed-tools: Bash(taskd list:*), Bash(taskd status:*)
---

Run `taskd list --limit 15` and summarise it for the user in a few lines: what is running (and for how long, and
whether it has gone quiet), what is queued, and recent failures with their kill reasons. If `taskd` is not found,
say it can be installed with /taskd-setup.
