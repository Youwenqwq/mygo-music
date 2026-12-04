package player

import (
	"errors"
	"sync"
	"time"

	"github.com/egoist/mygo/audio"

	"mygo-music/internal/i18n"
	"mygo-music/internal/music"
)

// Remote playback: a track of a PlaybackRemote source plays elsewhere, in the
// source's own app, and the player only tells it what to do, and asks, about
// once a second while it plays, how it's going. Between answers its position
// runs on by the clock. Paused, it asks nothing, and the app sleeps.

const (
	// remotePollEvery is how often a playing source is asked how it's going.
	remotePollEvery = time.Second
	// remoteIdlePollEvery is how often an observed remote source is checked
	// while paused or idle so external plays, skips or clears still sync.
	remoteIdlePollEvery = 2 * time.Second
	// remoteIdleErrorEvery backs off passive polling while a source is unreachable.
	remoteIdleErrorEvery = 5 * time.Second
	// remoteAudioDrift is how far local follow-audio may drift from the remote
	// room timeline (after subtracting learned output latency) before resyncing.
	remoteAudioDrift = 150 * time.Millisecond
	// remoteAudioSettle avoids sampling drift immediately after a seek.
	remoteAudioSettle = 300 * time.Millisecond
	// remoteGrace is how many answers a source may still speak of what it
	// played before, having been told to play something else.
	remoteGrace = 4
	// remoteDrift is how far a source's position may be from the clock's
	// without anything showing it.
	remoteDrift = 1500 * time.Millisecond
	// remoteSettle is how long after a command the answers may be from before
	// it landed, and don't count.
	remoteSettle = 1500 * time.Millisecond
	// remoteEndZone is how near its end a track is said to have ended, when
	// the source stops there.
	remoteEndZone = 2500 * time.Millisecond
	// remoteFailures is how many answers in a row may fail before the player
	// gives up on a source.
	remoteFailures = 3
)

// remote is how a track of a remote source is going.
type remote struct {
	src     music.Source
	started bool // the source was told to play it
	seen    bool // the source was seen playing it
	polling bool // an answer is on its way
	polls   int  // answers since it was told, until it was seen playing it
	fails   int  // answers failed in a row

	pos      time.Duration // the position at the time of at
	at       time.Time
	running  bool // the clock runs
	near     bool // it was last near its end
	duration time.Duration
	command  time.Time // the last command that moved it
}

// commands runs a source's commands in the order they were given, off the main
// thread, for a pause and a play not to pass each other on the way to a plugin.
type commands struct {
	mu   sync.Mutex
	list []func()
	busy bool
}

func (c *commands) add(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.list = append(c.list, fn)
	if !c.busy {
		c.busy = true
		go c.run()
	}
}

func (c *commands) run() {
	for {
		c.mu.Lock()
		if len(c.list) == 0 {
			c.busy = false
			c.mu.Unlock()
			return
		}
		fn := c.list[0]
		c.list = c.list[1:]
		c.mu.Unlock()
		fn()
	}
}

// command gives a source a command; if it fails, the bar says so.
func (p *Player) command(src music.Source, fn func() error) {
	gen := p.gen
	p.cmds.add(func() {
		if err := fn(); err != nil {
			p.post(func() {
				if gen == p.gen {
					p.remoteFailed(src, err)
				}
			})
		}
	})
}

// remoteFailed says why a remote source didn't do what it was told.
func (p *Player) remoteFailed(src music.Source, err error) {
	p.err = errorText(err)
	if errors.Is(err, music.ErrSignIn) || errors.Is(err, music.ErrSetup) {
		p.playing = false
		if p.remote != nil {
			p.remote.running = false
		}
		if p.Failed != nil {
			p.Failed(src.Info().ID, err)
		}
	}
	p.sync()
}

