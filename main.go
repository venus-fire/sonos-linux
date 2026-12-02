package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"sonos-linux/audio"
	"sonos-linux/sonos"
	"sonos-linux/stream"
)

var requiredPackages = map[string]string{
	"pactl":  "pulseaudio-utils",
	"ffmpeg": "ffmpeg",
}

func ensureDeps() {
	var missing []string
	for bin, pkg := range requiredPackages {
		if _, err := exec.LookPath(bin); err != nil {
			missing = append(missing, pkg)
		}
	}
	if len(missing) == 0 {
		return
	}

	log.Fatalf("Missing dependencies. Install with:\n  sudo apt install %s", strings.Join(missing, " "))
}

type deviceStream struct {
	device      *sonos.Device
	sinkName    string
	moduleIdx   int
	player      *sonos.Player
	broadcaster *stream.Broadcaster
	streamURL   string
	enc         *encoder
}

func main() {
	scanOnly := len(os.Args) > 1 && os.Args[1] == "--scan-devices"

	if scanOnly {
		runScan()
		return
	}

	ensureDeps()
	run()
}

func runScan() {
	fmt.Println("Discovering Sonos devices...")
	devices, err := sonos.Discover(5 * time.Second)
	if err != nil {
		log.Fatalf("Discovery failed: %v", err)
	}
	if len(devices) == 0 {
		log.Fatal("No Sonos devices found")
	}

	fmt.Printf("\nFound %d device(s):\n\n", len(devices))
	for _, d := range devices {
		printDevice(d)
	}
}

func printDevice(d *sonos.Device) {
	canPlay := "yes"
	if !d.CanPlay() {
		canPlay = "no"
	}
	coord := ""
	if d.IsCoord {
		coord = " (coordinator)"
	}
	fmt.Printf("  %s\n", d.Name)
	fmt.Printf("    IP:        %s\n", d.IP)
	fmt.Printf("    Model:     %s (%s)\n", d.ModelName, d.ModelNumber)
	fmt.Printf("    UUID:      %s\n", d.UUID)
	fmt.Printf("    Serial:    %s\n", d.SerialNumber)
	fmt.Printf("    Software:  %s\n", d.SoftwareVersion)
	fmt.Printf("    Hardware:  %s\n", d.HardwareVersion)
	fmt.Printf("    Group:     %s%s\n", d.GroupID, coord)
	fmt.Printf("    Invisible: %v\n", d.Invisible)
	fmt.Printf("    Can play:  %s\n", canPlay)
	fmt.Println()
}

