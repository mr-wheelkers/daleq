# Several machines

> Cluster mode is the newest part of daleq, still experimental and growing fast. Its commands, the protocol between
> machines and this page may change between releases, outside the [versioning](versioning.md) promise, so every
> machine of a cluster should run the same daleq release.
> Everything else in daleq works on one machine without it.

One queue can span several machines (a Mac, a Linux box, a Windows PC), connected over any network where they can
reach each other: a LAN, Tailscale or WireGuard. One machine coordinates; every machine, the coordinator included,
runs jobs as a node.

```bash
daleq cluster init --advertise mac.local        # on the coordinator: prints a one-time join command
daleq cluster join mac.local:7787 TOKEN --ca FP # on each other machine
daleq cluster status                            # role, coordinator, nodes and what each has
daleq cluster token                             # another join command (each works once, for an hour)
daleq cluster token --for NODE                  # a join command that re-admits NODE with a new certificate
daleq cluster remove NODE                       # revoke a node's certificates
daleq cluster leave                             # make this machine single again
daleq cluster backup-ca DIR                     # keep the CA key safe (needed to recover the coordinator)
```

- **Security.** `cluster init` creates a small certificate authority. Joining sends a certificate request with
  the token over TLS pinned to the CA fingerprint in the join command, so the token never reaches an impostor.
  A token works once, and only for a node id the cluster does not have yet; `cluster token --for NODE` makes one
  that re-admits NODE (a machine that lost its key, or was removed) and retires its earlier certificate. From
  then on every call is mutual TLS (TLS 1.3): the coordinator only answers certificates its CA signed, a node can
  only sync as itself, and `cluster remove` revokes a node's certificates at once. Nothing is installed or opened
  beyond the coordinator's listening port (`--listen`, default `:7787`). The machines of a cluster trust each
  other: any of them can submit, cancel and read any job. [SECURITY.md](../SECURITY.md#clusters) says exactly what
  each member can see and do.
- **Agents need no cluster knowledge.** On a joined machine, `daleq submit`, MCP and the hook talk to the
  coordinator; the local daemon only runs that machine's node. What needs the submitter's files (the cwd check,
  a plugin's `Prepare`, the source fingerprint) happens on the submitting machine.
- **Placement.** Each node reports its OS, architecture, CPU budget, IO slots, memory, tags (`"tags"` in its
  `config.json`), plugin pools and capabilities: a built-in catalog detects git, go, python3, node, java, docker,
  xcode, ios-sim, android-sdk, cuda, directx, pwsh and msbuild with versions. A job may ask for `--os`, `--arch`,
  `--node`, `--tag`, `--memory MB` and `--needs go>=1.23` (repeatable); plugins add their own (iOS: darwin and
  ios-sim). Budgets, IO slots, memory, pools and node-scope locks are per node; `--lock NAME:cluster` is one holder
  across all machines. Among the nodes that fit, the least loaded gets the job.
- **Clear refusals.** A job no node could ever run fails at once with the reason: impossible in this cluster
  (`xcode cannot exist on linux`), or something to install on a named node (`install go>=1.24 on linux-box (it
  has go 1.23.2)`). A job that only has to wait says why in `status`, `wait`, MCP (`waiting`) and `daleq top`.
- **Snapshots: code travels with the job.** In a cluster, a job submitted from a git work tree carries a snapshot
  of it, so any node can run it: the commit, a git bundle of the commits the remote does not have yet, and a
  binary patch of everything uncommitted, untracked files included (ignored ones are not). It is built in a
  throwaway index, so your repository, index and stash are never touched. A node on another machine keeps one
  repository cache per source, fetches only what it lacks, checks the job out in a worktree of its own and runs it
  at the same relative directory; the worktree goes when the job ends. Fetching and checking out may take 30 minutes together;
  `daleq cancel` stops them too. It builds in its project's build folder
  inside daleq's folder, and nowhere else: see [Build folders](use.md#build-folders). On the machine it came from a job runs in
  place. `--here` (MCP `here`) keeps a job on its own machine; jobs outside git always stay there.
- **Pipelines.** A chain of jobs can cross machines, each job's outputs travelling to the next: see
  [pipelines.md](pipelines.md).
- **Output.** A node on another machine ships output to the coordinator in chunks by offset, and the plugin
  result with the outcome; the coordinator keeps a copy under the same log cap, so `logs`, `wait` and `status`
  work from any machine. A node that goes quiet past `lease_sec` (30 s) counts as lost: nothing new is placed on it,
  and its running jobs say `node NAME is not reporting`. They stay running for `lost_grace_sec` more (300 s),
  because a node that cannot reach the coordinator keeps running them; when it reports again they carry on.
  After that they end as `orphaned`. A job orphaned that way is taken back if the node returns and still runs
  it, unless it was cancelled, was submitted again, or held a lock or a pool slot. Time in which the coordinator
  itself did not run (its machine slept, its own jobs took every CPU) does not count against the nodes.
- **A node cut off from its coordinator.** Its jobs already running keep running. It retries the sync with a
  growing pause, from `poll_millis` up to a quarter of `lease_sec` while its lease may still be saved and up to
  30s after it lapsed, logs `sync failed: …` in its `daemon.log` once (again when the error
  changes, and every 10 minutes while it lasts), and `sync works again` when it is back. A node learns of jobs
  only through syncs, so a job that can only run there (`--here`, `--node`, files only there) waits meanwhile,
  even when submitted from that same machine: its client may still reach the coordinator while its daemon cannot
  (on macOS, Local Network access is granted per program). Its `waiting` names the node, when it last synced and
  that its daemon cannot reach the coordinator or is down; it starts once the node syncs again.
- **A job for a node that is not there.** `--node NODE` (or `--here`) while that node is not reporting waits until
  it syncs again; submit warns at once and the job's state says why. With `--if-node-up` the job fails at once
  instead.
- **A coordinator whose address changed.** A node knows its coordinator by the cluster's certificate authority; an
  address is only where it was last found. When no address it knows answers for two leases (a router gave the
  coordinator's machine another IP, say), the node asks the local network "who coordinates the cluster with this
  CA?" with a UDP broadcast on the cluster's port, every 30 s. The coordinator answers a question that names its
  CA, and the node connects to where the answer came from. It goes on only if that machine proves itself with a
  certificate of the cluster's CA, as on every connection, so a forged answer costs one failed connection. The node
  then keeps the new address (`found the coordinator on the local network at …` in its `daemon.log`). Connections
  still go one way only: nodes dial the coordinator, and nothing dials a node. A broadcast reaches one local
  network, not a VPN or another subnet: there, give the coordinator a name that stays (`cluster init --advertise
  NAME`). `"discovery": "off"` in `config.json` stops a coordinator from answering and a node from asking; a
  coordinator that listens on this machine only (`--listen 127.0.0.1:…`) never answers.
  Commands run on a node (`daleq submit`, `daleq list`, …) look the same way when the saved address cannot be
  reached: the address the node joined with, the other members' addresses, then the local network. They use what
  answers with the cluster's certificate for that one command; only the daemon changes the saved address.

**Windows nodes.** A Windows machine joins like any other (`daleq.exe cluster join …`). Jobs run under `cmd.exe` by
default; `--shell powershell|pwsh|bash|sh|cmd` picks another and sends the job to a node that has it. Each command
tree is a Job Object, so a kill takes all of it. `daleq service install` registers a scheduled task at logon. Git
never prompts on a node: snapshot checkouts run with Git Credential Manager set to never interactive. See
[Windows](windows.md) for how jobs behave there.

**Access.** Nodes also detect, locally and without reading any secret, what they can reach or sign with: `ssh-key`,
`gh-auth` (GitHub CLI logged in), `codesign` (macOS signing identities) and `ios-profiles` (provisioning profiles).
A deploy or signing step asks for them like any tool: `--needs ssh-key`, `--needs codesign`. Nodes also remember
whether fetching a snapshot's remote worked, so a big repository's jobs (whose snapshot does not carry all of its
history) avoid nodes without access to it. A failed fetch is forgotten after 10 minutes, so that a
failure that has passed (a full disk, a lock) does not keep jobs away for good; restarting the node's daemon forgets it at once. Remote URLs lose any credentials in them before they leave the machine.
A node checks a snapshot before git sees it: the commit must be a full hex id, and the remote an `https`, `http`,
`ssh`, `git` or `file` URL, an scp-like `host:path` or an absolute path; its git may only use those transports
(`GIT_ALLOW_PROTOCOL`), so remote helpers such as `ext::` are refused.

**Updating the cluster.** `daleq cluster update` (on the coordinator) installs the newest release on every machine;
`daleq cluster update v1.2.3` a certain one, `--node NODE` (repeatable) only the machines named, `--dry-run` only
the plan. It prints what each machine runs and would run, and asks before anything changes; without a terminal it
needs `--yes`.

```
mac                  darwin/arm64    1.0.0 -> 1.1.0
fedora               linux/amd64     1.0.0 -> 1.1.0
pc                   windows/amd64   1.0.0 -> 1.1.0   (this machine, last)
Update 3 machines to daleq 1.1.0? This machine downloads the binaries from https://github.com/mr-wheelkers/daleq/releases and hands them to the nodes. [y/N]
```

Only the coordinator talks to GitHub. It downloads the binary for every platform a node has, checks it (its
checksum in the release's `SHA256SUMS`, and its build provenance when `gh` is signed in there) and keeps it for the
nodes. Each node is then told, with its next sync, the release and the checksum of its binary. It fetches that
binary from the coordinator, over the cluster's own connection, so a node needs neither internet access nor `gh`.
It asks at every address it knows for the coordinator (the saved one, the one it joined with, the other members',
then the local network), so a saved name that stopped resolving does not stop the update.
It refuses a binary with another checksum, and installs it as `daleq update` does
([install.md](install.md#updating)): the daemon restarts on the new binary and running jobs keep going. The command prints one line per node as it comes back with
the new version, or says why it did not, and exits 1 if a machine was not updated. The coordinator updates itself
last: an older node can talk to a newer coordinator, but a daemon refuses requests from a newer one.

Nothing in a cluster updates by itself: nodes are told to update only while this command runs, and only the nodes
it names. A node that is offline then stays as it is; run the command again when it is back. A machine can refuse
with `"updates": "off"` in its `config.json`; the command then says that it refused. `daleq cluster status` shows
the version every machine runs.

**Moving the coordinator.** `daleq cluster move-coordinator NODE` (on the coordinator) hands the role to another
machine while jobs keep running: the new coordinator takes the whole state, every node follows it, and the old
coordinator becomes one of its nodes. If the coordinator is gone for good, run `daleq cluster move-coordinator NODE
--force --ca-key FILE` on the node taking over: it rebuilds the state from the snapshot every node keeps (refreshed
every `state_every_sec`, 300) and the CA key from `daleq cluster backup-ca`. That snapshot keeps job environment
variables by name only, so queued jobs that had any fail on takeover and need submitting again; the other nodes find it among their
peers once their coordinator has been quiet for twice `lease_sec`, and the jobs they run are adopted.