// loadRemote tells src to play the track at order[at], if play, or else just
// keeps it, to tell once asked: a session picked up shouldn't start anything.
func (p *Player) loadRemote(gen int, src music.Source, at, skipped, dir int, play bool, from time.Duration) {
	r := &remote{src: src}
	p.remote = r
	if !play {
		p.loading = false
		p.sync()
		return
	}
	ids, start := p.remoteQueue(src.Info().ID, at)
	p.cmds.add(func() {
		err := src.RemotePlay(ids, start, from.Milliseconds())
		p.post(func() {
			if gen != p.gen {
				return
			}
			p.loading = false
			if err != nil {
				p.remote = nil
				p.loadFailed(src.Info().ID, err, at, skipped, dir)
				return
			}
			r.started, r.running = true, true
			r.pos, r.at, r.command = from, p.now(), p.now()
			p.pending = 0
			if p.playing {
				p.record()
				p.remotePoll(r)
			} else {
				// Paused while it was on its way.
				p.playing = true
				p.remoteToggle()
			}
			p.sync()
		})
	})
}

// remoteQueue returns the IDs of the queue's tracks of source, in play order,
// and where among them order[at] is: the source goes on through them itself,
// as it would with the app closed.
func (p *Player) remoteQueue(source string, at int) ([]string, int) {
	var ids []string
	start := 0
	for k, i := range p.order {
		if k == at {
			start = len(ids)
		}
		if p.queue[i].Source == source {
			ids = append(ids, p.queue[i].ID)
		}
	}
	return ids, start
}

// remoteTimelinePosition is the unclamped position on the remote timeline,
// which may be negative during a start-lead prebuffer window.
func (p *Player) remoteTimelinePosition() time.Duration {
	r := p.remote
	pos := r.pos
	if r.running {
		pos += p.now().Sub(r.at)
	}
	if r.duration > 0 {
		pos = min(pos, r.duration)
	} else if d := p.track.Length(); d > 0 {
		pos = min(pos, d)
	}
	return pos
}

// remotePosition is where the track is by the last answer and the clock,
// clamped at 0 for UI rendering.
func (p *Player) remotePosition() time.Duration {
	pos := p.remoteTimelinePosition()
	if pos < 0 {
		return 0
	}
	return pos
}

// remoteToggle pauses or plays on.
func (p *Player) remoteToggle() {
	r := p.remote
	if p.playing {
		r.pos, r.running = p.remotePosition(), false
		r.at, r.command = p.now(), p.now()
		p.playing = false
		p.command(r.src, r.src.RemotePause)
		p.syncRemoteAudio()
		p.sync()
		return
	}
	p.playing = true
	r.running, r.at, r.command = true, p.now(), p.now()
	p.command(r.src, r.src.RemoteResume)
	p.syncRemoteAudio()
	p.remotePoll(r)
	p.sync()
}

// remoteSeek moves the track, showing it there at once.
func (p *Player) remoteSeek(t time.Duration) {
	r := p.remote
	r.pos, r.at, r.command = t, p.now(), p.now()
	r.near = false
	src := r.src
	ms := t.Milliseconds()
	p.command(src, func() error { return src.RemoteSeek(ms) })
	p.syncRemoteAudio()
	p.sync()
}

// remoteVolume sets the source's volume, only the last of those asked while
// the one before is on its way: a slider asks for many.
func (p *Player) remoteVolume(v float64) {
	r := p.remote
	if !r.started {
		return
	}
	p.cmds.mu.Lock()
	queued := p.volumeQueued
	p.volumeAsked, p.volumeQueued = int(v*100+0.5), true
	p.cmds.mu.Unlock()
	if queued {
		return
	}
	src := r.src
	p.command(src, func() error {
		p.cmds.mu.Lock()
		percent := p.volumeAsked
		p.volumeQueued = false
		p.cmds.mu.Unlock()
		return src.RemoteVolume(percent)
	})
}

// remotePoll asks the source how it's going in a moment, unless it's asked
// already. Nothing is asked unless the listener wants it to play.
func (p *Player) remotePoll(r *remote) {
	if r.polling || !p.playing || p.remote != r {
		return
	}
	r.polling = true
	p.after(remotePollEvery, func() {
		st, err := r.src.RemoteState()
		quiet := p.Quiet
		if quiet == nil {
			quiet = p.post
		}
		quiet(func() {
			r.polling = false
			if p.remote == r && p.playing && r.started {
				p.remoteAnswered(r, st, err)
			}
		})
	})
}

