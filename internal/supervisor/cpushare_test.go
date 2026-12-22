package supervisor

import (
	"slices"
	"testing"
)

// A job is told its share of the CPUs, and build tools get it in the variables they read, so that three jobs
// of weight 8 do not each start a compiler per core.
func TestJobIsToldItsCPUShare(t *testing.T) {
	env := cpuShareEnv([]string{"PATH=/bin"}, 8)
	for _, want := range []string{"DALEQ_CPUS=8", "CARGO_BUILD_JOBS=8", "CMAKE_BUILD_PARALLEL_LEVEL=8", "MAKEFLAGS=-j8"} {
		if !slices.Contains(env, want) {
			t.Errorf("no %s in %v", want, env)
		}
	}
}

// Weight 1 is also what a job has that never said how much it uses: one compiler at a time would cripple it.
func TestDefaultWeightDoesNotThrottleBuildTools(t *testing.T) {
	env := cpuShareEnv([]string{"PATH=/bin"}, 1)
	if !slices.Contains(env, "DALEQ_CPUS=1") {
		t.Errorf("no DALEQ_CPUS=1 in %v", env)
	}
	for _, kv := range env {
		if kv == "CARGO_BUILD_JOBS=1" || kv == "MAKEFLAGS=-j1" || kv == "CMAKE_BUILD_PARALLEL_LEVEL=1" {
			t.Errorf("%s throttles a job that named no weight", kv)
		}
	}
}

// What the job or the machine already sets wins; an io job (no share) gets nothing.
func TestCPUShareLeavesSetVariablesAlone(t *testing.T) {
	env := cpuShareEnv([]string{"CARGO_BUILD_JOBS=3", "MAKEFLAGS=-k"}, 8)
	if slices.Contains(env, "CARGO_BUILD_JOBS=8") || slices.Contains(env, "MAKEFLAGS=-j8") {
		t.Errorf("overrode a set variable: %v", env)
	}
	if !slices.Contains(env, "DALEQ_CPUS=8") {
		t.Errorf("no DALEQ_CPUS=8 in %v", env)
	}
	if got := cpuShareEnv([]string{"A=b"}, 0); len(got) != 1 {
		t.Errorf("a job without a share got %v", got)
	}
}
