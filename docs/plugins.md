# Plugins: device pools and leases

Plugins add job types and resource pools, all compiled into the one binary. A plugin job runs under the same
supervisor and watchdogs, leases slots from its pools, and returns a structured result. Slots left in a bad state
(timeout, hang, crash) are healed before anyone reuses them.

**iOS** (`--plugin ios`, simulator test runs; pools of iPhone, iPad and Apple Watch simulators):

```bash
cd MyApp && daleq submit --plugin ios --args '{"kind":"unit"}' --wait   # 0 passed, 1 failed, 2 build failed, 3 timeout, 4 infra
daleq submit --plugin ios --args '{"pool":"watch"}' --wait              # the same on a watch simulator
daleq submit --resource watch -- ./sim.sh test                          # any command, with a booted watch simulator
daleq lease watch                                                       # one for yourself (screenshots, UI work)
daleq pools                                                             # simulators: 2 of at most 3 up; sim/1 ready up …
daleq pools reset sim/2                                                 # heal a slot again after fixing it
```

The pools are `sim` (iPhone), `ipad` and `watch`. They share one limit, `max_devices` (default 3, about what an
M4 MacBook Air runs well): at most that many simulators are up at once across all three. A job or lease gets a
booted simulator; one is booted for it on demand (cloned from a per-pool golden simulator the first time), and
it stays up after use so the next job starts at once. When the limit is reached and another pool needs a device,
an idle one is shut down for it. A job given a slot finds its simulator's name in `DALEQ_SLOT_<POOL>`
(`daleq-watch-1`), which `xcrun simctl` accepts in place of a UDID.

daleq only ever boots, erases, clones or deletes simulators named `daleq-*`, so it can share a Mac with
[simq](https://github.com/mr-wheelkers/simq), which keeps to `simq-*`. Before 1.2.1 daleq named its simulators
`simq-*` too; it no longer touches those, and the ones simq does not use can be deleted with
`xcrun simctl delete UDID`.

While it runs, `daleq status`, `wait`, `top` and the MCP summaries show real counts read from xcodebuild's
output: `running (building, targets 2/3)`, then `running (testing, tests 37)`. Targets are those the build has
reached out of its dependency graph; xcodebuild prints no test total up front, so tests count without one.
Counts only, never percentages: a percentage sits at 99% for minutes and says nothing. Plugins report them with
`env.Progress(label, done, total)` (total 0 = unknown), usually from an `ExecOptions.OnLine` callback.

Per project it reads `.simq.toml` (simq's settings file, so a project set up for simq works unchanged). Configure it in
`config.json`:

```json
{"plugins": {"ios": {"max_devices": 3, "pools": {
  "sim":   {"model": "iPhone 17", "runtime": "26.5"},
  "watch": {"model": "Apple Watch Series 11 (46mm)", "size": 2},
  "ipad":  {}}}}}
```

A pool's `kind` (iphone, ipad, watch) comes from its name unless set; `model` defaults to the newest device of
its kind for the runtime, `runtime` to the newest installed, `size` to `max_devices`. Without `pools`, the older
`workers`, `model` and `runtime` keys set the `sim` pool.

**Your own devices.** The `shell` plugin turns any list of devices into a pool, with an optional heal command
that gets `DALEQ_POOL` and `DALEQ_SLOT`:

```json
{"plugins": {"shell": {"phones": {"slots": ["R5CT01", "R5CT02"], "heal": "adb -s $DALEQ_SLOT reboot", "heal_timeout_sec": 300}}}}
```

`daleq submit --resource phones -- ./ui-tests.sh` waits for a free phone and passes its id in
`DALEQ_SLOT_PHONES` (`phones:2` leases two, comma-separated). A run that times out, goes silent, is cancelled or
loses its supervisor leaves its slot dirty, and the heal runs before anyone else gets it. A failed heal is retried
after 30 s × failures, and three failures in a row mark the slot broken: `daleq doctor` reports it, queued jobs
that can no longer be served fail with the reason, and `daleq pools reset phones/R5CT02` heals it again once you
have fixed it.

**Holding a device yourself.** Interactive work, such as screenshots or poking at a simulator's UI, is not one
command, so an agent can lease a slot for itself instead of through a job (same machine only: the agent drives the
device directly):

```bash
daleq lease sim --note "login screen screenshots"   # prints the lease id and DALEQ_SLOT_SIM=daleq-2
daleq lease renew lease-3f9a1c2e                    # or run any daleq command with DALEQ_LEASE=lease-3f9a1c2e
daleq leases                                        # holder, time held, time active, idle, when it ends
daleq release lease-3f9a1c2e                        # the slot is healed before anyone else gets it
```

The MCP server has the same as `daleq_lease` and `daleq_release`; every daleq tool call renews the leases taken
through it, and they are released when the session ends. A lease is meant to be held only while it is used, so a
holder that goes quiet loses it: after `--ttl` (120 s) without a call, a queued job that needs the pool may
reclaim it; after `--lapse` (900 s) it ends anyway; and it ends after `--max` (2 h) however often it is renewed.
A compacted, cooled-down or crashed session therefore never keeps a scarce device. However a lease ends, the slot
is dirty and the plugin's heal runs before reuse. `daleq lease` exits 75 when no slot frees up within `--wait`.
Each lease records its holder (`--holder`, default `$CLAUDE_CODE_SESSION_ID`, which Claude Code sets), the time held and the time active
(within the TTL of a holder's call); `daleq pools`, `daleq doctor` and `daleq top` show them, with the last few
ended leases and why they ended. Leases survive daemon restarts with the rest of `pools.json`.
