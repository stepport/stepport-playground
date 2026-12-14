package payments

import (
	"fmt"
	"sync"
	"testing"
)

func TestConcurrentStorage(t *testing.T) {
	var data store
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() {
			input := request{CustomerID: fmt.Sprint(i), Amount: int64(i + 1), Currency: "BRL"}
			p := newPayment(input, "AUTHORIZED")
			data.record(p)
			if got, ok := data.lookup(p.ID); !ok || got != p {
				t.Errorf("lookup %q returned %+v", p.ID, got)
			}
		})
	}
	wg.Wait()
	if len(data.entries) != 64 {
		t.Errorf("stored %d payments, want 64", len(data.entries))
	}
}
