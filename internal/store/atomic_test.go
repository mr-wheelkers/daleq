package store

import (
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Status files are rewritten (temp file + rename) while other processes poll them: the node every few tens of
// milliseconds, the daemon, clients. Neither side may ever fail because of the other: a failed read looked like a
// missing supervisor (the job was orphaned), and a failed write lost the job's outcome. On Windows both happened
// whenever a read and a rename met, since plain opens do not share delete.
func TestAtomicWritesAndConcurrentReadsNeverFail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	type rec struct{ N int }
	if err := WriteJSON(path, rec{0}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(1500 * time.Millisecond)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var readErrs, writeErrs []error
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(deadline) {
				var v rec
				if err := ReadJSON(path, &v); err != nil {
					mu.Lock()
					readErrs = append(readErrs, err)
					mu.Unlock()
				}
			}
		}()
	}
	writes := 0
	for time.Now().Before(deadline) {
		writes++
		if err := WriteJSON(path, rec{writes}); err != nil {
			writeErrs = append(writeErrs, err)
		}
	}
	wg.Wait()
	if len(readErrs) > 0 || len(writeErrs) > 0 {
		first := func(errs []error) error {
			if len(errs) == 0 {
				return nil
			}
			return errs[0]
		}
		t.Fatalf("%d writes: %d failed (%v), %d reads failed (%v)", writes, len(writeErrs), first(writeErrs), len(readErrs), first(readErrs))
	}
	// Starved writers are as bad as failing ones: a supervisor's status would lag by seconds behind its job.
	if writes < 100 {
		t.Fatalf("only %d writes in 1.5 s next to busy readers", writes)
	}
	t.Logf("%d writes, no failures", writes)
}
