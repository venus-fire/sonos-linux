# AGENTS.md

Sonos as a Linux audio output. Upstream is https://github.com/LuisEGR/sonos-linux,
cloned to this directory and installed rootless.

## What it is

A Go daemon that discovers Sonos speakers over SSDP, creates one PulseAudio null
sink per speaker ("Sonos - Den"), captures that sink's monitor with ffmpeg, MP3
encodes it, and serves it over HTTP to the speaker. It also polls the sink volume
every 500 ms and pushes it to the Sonos, and pauses the speaker when no client is
playing into the sink.

Speaker buffering means a 2 to 5 second delay. Music and podcasts are fine; video
and games are not.

## State on this host

- Discovered device: Sonos Beam (S14), zone name "Den", 10.0.0.161, RINCON_949F3ED1CB2201400.
- Installed binary and tray: `~/.local/lib/sonos-linux/{sonos-linux,tray.py}`.
- Launcher symlink: `~/.local/bin/sonos-linux`.
- Unit: `~/.config/systemd/user/sonos-linux.service`, enabled in
  `graphical-session.target.wants`, so it starts with the Plasma session.
- Sink: `sonos_den`, description "Sonos - Den".

## Toolchain and why

Upstream wants Go 1.22+ to build. There is no Go in the base image, and the image
is ostree so `dnf` is not an option. Go 1.27.4 comes from Homebrew
(`/home/linuxbrew/.linuxbrew/bin/go`); `go.mod` still says 1.22, which is fine.

Runtime deps are all present in the base image: `pactl` (pipewire-pulse),
`ffmpeg` at /usr/bin/ffmpeg, `/usr/bin/python3` with `gi` + GTK 3 + the
AppIndicator3 typelib. Note the agent's own `python3` on PATH is Hermes' bundled
interpreter and has no `gi`, so the tray only works when `python3` resolves to
`/usr/bin/python3`. The unit sets `Environment=PATH=/usr/local/bin:/usr/bin:/bin`
for exactly this reason.

## Codec

`SONOS_CODEC` selects the wire format, resolved by `audio.CodecFromEnv()` in
`audio/codec.go`. Default is `mp3-320`: 48 kHz, 320 kbps, no resample because 48
kHz is what the monitor runs at. `flac` is lossless at about 968 kbps but the
Beam drops a long FLAC stream every ten to thirty seconds, so it is not the
default; `mp3` reproduces the original upstream 192k/44.1k path, and `wav` is
uncompressed at 1536 kbps.

Measured on this speaker over forty seconds of continuous audio with a track
change in the middle: mp3-320 held PLAYING throughout, flac cycled back to
STOPPED repeatedly and only a re-attach revived it. If FLAC is ever made the
default again, run that test first. The device advertises all of them in
`ConnectionManager.GetProtocolInfo`; `audio/flac` was proven live against the
Beam here.

The content type comes from the codec, so the stream path extension and the
header always agree. If you add a codec, add its `Codec` value with `Ext`,
`ContentType` and ffmpeg args, and confirm the speaker lists that MIME type:

```
curl -s -X POST http://<speaker>:1400/MediaRenderer/ConnectionManager/Control \
  -H 'SOAPAction: "urn:schemas-upnp-org:service:ConnectionManager:1#GetProtocolInfo"' \
  -H 'Content-Type: text/xml; charset="utf-8"' \
  --data '<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetProtocolInfo xmlns:u="urn:schemas-upnp-org:service:ConnectionManager:1"/></s:Body></s:Envelope>'
```

To switch on this host without editing the repo, `systemctl --user edit
sonos-linux` and add `Environment=SONOS_CODEC=mp3` under `[Service]`. Log line
`Stream codec: flac (audio/flac)` at startup is the confirmation.

## Rebuild and reinstall

```
cd ~/Projects/sonos-linux
PATH=/home/linuxbrew/.linuxbrew/bin:$PATH make user-install
systemctl --user restart sonos-linux
```

`make user-install` (added locally, not upstream) builds, copies the binary and
tray script to `~/.local/lib/sonos-linux`, links `~/.local/bin/sonos-linux`, and
installs `sonos-linux.user.service` as `~/.config/systemd/user/sonos-linux.service`.
`make user-uninstall` reverses it. The upstream `install`/`enable` targets write to
`/usr/local` and `/usr/lib/systemd/user`, so they need root and do not work here.

## Verification