func run() {
	// Discover devices
	fmt.Println("Discovering Sonos devices...")
	devices, err := sonos.Discover(5 * time.Second)
	if err != nil {
		log.Fatalf("Discovery failed: %v", err)
	}
	if len(devices) == 0 {
		log.Fatal("No Sonos devices found")
	}

	fmt.Printf("Found %d device(s)\n", len(devices))
	for _, d := range devices {
		printDevice(d)
	}

	// Filter to playable devices
	var playable []*sonos.Device
	for _, d := range devices {
		if d.CanPlay() {
			playable = append(playable, d)
		}
	}
	if len(playable) == 0 {
		log.Fatal("No playable Sonos devices found")
	}

	// Clean up orphaned sinks
	audio.CleanOrphanedSinks()

	// Determine local IP
	localIP, err := localIPFor(playable[0].IP)
	if err != nil {
		log.Fatalf("Failed to determine local IP: %v", err)
	}

	codec := audio.CodecFromEnv()
	fmt.Printf("Stream codec: %s (%s)\n", codec.Name, codec.ContentType)

	// Start HTTP server
	srv := stream.NewServer()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var streams []deviceStream

	// Set up a sink + encoder + stream for each playable device
	for _, dev := range playable {
		sanitized := audio.SanitizeName(dev.Name)
		sinkName := audio.SinkPrefix + sanitized
		description := "Sonos - " + dev.Name
		streamPath := "/stream/" + sanitized + "." + codec.Ext

		moduleIdx, err := audio.CreateSink(sinkName, description)
		if err != nil {
			log.Printf("Failed to create sink for %s: %v", dev.Name, err)
			continue
		}

		broadcaster := stream.NewBroadcaster(description, codec.ContentType)
		srv.AddStream(streamPath, broadcaster)

		built := deviceStream{
			device:      dev,
			sinkName:    sinkName,
			moduleIdx:   moduleIdx,
			player:      sonos.NewPlayer(dev),
			broadcaster: broadcaster,
		}
		built.enc = newEncoder(ctx, sinkName, codec, broadcaster)
		streams = append(streams, built)

		fmt.Printf("  Sonos - %-20s  sink: %s\n", dev.Name, sinkName)
	}

	if len(streams) == 0 {
		log.Fatal("Failed to set up any device streams")
	}

	port, err := srv.Start()
	if err != nil {
		log.Fatalf("Failed to start stream server: %v", err)
	}

	time.Sleep(time.Second)

	// Start a stream only if something is already playing into the sink. With
	// no client the speaker has nothing to read, so it is left alone rather
	// than being stopped and pointed at a stream that carries silence.
	for i := range streams {
		s := &streams[i]
		sanitized := audio.SanitizeName(s.device.Name)
		s.streamURL = fmt.Sprintf("http://%s:%d/stream/%s.%s",
			localIP, port, sanitized, codec.Ext)

		fmt.Printf("  %s → %s\n", s.device.Name, s.streamURL)

		if audio.HasSinkInputs(s.sinkName) && s.enc.Start() == nil {
			attachAndPlay(s)
		}
	}

	// Watch PulseAudio once for everyone. Polling it meant forking pactl four
	// times a second, which cost more CPU than the audio path itself.
	watcher := audio.StartWatcher(ctx)

	// Start volume sync, activity monitor and the liveness check for each stream
	for i := range streams {
		s := &streams[i]
		go syncVolume(ctx, *s, watcher)
		go monitorActivity(ctx, s, watcher)
		go supervise(ctx, s)
	}

	// Start system tray
	tray := startTray(devices, streams)

	fmt.Println("\nRoute your audio to any 'Sonos - <name>' sink in your sound settings.")
	fmt.Println("Press Ctrl+C or use tray Quit to stop.")

	// Wait for quit signal
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case <-sigCh:
	case <-tray.quit:
	}

	// Cleanup
	fmt.Println("\nStopping...")
	tray.stop()
	for _, s := range streams {
		s.player.Stop()
	}
	cancel()
	for _, s := range streams {
		s.enc.Stop()
		audio.DestroySink(s.moduleIdx)
	}
	srv.Stop()
}

// syncVolume syncs the PulseAudio sink volume to the Sonos device.
// On startup, reads Sonos volume and sets the sink to match.
// Then forwards user changes to Sonos, reacting to sink events rather than
// polling. A slow ticker resyncs in case an event was missed.
func syncVolume(ctx context.Context, s deviceStream, w *audio.Watcher) {
	// Initialize sink volume from current Sonos volume
	if vol, err := s.player.GetVolume(); err == nil {
		var sonosVol int
		fmt.Sscanf(vol, "%d", &sonosVol)
		sinkVol := sonosVol * 65536 / 100
		audio.SetSinkVolume(s.sinkName, sinkVol)
	}

	events, unsub := w.Subscribe()
	defer unsub()

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	sinkIdx := audio.GetSinkIndex(s.sinkName)

	// Start tracking from the current sink volume so we don't
	// send a volume change on the first tick
	lastVolume := audio.GetSinkVolume(s.sinkName)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sinkIdx = audio.GetSinkIndex(s.sinkName)
		case ev, ok := <-events:
			if !ok {
				return
			}
			// Only a change on our own sink can be a volume change. Our own
			// SetSinkVolume produces one of these too, and comparing against
			// lastVolume is what keeps that from becoming a loop.
			if ev.Kind != "sink" || sinkIdx == "" || strconv.Itoa(ev.Index) != sinkIdx {
				continue
			}
		}

		sinkVol := audio.GetSinkVolume(s.sinkName)
		if sinkVol < 0 || sinkVol == lastVolume {
			continue
		}
		lastVolume = sinkVol

		// Map sink volume (0-65536) to Sonos volume (0-100)
		sonosVol := sinkVol * 100 / 65536
		sonosVol = min(sonosVol, 100)
		s.player.SetVolume(sonosVol)
	}
}

// attachAndPlay points the speaker at our stream and starts it.
//
// Re-attaching is the part that matters. A paused Sonos closes its HTTP
// connection, so a bare Play resumes a stream that no longer exists and the
// speaker sits there stopped. With no client attached, the URI has to be set
// again first.
func attachAndPlay(s *deviceStream) {
	if s.broadcaster == nil || s.broadcaster.Clients() == 0 {
		if err := s.player.SetAVTransportURI(s.streamURL); err != nil {
			log.Printf("Failed to set URI on %s: %v", s.device.Name, err)
			return
		}
	}
	if err := s.player.Play(); err != nil {
		log.Printf("Failed to start playback on %s: %v", s.device.Name, err)
	}
}

