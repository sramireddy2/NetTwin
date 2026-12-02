// Package probe measures a path the way an operator would by hand, and reports what it saw
// as data: how many packets came back, how long they took, and what the network said about
// the ones that did not.
package probe

import (
	"context"
	"math"
	"slices"
	"time"
)

// RTT summarises round-trip times in milliseconds.
type RTT struct {
	Min    float64 `json:"min"`
	Avg    float64 `json:"avg"`
	Max    float64 `json:"max"`
	P95    float64 `json:"p95"`
	Jitter float64 `json:"jitter"` // mean difference between consecutive replies
}

func ms(d time.Duration) float64 {
	return math.Round(float64(d)/float64(time.Millisecond)*1000) / 1000
}

// summarise reduces samples, given in the order the requests were sent, to an RTT. It
// returns nil when nothing came back.
func summarise(samples []time.Duration) *RTT {
	if len(samples) == 0 {
		return nil
	}
	var sum, jitter time.Duration
	for i, s := range samples {
		sum += s
		if i > 0 {
			jitter += (s - samples[i-1]).Abs()
		}
	}
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	// Nearest-rank percentile: the smallest sample that at least 95% are at or below.
	p95 := sorted[int(math.Ceil(0.95*float64(len(sorted))))-1]
	r := &RTT{
		Min: ms(sorted[0]),
		Avg: ms(sum / time.Duration(len(samples))),
		Max: ms(sorted[len(sorted)-1]),
		P95: ms(p95),
	}
	if len(samples) > 1 {
		r.Jitter = ms(jitter / time.Duration(len(samples)-1))
	}
	return r
}

func lossPct(sent, received int) float64 {
	if sent == 0 {
		return 0
	}
	return math.Round(float64(sent-received)/float64(sent)*10000) / 100
}

// Outcome of one request in a burst.
const (
	pending = iota
	replied
	failed
)

// burst is the bookkeeping shared by every probe that sends numbered requests at a fixed
// interval and waits for numbered replies: which were answered, when, and in what order.
type burst struct {
	sentAt     []time.Time
	rtt        []time.Duration
	state      []uint8
	next       int // the next sequence number to send
	settled    int // requests that got a reply or a definite failure
	received   int
	duplicates int
	outOfOrder int
	highest    int // highest sequence number answered so far
}

func newBurst(count int) *burst {
	return &burst{
		sentAt:  make([]time.Time, count),
		rtt:     make([]time.Duration, count),
		state:   make([]uint8, count),
		highest: -1,
	}
}

// reply records the answer to request seq that arrived at the given time.
func (b *burst) reply(seq int, at time.Time) {
	if seq < 0 || seq >= b.next {
		return // an answer to something this burst never sent
	}
	if b.state[seq] == replied {
		b.duplicates++
		return
	}
	if b.state[seq] == pending {
		b.settled++
	}
	b.state[seq] = replied
	b.rtt[seq] = at.Sub(b.sentAt[seq])
	b.received++
	if seq < b.highest {
		b.outOfOrder++
	} else {
		b.highest = seq
	}
}

// fail records that request seq will not be answered. It reports whether that was news.
func (b *burst) fail(seq int) bool {
	if seq < 0 || seq >= b.next || b.state[seq] != pending {
		return false
	}
	b.state[seq] = failed
	b.settled++
	return true
}

// samples returns the round-trip times of the answered requests in send order.
func (b *burst) samples() []time.Duration {
	out := make([]time.Duration, 0, b.received)
	for seq, state := range b.state {
		if state == replied {
			out = append(out, b.rtt[seq])
		}
	}
	return out
}

// run drives the burst: send is called once per request, interval apart, and every value
// arriving on events is handed to handle. It returns when every request is settled, when
// timeout has passed since the last request went out, or when ctx ends. A send that returns
// an error settles its request as failed after onSendError has seen it.
func run[E any](
	ctx context.Context,
	b *burst,
	interval, timeout time.Duration,
	send func(seq int) error,
	onSendError func(error),
	events <-chan E,
	handle func(E),
) {
	count := len(b.state)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var deadline <-chan time.Time

	sendNext := func() {
		seq := b.next
		b.sentAt[seq] = time.Now()
		b.next++
		if err := send(seq); err != nil {
			onSendError(err)
			b.fail(seq)
		}
		if b.next == count {
			ticker.Stop()
			deadline = time.After(timeout)
		}
	}

	sendNext()
	for b.settled < count {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if b.next < count {
				sendNext()
			}
		case ev, ok := <-events:
			if !ok {
				return
			}
			handle(ev)
		case <-deadline:
			return
		}
	}
}