// remoteAnswered takes how the source says it's going, and redraws only if
// that changed what shows.
func (p *Player) remoteAnswered(r *remote, st *music.RemoteState, err error) {
	if err != nil {
		r.fails++
		if errors.Is(err, music.ErrSignIn) || errors.Is(err, music.ErrSetup) || r.fails >= remoteFailures {
			p.playing, r.running = false, false
			r.pos, r.at = p.remotePositionStopped(r), p.now()
			p.remoteFailed(r.src, err)
			p.post(func() {})
			return
		}
		p.remotePoll(r)
		return
	}
	r.fails = 0
	if !r.seen {
		r.polls++
	}
	waiting := !r.seen && r.polls < remoteGrace
	settling := p.now().Sub(r.command) < remoteSettle
	switch {
	case st == nil:
		// Nothing plays there.
		if waiting {
			p.remotePoll(r)
			return
		}
		if p.remoteObserved == r.src {
			p.remoteCleared(r)
			return
		}
		p.remoteEnded(r)
	case st.TrackID != "" && st.TrackID != p.track.ID:
		if waiting {
			p.remotePoll(r)
			return
		}
		p.remoteMoved(r, st)
	case !st.Playing:
		if waiting || settling {
			p.remotePoll(r)
			return
		}
		pos := time.Duration(st.Position) * time.Millisecond
		end := r.duration
		if end <= 0 {
			end = p.track.Length()
		}
		if r.near || end > 0 && pos >= end-remoteEndZone {
			if p.remoteObserved == r.src {
				p.remoteCleared(r)
				return
			}
			p.remoteEnded(r)
			return
		}
		// Paused there, by the listener at the other end.
		r.pos, r.at, r.running = pos, p.now(), false
		p.playing = false
		if p.track != nil {
			p.syncRemoteQueue(*p.track, st)
		}
		p.syncRemoteAudio()
		p.sync()
		p.post(func() {})
	default:
		p.remoteGoes(r, st, settling)
		p.remotePoll(r)
	}
}

// remotePositionStopped is where the track is as the clock stops.
func (p *Player) remotePositionStopped(r *remote) time.Duration {
	r.running = true
	defer func() { r.running = false }()
	return p.remotePosition()
}

// remoteGoes takes the position of the track playing, as it's meant to.
func (p *Player) remoteGoes(r *remote, st *music.RemoteState, settling bool) {
	r.seen = true
	if settling {
		return
	}
	before := p.remotePosition()
	pos := time.Duration(st.Position) * time.Millisecond
	duration := time.Duration(st.Duration) * time.Millisecond
	shown := duration > 0 && duration != r.duration
	if duration > 0 {
		r.duration = duration
	}
	r.pos, r.at, r.running = pos, p.now(), true
	end := r.duration
	if end <= 0 {
		end = p.track.Length()
	}
	r.near = end > 0 && pos >= end-remoteEndZone
	if d := pos - before; d > remoteDrift || d < -remoteDrift {
		shown = true
	}
	if p.track != nil && p.syncRemoteQueue(*p.track, st) {
		shown = true
	}
	p.syncRemoteAudio()
	if shown {
		p.sync()
		p.post(func() {})
	}
}

// remoteEnded goes on from the track the source finished, by the queue's order
// and the listener's repeat.
func (p *Player) remoteEnded(r *remote) {
	switch {
	case p.repeat == RepeatOne:
		p.load(p.at)
	case p.at+1 < len(p.order):
		p.load(p.at + 1)
	case p.feed != nil:
		p.stopForFeed()
		p.awaitFeed()
	case p.repeat == RepeatAll:
		p.load(0)
	default:
		p.playing, r.running = false, false
		r.pos, r.at, r.near = 0, p.now(), false
		p.sync()
	}
	p.post(func() {})
}