// idleGrace is how long the sink may have no input before the speaker is
// paused. A player swapping tracks drops its stream and opens a new one, and
// pausing on the first quiet tick made the speaker stop between tracks.
func idleGrace() time.Duration {
	if v := os.Getenv("SONOS_IDLE_GRACE"); v != "" {
		if secs, err := strconv.ParseFloat(v, 64); err == nil && secs >= 0 {
			return time.Duration(secs * float64(time.Second))
		}
	}
	return 4 * time.Second
}

// monitorActivity watches for sink inputs. When no apps have played to our sink
// for the grace period, pause the speaker and stop the encoder. When an app
// starts playing, start the encoder and resume.
//
// The set of streams on the sink is tracked from PulseAudio events rather than
// re-queried every second. A ticker still drives the grace and the heal check,
// but it runs on local state, so its cost is a timer rather than four pactl
// forks a second. A slow resync covers a missed event.
func monitorActivity(ctx context.Context, s *deviceStream, w *audio.Watcher) {
	events, unsub := w.Subscribe()
	defer unsub()

	grace := idleGrace()
	wasActive := s.enc.Running()
	var quietSince time.Time
	lastHeal := time.Now()

	sinkIdx := audio.GetSinkIndex(s.sinkName)
	known := map[int]bool{}
	for _, i := range audio.SinkInputs(s.sinkName) {
		known[i] = true
	}

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	resync := time.NewTicker(30 * time.Second)
	defer resync.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-resync.C:
			sinkIdx = audio.GetSinkIndex(s.sinkName)
			known = map[int]bool{}
			for _, i := range audio.SinkInputs(s.sinkName) {
				known[i] = true
			}
		case ev, ok := <-events:
			if !ok {
				return
			}
			if ev.Kind != "sink-input" {
				continue
			}
			switch ev.Op {
			case "remove":
				delete(known, ev.Index)
			case "new", "change":
				// A stream we already know about produces these constantly;
				// only an unknown one is worth a query.
				if !known[ev.Index] && audio.SinkInputOnSink(sinkIdx, ev.Index) {
					known[ev.Index] = true
				}
			}
		}

		if len(known) > 0 {
			quietSince = time.Time{}
			if !wasActive {
				// The encoder comes up before the speaker is pointed at the
				// stream. A speaker that fetches a stream which then produces
				// nothing stops on its own.
				if err := s.enc.Start(); err != nil {
					log.Printf("[%s] encoder failed to start: %v", s.device.Name, err)
					continue
				}
				log.Printf("[%s] Audio detected, resuming Sonos", s.device.Name)
				attachAndPlay(s)
				wasActive = true
				lastHeal = time.Now()
			} else if time.Since(lastHeal) >= 10*time.Second {
				// The speaker can end up stopped or paused while audio
				// keeps flowing, which is what a dropped stream looks
				// like from here. Point it back at the stream instead of
				// waiting for an input transition that never comes.
				switch st := s.player.TransportState(); st {
				case "", "PLAYING", "TRANSITIONING":
				default:
					log.Printf("[%s] speaker is %s while audio plays, re-attaching",
						s.device.Name, st)
					attachAndPlay(s)
				}
				lastHeal = time.Now()
			}
			continue
		}
		if quietSince.IsZero() {
			quietSince = time.Now()
			continue
		}
		if wasActive && time.Since(quietSince) >= grace {
			log.Printf("[%s] Silent for %.0fs, pausing Sonos",
				s.device.Name, grace.Seconds())
			s.player.Pause()
			// Nothing is playing into the sink, so nothing needs encoding.
			// Drop any lingering client first so it is not left waiting on a
			// stream that will not carry another byte.
			s.broadcaster.Drop()
			s.enc.Stop()
			wasActive = false
		}
	}
}

// supervise notices the states this process cannot recover from in place: the
// sink disappeared, which is what a suspend or a PipeWire restart looks like,
// or the speaker has gone away. Exiting lets systemd rebuild the sink, the
// encoder and the stream in the same order the startup path does.
func supervise(ctx context.Context, s *deviceStream) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !audio.SinkExists(s.sinkName) {
				log.Printf("[%s] sink %s disappeared, restarting", s.device.Name, s.sinkName)
				os.Exit(1)
			}
		}
	}
}

func localIPFor(remoteIP string) (string, error) {
	conn, err := net.Dial("udp", remoteIP+":1400")
	if err != nil {
		return "", err
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).IP.String(), nil
}