```
systemctl --user status sonos-linux
pactl list short sinks | grep sonos
~/.local/bin/sonos-linux --scan-devices     # discovery only, starts no stream
journalctl --user -u sonos-linux -f          # log lines: "Audio detected, resuming Sonos"
```

To prove the audio path end to end, play a short clip into the sink and watch the
log:

```
ffmpeg -y -f lavfi -i 'sine=frequency=440:duration=2' -af volume=0.15 /tmp/tone.wav
paplay --device=sonos_den /tmp/tone.wav
```

Expected: "Audio detected, resuming Sonos", `[stream] GET /stream/den.mp3 from
10.0.0.161`, then "No audio, stopping Sonos" when it ends, and the speaker's
`CurrentTransportState` goes PLAYING then PAUSED_PLAYBACK.

## Local modification: the tray

Upstream `tray.py` uses `Gtk.StatusIcon`, which is XEmbed-based and therefore
invisible on KDE Plasma 6 Wayland. Commit `6bc4b74` switches to `AppIndicator3`
(StatusNotifierItem over D-Bus) and keeps `Gtk.StatusIcon` as a fallback when the
typelib is missing. The stdin/stdout contract with `tray.go` is unchanged. The
indicator registers as `org/ayatana/NotificationItem/sonos_linux`; Plasma drops
new items into the hidden-icons chevron at the right end of the panel, so it has
to be dragged out once through panel edit mode.

Git layout: `origin` is the fork `venus-fire/sonos-linux`, `upstream` is
`LuisEGR/sonos-linux`. `master` carries the two local commits and is the fork's
default branch; `local-wayland-tray` points at the same commit. Do not
fast-forward `master` from `upstream` without carrying these commits forward,
because upstream ships the XEmbed version.

## The sink and the default output

The service never sets the default sink, and it should not need to. But
WirePlumber restores a remembered default *by node name*: if `sonos_den` was
ever selected as the default, `~/.local/state/wireplumber/default-nodes` keeps
it in the chain, and the moment the service creates that sink it becomes the
default again. Everything the user plays then goes to the speaker, and this
service faithfully makes the speaker play it.

An `inspect` mismatch hides it: `pactl get-default-sink` can report the onboard
device while the stored default is still the speaker. Check both.

```
wpctl inspect @DEFAULT_AUDIO_SINK@            # what new streams follow
grep '^default.configured.audio.sink' ~/.local/state/wireplumber/default-nodes
```

Fix it with the sink running, not stopped: `wpctl set-default <id of the real
sink>`. Setting it while the sink is absent looks fixed and is not, because the
in-memory chain rewrites the file on the next default-node event. Editing the
file by hand has the same problem.

## Pausing, resuming and the pieces that break

Three rules, each learned from a failure on this host.

- **A paused Sonos drops its HTTP connection**, so a bare `Play` resumes
  nothing. Every resume goes through `attachAndPlay`, which re-sets the URI when
  the broadcaster has no clients.
- **Silence starves the speaker even when the app has not paused it.** A null
  sink whose inputs are idle produces a trickle of audio, the speaker's buffer
  drains, and it stops on its own while the app still believes it is playing.
  `monitorActivity` therefore asks the speaker for its transport state every ten
  seconds while audio is flowing, and re-attaches when it is not PLAYING or
  TRANSITIONING. Without that the speaker stops on the first gap between tracks
  and stays stopped.
- **A track change is not a stop.** Players close and reopen their stream
  between tracks, so a quiet tick means nothing. `SONOS_IDLE_GRACE` seconds of
  no input, four by default, are required before the speaker is paused.

## The encoder only runs while audio does

Upstream starts ffmpeg at boot and never stops it, so a paused speaker is fed
encoded digital silence forever. On this host that was 2.2 percent of one core
in ffmpeg, plus PipeWire wakeups to feed it.

`encoder.go` owns the process now. `Start()` brings ffmpeg up and returns once
the first byte has arrived; `Stop()` cancels the context, which kills ffmpeg,
and waits for the pump goroutine to finish. `monitorActivity` starts the encoder
and only then calls `attachAndPlay`, because a speaker that fetches a stream
which produces nothing stops again by itself. On idle it pauses the speaker,
calls `Broadcaster.Drop()` to end any attached client, then stops the encoder.

An encoder that ends without being asked to is still a fatal state: the pump
calls `os.Exit(1)` so systemd rebuilds sink, encoder and stream in the startup
path's order. `ctx.Err() != nil` is what distinguishes the intentional stop from
that case, so never cancel the app context to stop one encoder.

