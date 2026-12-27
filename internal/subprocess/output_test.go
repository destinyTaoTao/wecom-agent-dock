package subprocess

import (
	"strings"
	"sync"
	"testing"
)

func TestBoundedDiagnosticDropsCompletePayloadOnOverflow(t *testing.T) {
	var d Output
	var wg sync.WaitGroup
	d.Write([]byte("sensitive prefix"))
	for range 8 {
		wg.Go(func() {
			data := []byte(strings.Repeat("a", maxDiagnosticBytes/4))
			if n, err := d.Write(data); err != nil || n != len(data) {
				t.Error("writer must drain stderr")
			}
		})
	}
	wg.Wait()
	d.Write([]byte("sensitive suffix"))
	if got := d.String(); got != "[oversized CLI diagnostic omitted]" || d.data != nil {
		t.Error("retained partial diagnostic")
	}
}
