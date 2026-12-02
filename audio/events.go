package audio

import (
	"bufio"
	"context"
	"log"
	"os/exec"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// PulseEvent is one parsed line of `pactl subscribe`.
type PulseEvent struct {
	Op    string // new, change, remove
	Kind  string // sink, sink-input, source, source-output, client, ...
	Index int
}

var eventLine = regexp.MustCompile(`Event '([a-z]+)' on ([a-z-]+) #(\d+)`)

// Watcher runs `pactl subscribe` once and fans its events out to subscribers.
//
// Polling PulseAudio means forking pactl, and each fork is a client connect and
// disconnect that PipeWire and WirePlumber both have to service. Checking the
// sink twice a second for inputs and twice a second for volume cost about five
// percent of one core on this host, measured with nothing playing. One
// long-lived subscription costs a blocked read instead, so state is only queried
// when something actually changes.
type Watcher struct {
	mu   sync.Mutex
	subs map[chan PulseEvent]struct{}
}

// StartWatcher begins watching. It restarts the subscription if it dies, which
// is what a PipeWire restart looks like from here.
func StartWatcher(ctx context.Context) *Watcher {
	w := &Watcher{subs: make(map[chan PulseEvent]struct{})}
	go w.run(ctx)
	return w
}

func (w *Watcher) run(ctx context.Context) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		cmd := exec.CommandContext(ctx, "pactl", "subscribe")
		out, err := cmd.StdoutPipe()
		if err == nil {
			if err = cmd.Start(); err == nil {
				scanner := bufio.NewScanner(out)
				for scanner.Scan() {
					w.publish(scanner.Text())
					backoff = time.Second
				}
				cmd.Wait()
			}
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("[pulse] subscribe: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (w *Watcher) publish(line string) {
	m := eventLine.FindStringSubmatch(line)
	if m == nil {
		return
	}
	idx, _ := strconv.Atoi(m[3])
	ev := PulseEvent{Op: m[1], Kind: m[2], Index: idx}

	w.mu.Lock()
	for ch := range w.subs {
		// A subscriber that cannot keep up misses events; every consumer also
		// resyncs on a timer, so a dropped event delays a reaction rather than
		// losing the state.
		select {
		case ch <- ev:
		default:
		}
	}
	w.mu.Unlock()
}

// Subscribe returns a channel of events and the function that stops them.
func (w *Watcher) Subscribe() (<-chan PulseEvent, func()) {
	ch := make(chan PulseEvent, 16)
	w.mu.Lock()
	w.subs[ch] = struct{}{}
	w.mu.Unlock()
	return ch, func() {
		w.mu.Lock()
		delete(w.subs, ch)
		w.mu.Unlock()
	}
}
