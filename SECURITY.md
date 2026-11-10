# Security

daleq runs commands that agents hand it, on your machine and on machines you join into a cluster, so a flaw in it
can matter. Please report security issues privately, not in public issues: use **Report a vulnerability** on the
repository's Security tab (GitHub private vulnerability reporting). Include what you found, how to reproduce it, and
which version (`daleq version`) you ran.

Fixes go into the next release, and the report is credited unless you ask otherwise.

## What daleq does and does not do

- It runs only the commands its clients submit, as your user, with the daemon's environment plus what the submit
  passes. It never runs anything on its own, except the heal commands you configure for device pools.
- Its state (commands, environments, output) is stored in its home directory, readable only by your user.
- The daemon listens on a unix socket in its home, not on the network. A cluster coordinator listens on one TCP
  port, and every call to it uses mutual TLS with certificates from the cluster's own CA.
- It has no telemetry.