// remoteMoved follows the source to the track it went on to, by itself or told
// to at the other end. Repeating one, it goes back. One the queue doesn't have
// can still be followed when the source supplies its Track metadata; otherwise
// it stops following.
func (p *Player) remoteMoved(r *remote, st *music.RemoteState) {
	defer p.post(func() {})
	if p.repeat == RepeatOne {
		p.load(p.at)
		return
	}
	for k, i := range p.order {
		if p.queue[i].ID == st.TrackID && p.queue[i].Source == p.track.Source {
			p.follow(r, k, st)
			return
		}
	}
	if st.Track != nil {
		t := *st.Track
		if t.ID == "" {
			t.ID = st.TrackID
		}
		if t.Source == "" && p.track != nil {
			t.Source = p.track.Source
		}
		p.followTrack(r, t, st)
		return
	}
	r.pos, r.at = p.remotePositionStopped(r), p.now()
	p.playing = false
	p.err = i18n.T("Playing something else elsewhere")
	p.sync()
}

// follow makes order[at] the current track, which the source already plays.
func (p *Player) follow(r *remote, at int, st *music.RemoteState) {
	p.at = at
	p.followTrack(r, p.queue[p.order[at]], st)
}

// followTrack switches the player to a track the remote source is already playing.
func (p *Player) followTrack(r *remote, t music.Track, st *music.RemoteState) {
	p.gen++
	gen := p.gen
	p.track = &t
	p.err = ""
	p.lyrics, p.lyricsLoaded = nil, false
	r.started, r.seen, r.near, r.polls = true, true, false, 0
	r.pos, r.at, r.running = time.Duration(st.Position)*time.Millisecond, p.now(), st.Playing
	r.duration = time.Duration(st.Duration) * time.Millisecond
	p.playing = st.Playing
	p.syncRemoteQueue(t, st)
	p.announce(&t, nil)
	p.refill()
	p.loadCover(gen, &t)
	p.loadLyrics(gen, r.src, t)
	p.recorded = ""
	p.record()
	p.syncRemoteAudio()
	p.remotePoll(r)
	p.sync()
}

// RemoteAudio reports whether local audio mirroring is enabled for remote playback.
func (p *Player) RemoteAudio() bool { return p.remoteAudio }

// SetRemoteAudio turns local audio mirroring on or off for remote playback.
func (p *Player) SetRemoteAudio(on bool) {
	if p.remoteAudio == on {
		return
	}
	p.remoteAudio = on
	if !on {
		if p.remote != nil {
			p.stopAudio()
		}
		return
	}
	p.syncRemoteAudio()
}

