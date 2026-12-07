package audit

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
)

// Several gomcp processes (the service, SSH sessions) may open a new SQLite
// audit database at the same moment; none of them may fail to start.
func TestSQLiteConcurrentFirstOpen(t *testing.T) {
	for round := 0; round < 10; round++ {
		path := filepath.Join(t.TempDir(), "state", "audit.db")
		var wg sync.WaitGroup
		errs := make(chan error, 4)
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				st, err := Open(context.Background(), Options{Driver: "sqlite", DSN: path, MaxOutput: -1})
				if err != nil {
					errs <- err
					return
				}
				st.Close()
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Errorf("round %d: %v", round, err)
		}
	}
}
