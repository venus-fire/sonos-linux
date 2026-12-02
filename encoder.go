package main

import (
	"context"
	"io"
	"log"
	"os"
	"os/exec"
	"sync"

	"sonos-linux/audio"
	"sonos-linux/stream"
)

// encoder owns one ffmpeg capture, and only while it is needed.
//
// A null sink with nothing playing into it still produces silence, and encoding
// that silence is not free: measured on this host, a permanently running
// encoder cost about 2.2 percent of one core in ffmpeg and a further 2.3
// percent across PipeWire and WirePlumber, all of it to ship silence to a
// speaker that was paused anyway. So the encoder is started when an application
// plays into the sink and stopped once the speaker is paused.
//
// The order matters. The speaker is pointed at the stream only after the
// encoder has produced its first byte, because a speaker that fetches a stream
// which then produces nothing stops again on its own.
type encoder struct {
	app   context.Context
	sink  string
	codec audio.Codec
	out   *stream.Broadcaster

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
	on     bool
}

func newEncoder(app context.Context, sink string, codec audio.Codec, out *stream.Broadcaster) *encoder {
	return &encoder{app: app, sink: sink, codec: codec, out: out}
}

// Start brings the encoder up and returns once its first byte has arrived. It
// is a no-op when the encoder is already running.
func (e *encoder) Start() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.on {
		return nil
	}
	if err := e.app.Err(); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(e.app)
	cmd, reader, err := audio.StartEncoder(ctx, e.sink, e.codec)
	if err != nil {
		cancel()
		return err
	}

	done := make(chan struct{})
	e.cancel, e.done, e.on = cancel, done, true
	go e.pump(ctx, cmd, reader, done)
	log.Printf("[%s] encoder started", e.sink)
	return nil
}

// Stop kills the encoder and waits for it to be reaped. Cancelling the context
// is what ends ffmpeg; that state is not a failure, so the pump exits quietly.
func (e *encoder) Stop() {
	e.mu.Lock()
	if !e.on {
		e.mu.Unlock()
		return
	}
	cancel, done := e.cancel, e.done
	e.cancel, e.done, e.on = nil, nil, false
	e.mu.Unlock()

	cancel()
	<-done
	log.Printf("[%s] encoder stopped", e.sink)
}

// Running reports whether ffmpeg is currently capturing this sink.
func (e *encoder) Running() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.on
}

// pump copies encoder output to the broadcaster.
//
// An encoder that ends while it was not asked to is the suspend, PipeWire
// restart or dead-process case, and this process cannot rebuild the sink, the
// server and the speaker's URI in place without drifting from the startup path.
// Exiting lets systemd do it in the same order it always does.
func (e *encoder) pump(ctx context.Context, cmd *exec.Cmd, reader io.ReadCloser, done chan struct{}) {
	defer close(done)
	buf := make([]byte, 4096)
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			e.out.Write(buf[:n])
		}
		if err != nil {
			cmd.Wait()
			if e.app.Err() != nil || ctx.Err() != nil {
				return
			}
			log.Printf("[%s] encoder stopped: %v, restarting", e.sink, err)
			os.Exit(1)
		}
	}
}