// syncRemoteAudio mirrors the current remote track through the local audio
// engine when RemoteAudio is enabled and the source can stream.
func (p *Player) syncRemoteAudio() {
	if !p.remoteAudio || p.remote == nil || p.track == nil {
		if p.remote != nil && (p.out != nil || p.remoteAudioID != "") {
			p.stopAudio()
		}
		return
	}
	// Wait until the remote source has confirmed real playback before mirroring audio.
	if !p.remote.seen || (p.remote.duration == 0 && p.remoteTimelinePosition() <= 0) {
		if p.out != nil {
			p.out.Pause()
		}
		return
	}
	src := p.remote.src
	if src == nil || !src.Can("stream") {
		return
	}

	if p.remoteAudioID != p.track.ID {
		p.stopAudio()
		t := *p.track
		p.remoteAudioID = t.ID
		audioGen := p.remoteAudioGen
		quality := music.Qualities[len(music.Qualities)/2]
		if p.Quality != nil {
			quality = p.Quality()
		}
		go func() {
			info, s, err := p.open(src, t, quality, nil)
			p.post(func() {
				if err != nil || audioGen != p.remoteAudioGen || !p.remoteAudio || p.remote == nil || p.track == nil || p.track.ID != t.ID {
					if s != nil {
						s.Close()
					}
					if audioGen == p.remoteAudioGen && p.remoteAudioID == t.ID {
						p.remoteAudioID = ""
					}
					return
				}
				p.stream, p.info = s, info
				p.gain = normGain(info)
				p.watch = &watched{stream: s, now: p.now, ended: func() { p.post(func() {}) }}
				p.out = audio.NewPlayer(p.watch)
				target := p.remoteTimelinePosition()
				level := 1.0
				if target > 0 {
					level = 0
				}
				p.fade.attach(p.out, level)
				p.applyGain()
				if target < 0 {
					// Prebuffer paused at 0 and start precisely when the lead window ends.
					p.remoteAudioLeadPending = true
					wait := -target
					p.after(wait, func() {
						p.post(func() {
							if audioGen != p.remoteAudioGen || !p.remoteAudio || p.out == nil {
								return
							}
							p.remoteAudioLeadPending = false
							if p.playing {
								p.out.Play()
								p.remoteAudioSyncedAt = p.now()
							}
						})
					})
					return
				}
				if target > 100*time.Millisecond {
					p.out.Seek(target)
					p.remoteAudioSyncedAt = p.now()
				}
				if p.playing {
					p.out.Play()
					p.fade.fade(1, fadeIn, nil)
				}
			})
		}()
		return
	}

	if p.out == nil {
		return
	}
	if !p.playing {
		p.out.Pause()
		return
	}
	target := p.remoteTimelinePosition()
	if target < 0 {
		// Still in start-lead window: stay paused at 0 until scheduled start.
		p.out.Pause()
		return
	}
	if p.remoteAudioLeadPending {
		p.remoteAudioLeadPending = false
	}
	p.out.Play()
	if p.now().Sub(p.remoteAudioSyncedAt) < remoteAudioSettle {
		return
	}
	rawDrift := target - p.out.Position()
	if !p.remoteAudioBaselineSet {
		if rawDrift >= -time.Second && rawDrift <= time.Second {
			p.remoteAudioBaseline = rawDrift
			p.remoteAudioBaselineSet = true
			return
		}
		p.out.Seek(target)
		p.remoteAudioSyncedAt = p.now()
		return
	}
	effDrift := rawDrift - p.remoteAudioBaseline
	if effDrift > remoteAudioDrift || effDrift < -remoteAudioDrift {
		seekTo := target + p.remoteAudioBaseline
		if seekTo < 0 {
			seekTo = 0
		}
		p.out.Seek(seekTo)
		p.remoteAudioBaselineSet = false
		p.remoteAudioSyncedAt = p.now()
	}
}

// PushRemoteState delivers a push-based RemoteState update (for example from a
// plugin WebSocket) immediately without waiting for the next poll tick.
func (p *Player) PushRemoteState(src music.Source, st *music.RemoteState) {
	if src == nil || p.remoteObserved != src {
		return
	}
	p.applyObservedRemote(src, st)
}

// ObserveRemote passively polls a PlaybackRemote source even while paused or
// idle so remote plays, skips, pauses, clears and queue updates stay in sync.
// Pass nil to stop observing.
func (p *Player) ObserveRemote(src music.Source) {
	if src == p.remoteObserved {
		return
	}
	p.remoteObserved = src
	p.remoteWatchGen++
	if src != nil {
		p.scheduleRemoteWatch(src, p.remoteWatchGen, 0)
	}
}

// DetachRemote stops observing and detaches from any remote playback session
// without pausing the remote device itself (used when switching back to local
// streaming playback).
func (p *Player) DetachRemote() {
	p.remoteObserved = nil
	p.remoteWatchGen++
	if p.remote != nil {
		p.gen++
		p.stopAudio()
		p.remote = nil
		p.playing = false
		p.loading = false
		p.err = ""
		p.sync()
		p.post(func() {})
	}
}

// SwitchToRemote stops any active local playback, resets the remote session,
// and immediately fetches the newly selected remote device/room's state.
func (p *Player) SwitchToRemote(src music.Source) {
	p.gen++
	p.stop()
	p.playing = false
	p.loading = false
	p.err = ""
	p.track = nil
	p.queue, p.order, p.at = nil, nil, -1
	p.remoteObserved = src
	p.remoteWatchGen++
	p.sync()
	p.post(func() {})
	if src != nil {
		p.scheduleRemoteWatch(src, p.remoteWatchGen, 0)
	}
}

