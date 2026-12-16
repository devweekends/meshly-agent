package agent

import (
	"bufio"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/devweekends/meshly-control-plane/pkg/proto"
)

// Request numbers (decision 0031). Visitors reach an app through its tunnel as
// plain bytes (forward), and every byte still goes straight through, changed
// in nothing. A copy of each direction is also read on the side, as HTTP/1, to
// count the requests, the answers by class, and the time from a request to the
// first line of its answer. A stream that isn't HTTP (a database, a message
// queue) is simply not counted. The side readers never slow the stream: when
// one falls behind, its tap shuts and the rest of that stream goes uncounted.

// trafficMeter adds up each app's traffic between readings (metrics.go).
type trafficMeter struct {
	mu sync.Mutex
	by map[string]*proto.Traffic // by endpoint
}

func (m *trafficMeter) get(ep string) *proto.Traffic {
	if m.by == nil {
		m.by = map[string]*proto.Traffic{}
	}
	t := m.by[ep]
	if t == nil {
		t = &proto.Traffic{Buckets: make([]int, len(proto.TrafficBucketsMs))}
		m.by[ep] = t
	}
	return t
}

// answered records one answer to a request.
func (m *trafficMeter) answered(ep string, status int, took time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.get(ep)
	t.Requests++
	switch {
	case status >= 500:
		t.Errors++
	case status >= 400:
		t.ClientErrors++
	}
	ms := float64(took) / float64(time.Millisecond)
	t.MsSum += ms
	t.Timed++
	for i, le := range proto.TrafficBucketsMs {
		if ms <= le {
			t.Buckets[i]++
		}
	}
}

// refused records a visitor's connection the app did not accept: Piko answered
// it with 502 Bad Gateway. It counts as a request that failed.
func (m *trafficMeter) refused(ep string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.get(ep)
	t.Requests++
	t.Errors++
}

// take hands over what was counted since the last take, and starts again.
func (m *trafficMeter) take() map[string]proto.Traffic {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]proto.Traffic, len(m.by))
	for ep, t := range m.by {
		if t.Requests > 0 {
			out[ep] = *t
		}
	}
	m.by = nil
	return out
}

// tap is a writer that passes what it is given to a side reader and never
// blocks: when the reader is 32 writes behind, the tap shuts. Only the
// goroutine copying the stream writes to it and shuts it.
type tap struct {
	ch   chan []byte
	shut bool
}

func newTap() *tap { return &tap{ch: make(chan []byte, 32)} }

func (t *tap) Write(p []byte) (int, error) {
	if !t.shut {
		b := make([]byte, len(p))
		copy(b, p)
		select {
		case t.ch <- b:
		default:
			t.close()
		}
	}
	return len(p), nil // the stream never sees the tap fail
}

func (t *tap) close() {
	if !t.shut {
		t.shut = true
		close(t.ch)
	}
}

// Read is the side reader's end: what was written, then io.EOF once shut.
func (t *tap) reader() io.Reader { return &tapReader{ch: t.ch} }

type tapReader struct {
	ch  <-chan []byte
	buf []byte
}

func (r *tapReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		b, ok := <-r.ch
		if !ok {
			return 0, io.EOF
		}
		r.buf = b
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

// meterHTTP reads one stream's two directions as HTTP/1 and records each
// answer under ep. It returns when either side stops being HTTP, or ends.
func meterHTTP(m *trafficMeter, ep string, requests, answers io.Reader) {
	type asked struct {
		method string
		at     time.Time
	}
	pending := make(chan asked, 64)
	go func() {
		defer close(pending)
		br := bufio.NewReader(requests)
		for {
			r, err := http.ReadRequest(br)
			if err != nil {
				return // the stream ended, or isn't HTTP
			}
			select {
			case pending <- asked{r.Method, time.Now()}:
			default: // 64 unanswered requests on one stream: stop matching
				return
			}
			upgrade := r.Header.Get("Upgrade") != ""
			io.Copy(io.Discard, r.Body)
			r.Body.Close()
			if upgrade {
				return // a WebSocket: what follows isn't HTTP
			}
		}
	}()
	br := bufio.NewReader(answers)
	for a := range pending {
		var resp *http.Response
		for {
			var err error
			resp, err = http.ReadResponse(br, &http.Request{Method: a.method})
			if err != nil {
				return
			}
			// 100 Continue and the like come before the real answer.
			if resp.StatusCode < 200 && resp.StatusCode != http.StatusSwitchingProtocols {
				resp.Body.Close()
				continue
			}
			break
		}
		m.answered(ep, resp.StatusCode, time.Since(a.at))
		if resp.StatusCode == http.StatusSwitchingProtocols {
			return
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
}
