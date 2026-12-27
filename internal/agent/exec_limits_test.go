package agent

import (
	"errors"
	"strings"
	"sync"
	"testing"
)

func TestBoundedDiagnosticDropsCompletePayloadOnOverflow(t *testing.T) {
	var d diagnosticBuffer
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

func TestReadJSONLinesBoundsAndLineEndings(t *testing.T) {
	frame := "{" + strings.Repeat("x", 100000) + "}"
	var seen []int
	err := readJSONLines(strings.NewReader("verbose\n "+frame+"\r\n\n{}"), len(frame)+3, func(line []byte) bool {
		seen = append(seen, len(line))
		return false
	})
	if err != nil || len(seen) != 2 || seen[0] != len(frame) || seen[1] != 2 {
		t.Fatalf("frames %v: %v", seen, err)
	}
	err = readJSONLines(strings.NewReader(frame+"\n{}"), len(frame)-1, func(line []byte) bool { t.Error("oversized stream must stop"); return false })
	if !errors.Is(err, errOversizedEvent) {
		t.Fatal(err)
	}
	err = readJSONLines(strings.NewReader("{}\n"+frame), 3, func([]byte) bool { return true })
	if err != nil {
		t.Fatalf("callback stop ignored: %v", err)
	}
}
