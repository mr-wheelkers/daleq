# Ideas

Designs that are worth having but not worth building yet. [PLAN.md](PLAN.md) keeps the protocol and data model
open for them (placement is a scoring function, nodes report capabilities and caches, jobs keep history), so
each can be added without breaking clusters already running.

**Rule:** build one only after the problem it solves shows up in real use, and the job history shows it is big
enough to pay for the complexity.

## Scheduling

### Data locality
Nodes report the blobs they hold, and placement scores a node higher when it already has a job's inputs. A
10 GB input should pull the job to the node that has it, unless that node is overloaded. Blobs move node to
node over the tailnet, with the coordinator tracking only who holds which hash, so it stops being a bottleneck
for large outputs.
- *Revisit when:* input transfer is a noticeable share of job time in the history.

### Warm-cache affinity
Prefer a node that already ran a similar job and kept its caches (same repo and lockfile, nearby sha, same job
family), and even queue behind a job finishing there when that is faster than a cold run elsewhere:
```
warm_here  = remaining(previous job) + warm_duration(family, node)
cold_there = cold_duration(family, other node) + blob transfer
→ wait for the warm node if warm_here < cold_there × margin
```
- Reuse **caches** only (DerivedData, Go/Gradle caches, `node_modules` keyed by lockfile hash), never a
  leftover workspace: stale outputs can make tests pass that should fail. A reused checkout gets `git clean`
  and a reset to the job's sha.
- Choosing to wait soft-reserves the node's next slot, with a deadline (predicted finish + slack); a missed
  deadline sends the job cold elsewhere.
- **Only when it beats the plain estimate:** turn it on per job family once there are enough warm and cold
  samples and the speedup is bigger than run-to-run noise; keep scoring predictions against outcomes and
  switch it off for a family where it stops winning. Before that, run it in shadow mode (log the choice,
  don't act).
- Guardrails: a disk budget per node for kept caches (LRU, evictions reported to the coordinator), a load cap
  above which warmth stops counting, and retention opt-in per job or plugin (`keep: [derived-data, go-cache]`).
- *Revisit when:* cold builds dominate wait time for some job family.

### ETA estimates
Estimate a running job's remaining time from, best first: past durations of the same fingerprint on that node,
plugin progress counts, then elapsed against the family median. Each estimate carries a confidence. Feeds
warm-cache affinity and provisioning.

## Provisioning

### Automatic installs with node policies
Catalog entries gain install methods per platform (mise, asdf, nix, a script), and each node gets a policy per
capability, drafted at `cluster join` from detection and edited by the user:
```json
{ "capabilities": {
    "go":          { "state": "present", "version": "1.23.2" },
    "python":      { "state": "auto" },
    "android-sdk": { "state": "ask" },
    "docker":      { "state": "never" } } }
```
`auto` lets the scheduler install, `ask` needs approval (notification or `daleq approve`), `never` forbids it.
Combinations the catalog rules out never appear. Installing runs as an `io` job on the target node, with its
own history; on success the node gains the capability for good. Off by default: installing software on
someone's machine is a trust question, and the README must say so.
- *Revisit when:* users keep hitting "needs an install" for the same tools.

### Wait or provision
With installs and ETAs, a "busy" job can choose:
```
remaining ≈ elapsed × (100 − p) / p      # or the history-based estimate
wait_cost      = min over capable nodes (remaining + heal time + jobs ahead for that slot)
provision_cost = install_time(capability, node) + blob transfer
→ provision if provision_cost < wait_cost × margin
```
Lean toward installing when demand for the capability keeps recurring (the install is amortised). When the two
are close, provision speculatively while waiting and take whichever is ready first. Once a job is committed to
a node it stays there; no re-deciding on every heartbeat.

### Model-drafted catalog notes
At join, an LLM may draft gotchas for tools that have no catalog entry, for the user to review. Hard platform
constraints stay in the hand-written catalog.

## Devices

### Remote device leases
An agent on one machine leasing a simulator on another: daleq proxies simctl, screenshots and input to the
node. A remote-device feature in its own right.
- *Revisit when:* agents commonly run on machines without the devices they need.

## Output

### Failure highlights kept by the supervisor
Failed jobs' MCP results show `highlights`, the first failure lines above the tail. Today the MCP server finds them
with a daemon-side grep of the whole log, each time a failed job's result is shown. The supervisor could keep them
as it streams (it already sees every line for progress), store them in `status.json` and serve them in the job
view, so every client (CLI, `daleq top`, notify) gets them at no cost and a 200 MB log is never rescanned.
- *Revisit when:* the job view is settled after the Phase 4 scheduler rewrite, or rescans of big failed logs show
  up in the daemon's CPU time.

## Access

### Probing access that needs the network
Today access capabilities are local and cheap (key files, `gh auth token`, keychain identities, provisioning
profiles) plus git remotes learned from real fetches. Some access can only be known by asking a service:
`aws sts get-caller-identity`, `gcloud auth list`, `kubectl auth can-i`, `docker login` state, `fastlane` or App
Store Connect API keys, a deploy target's reachability. Probing those on every node every 30 minutes costs time and
can rate-limit or alert; a better shape is user-declared access (`"access": ["deploy-prod"]` in a node's config) plus
on-demand probes run only when a queued job asks for them, cached with a TTL.
- *Revisit when:* jobs commonly fail on a node for lack of a login another node has.