func (p *Player) scheduleRemoteWatch(src music.Source, gen int, delay time.Duration) {
	if gen != p.remoteWatchGen || p.remoteObserved != src || src == nil {
		return
	}
	p.after(delay, func() {
		st, err := src.RemoteState()
		quiet := p.Quiet
		if quiet == nil {
			quiet = p.post
		}
		quiet(func() {
			if gen != p.remoteWatchGen || p.remoteObserved != src {
				return
			}
			// High-frequency remotePoll already handles updates while playing.
			if p.remote != nil && p.remote.src == src && p.playing {
				p.scheduleRemoteWatch(src, gen, remoteIdlePollEvery)
				return
			}
			if err != nil {
				p.scheduleRemoteWatch(src, gen, remoteIdleErrorEvery)
				return
			}
			p.applyObservedRemote(src, st)
			if gen == p.remoteWatchGen && p.remoteObserved == src {
				p.scheduleRemoteWatch(src, gen, remoteIdlePollEvery)
			}
		})
	})
}

func (p *Player) applyObservedRemote(src music.Source, st *music.RemoteState) {
	// Never interrupt local audio that is actively playing from another source.
	if p.out != nil && p.remote == nil && p.playing {
		return
	}
	srcID := src.Info().ID
	if p.track != nil && p.track.Source != srcID && p.playing {
		return
	}

	if st == nil {
		if p.remote != nil && p.remote.src == src {
			p.remoteCleared(p.remote)
		}
		return
	}

	r := p.remote
	if r == nil || r.src != src {
		if st.Track == nil {
			return
		}
		r = &remote{src: src}
		p.remote = r
	}

	if p.track == nil || (st.TrackID != "" && st.TrackID != p.track.ID) {
		if st.Track == nil {
			return
		}
		t := *st.Track
		if t.ID == "" {
			t.ID = st.TrackID
		}
		if t.Source == "" {
			t.Source = srcID
		}
		p.followTrack(r, t, st)
		p.post(func() {})
		return
	}

	changed := false
	pos := time.Duration(st.Position) * time.Millisecond
	dur := time.Duration(st.Duration) * time.Millisecond
	if dur > 0 && dur != r.duration {
		r.duration = dur
		changed = true
	}
	if st.Playing != p.playing {
		p.playing = st.Playing
		r.started, r.seen = true, true
		r.pos, r.at, r.running = pos, p.now(), st.Playing
		p.err = ""
		changed = true
		if st.Playing {
			p.remotePoll(r)
		}
	} else if d := pos - r.pos; d > remoteDrift || d < -remoteDrift {
		r.pos, r.at = pos, p.now()
		changed = true
	}
	if p.track != nil && p.syncRemoteQueue(*p.track, st) {
		changed = true
	}
	p.syncRemoteAudio()
	if changed {
		p.sync()
		p.post(func() {})
	}
}

func (p *Player) remoteCleared(r *remote) {
	changed := p.playing || r.running || len(p.queue) > 0 || p.err != "" || p.out != nil
	p.stopAudio()
	p.playing, r.running = false, false
	r.pos, r.at, r.near = 0, p.now(), false
	p.err = ""
	if len(p.queue) > 0 {
		p.queue, p.order, p.at = nil, nil, -1
	}
	if changed {
		p.sync()
		p.post(func() {})
	}
}

// syncRemoteQueue mirrors the remote source's authoritative queue ([current, ...upNext])
// into Player.queue when st.Queue is provided (non-nil). Returns true if the queue changed.
func (p *Player) syncRemoteQueue(cur music.Track, st *music.RemoteState) bool {
	if st == nil || st.Queue == nil {
		return false
	}
	desired := make([]music.Track, 0, 1+len(st.Queue))
	desired = append(desired, cur)
	for _, t := range st.Queue {
		if t.Source == "" {
			t.Source = cur.Source
		}
		desired = append(desired, t)
	}
	if p.at == 0 && len(p.queue) == len(desired) && len(p.order) == len(desired) {
		same := true
		for i := range desired {
			if p.order[i] != i || p.queue[i].ID != desired[i].ID || p.queue[i].Source != desired[i].Source {
				same = false
				break
			}
		}
		if same {
			return false
		}
	}
	order := make([]int, len(desired))
	for i := range desired {
		order[i] = i
	}
	p.queue = desired
	p.order = order
	p.at = 0
	return true
}
