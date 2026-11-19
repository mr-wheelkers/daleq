# Pipelines

Submit a whole chain at once and it keeps moving while the agent sleeps:
```bash
A=$(daleq submit --node mac --output build/app -- make app)
B=$(daleq submit --input $A:build/app --output report.xml -- ./run-tests build/app)
daleq fetch $B --to .          # unpack report.xml here, wherever B ran
```
`--output` keeps a path or glob when the job succeeds (a missing one fails it); `--input JOB:OUTPUT[:DIR]` unpacks
it into the next job's directory before it starts. When that job runs on the machine it was submitted from, that
directory is your checkout itself (the job runs where you are), so the input lands in your work tree: give it a
DIR (`--input $A:build/app:.daleq-in`) and gitignore it to keep the tree clean; on another machine it lands in the
job's own checkout. The submit says where. `--after JOB` only orders. A downstream job waits (`after
JOB (running)`) and is cancelled with the reason when an upstream job fails. MCP: `outputs`, `inputs`, `after`,
and `daleq_fetch`. Outputs and input directories are relative paths that stay inside the job's directory on
every OS (no `..`, root, drive or UNC prefix, with either slash). Unpacking, for an input or a fetch, never
writes outside its destination: it does not pass through a symlink, one from the archive or one already there,
and replaces an existing file or link instead of writing through it. Symlinks in outputs are kept when their
target stays inside by its text (relative, `..` only at the start).