Startup no longer calls `player.Stop()` and attaches blindly. It attaches only
if `HasSinkInputs` is already true, so restarting the service does not hijack a
speaker that is playing something of its own.

## PulseAudio state comes from events, not polls

`audio/events.go` runs one `pactl subscribe` for the whole process and fans the
parsed events out to subscribers. Each fork of `pactl` is a client connect and
disconnect that PipeWire and WirePlumber have to service, and the old polling
design did four a second: sink volume twice a second, sink inputs twice a
second, sink liveness every five seconds. That was about 3 percent of one core
with nothing playing, which is why stopping ffmpeg alone did not show up in the
measurement.

`monitorActivity` keeps the set of stream indices on the sink from events and
queries only when an unknown index appears. The one second ticker still drives
the grace period and the heal check, but it reads local state, so it costs a
timer. A thirty second resync re-reads the sink in case an event was dropped.
`syncVolume` reacts to `change` events on its own sink index and keeps a thirty
second fallback. Setting the sink volume from the daemon itself produces one of
those events, and the `lastVolume` comparison is what stops that from looping.

Recovery from a state the process cannot fix in place, which is a suspend, a
PipeWire restart or a vanished sink: the encoder pipe ends or `SinkExists`
fails, and the process exits so systemd rebuilds the sink, the encoder and the
stream in the startup order. Rebuilding in place drifts from that path.

`StartEncoder` also waits for the first byte, up to three attempts. A freshly
created null sink can leave ffmpeg attached, visible in the mixer as a running
capture node, producing nothing at all.

Verification, after any change to either path:

```
# idle: no ffmpeg, no fork storm
pgrep -a ffmpeg                    # expect nothing while the speaker is paused
pgrep -af 'pactl subscribe'        # expect exactly one
# on demand: play a tone and watch the sequence
ffmpeg -y -f lavfi -i 'sine=frequency=440:duration=10' -af volume=0.15 /tmp/tone.wav
paplay --device=sonos_den /tmp/tone.wav
journalctl --user -u sonos-linux -f
```

Expected: `encoder started`, `Audio detected, resuming Sonos`, the speaker's
`GET /stream/den.*`, then after the tone ends `Silent for 4s, pausing Sonos` and
`encoder stopped`. Measured start latency from `paplay` to `encoder started` is
about 0.4 seconds. To measure the cost itself, sample `/proc/*/stat` for
pipewire, pipewire-pulse, wireplumber and ffmpeg over a fifteen second window
with the service running and again with it stopped, and compare.

## One application on the speaker

Routing a single app to the speaker means the default sink stays on the local
device and that app's stream is pinned to `sonos_den`. Doing that by hand lasts
one track: a player opens a new stream per track, and a stream with no recorded
target follows the default.

`extras/sonos-pin-app.py`, installed as `~/.local/bin/sonos-pin-app` and run by
`sonos-pin-app.service`, does the pinning. It reads
`~/.config/sonos-pin-app.json`:

```json
{"target": "sonos_den", "apps": ["Strawberry"]}
```

It watches `pactl subscribe` and re-checks every five seconds, moving a matching
stream whenever it is not already on the target, and does nothing while the sink
is absent. Add an application name to `apps` and restart the service.

`make user-install` installs both units. `sonos-pin-app.service` is wanted by
`graphical-session.target`, so it comes back with the session.

Disable the pin entirely with `systemctl --user disable --now sonos-pin-app` and
leave `apps` empty in the config, so a re-enable starts inert. The watcher moves
the stream back within a second or two, which reads in Plasma's audio settings as
"you cannot choose another output": the app is put back before the change sticks.
With the unit disabled a stream stays where it is put. Re-enable with
`systemctl --user enable --now sonos-pin-app` after putting the app name back in
the config.

Measured on 2026-12-02: over 1 day 21 hours the idle watcher accumulated 22h28m
of CPU, because `pactl subscribe` plus the five second recheck wakes it
constantly. It is not expensive in memory, but it is not free, and it is a reason
not to leave it running when nothing is pinned.

## Failure symptoms

- No sinks: discovery found nothing, or pactl is not talking to pipewire-pulse.
- Sinks exist but the speaker is silent: ffmpeg could not open
  `sonos_<name>.monitor`, or the speaker is on a different subnet from 10.0.0.0/24
  and cannot reach the HTTP stream port.
- Speaker plays then stops after a few seconds: no client is playing into the
  sink, which is the auto-pause working as designed.
- No tray icon: `python3` does not resolve to `/usr/bin/python3`, or the item is
  still in the hidden-icons chevron.
