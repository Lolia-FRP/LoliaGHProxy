package proxy

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestColdGetStampede(t *testing.T) {
	const n = 32
	var requests atomic.Int32
	data := strings.Repeat("different consecutive blocks;", 5000)
	f := setup(t, testConfig(t), func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		io.WriteString(w, data)
	})
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			path := asset
			if i%2 != 0 {
				path = strings.Replace(path, "Test-Org/Example", "test-org/example", 1)
			}
			resp, err := f.open("GET", path)
			if err != nil {
				t.Error(err)
				return
			}
			defer resp.Body.Close()
			b, err := io.ReadAll(resp.Body)
			if err != nil || string(b) != data {
				t.Errorf("reader %d got %d bytes, err %v", i, len(b), err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if requests.Load() != 1 {
		t.Fatalf("%d upstream requests for one cold file", requests.Load())
	}
}
