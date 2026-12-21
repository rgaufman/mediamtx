package rtsp

import (
	"sync"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"

	"github.com/bluenviron/mediamtx/internal/logger"
)

// sampleClockReportEvery is how often a track that is being retimed says so again, so the
// correction stays visible in the log for as long as it runs, not only at its start.
const sampleClockReportEvery = 10 * time.Minute

var sampleClockNow = time.Now

// sampleClockUnderAdvances is how many packets in a row must under-advance before the track is
// retimed, so a single timestamp glitch does not switch a sound stream over for the session.
const sampleClockUnderAdvances = 3

// sampleClockHoldWindow is how long an AAC track is held to its sample count after an impossible
// timestamp step before deciding whether the sender's stamps or that one step are wrong, and
// sampleClockHoldStep is how far a step may part from its arrival interval and still be possible.
const sampleClockHoldWindow = 2 * time.Second
const sampleClockHoldStep = time.Second

// sampleClockResyncLag is how far the sample-timed AAC output must fall behind arrival, for a whole
// sampleClockResyncWindow, before the clock steps forward over the access units the sender never
// sent. The window is half the hold window: with 2 s windows the replay of the Dahua AAC capture
// reached 0.612 s of lag (the 200 ms threshold, two windows of growth and 0.1 s of burst jitter);
// with 1 s windows the 10 minute replay peaks at 0.582 s.
const sampleClockResyncLag = 200 * time.Millisecond
const sampleClockResyncWindow = sampleClockHoldWindow / 2

// sampleClock times audio whose payload carries its own sample count (G.711, LPCM, G.726, and
// RFC 3640 AAC via its AU-header section) by those samples
// when the sender's RTP timestamps contradict those samples and their arrival rate.
//
// For these codecs a packet's sample count is its payload bit length divided by the negotiated
// bits per sample, and RFC 3550 timestamps advance by that count per packet: more across a silence
// gap or a lost packet, never less. A timestamp step smaller than the previous packet's
// samples (times the sequence step) means the packets overlap in time, which a real sender
// cannot produce. Measured on TetherBox 912d47ac8953c20ed67f, two Uniview cameras
// ("VCP IPC Realtime stream", PCMU/8000) do exactly that: an IPC3618SB-ADF28KM-I0 (firmware
// GIPC-B6203.10.6.230515) stamps every packet 0, and another advances 256 per 512-sample
// packet; both deliver 8000 samples per wall second. MediaMTX then timed the audio at 0x or
// 0.5x real time and the recorder reset the recording every ~5 s.
//
// Parking on 579515f6fb98aad67f59 has the opposite fault: G726-16 and G711 deliver
// 320 samples every 40 ms but stamp them 1024 ticks apart, then jump backwards
// 15360 ticks once per second. Three consecutive over-advances also trigger
// repair when their arrival interval agrees with the payload sample count.
// Real silence gaps and TCP bursts fail that arrival check and remain untouched.
//
// After either fault is confirmed, each packet's timestamp is
// rewritten as the previous one plus the previous packet's samples (times the sequence step,
// so a lost packet keeps its slot) for the rest of the session. A stream whose timestamps
// advance correctly is never touched, and the retiming is logged when it starts and every
// sampleClockReportEvery while it runs.
type sampleClock struct {
	bitsPerSample int
	clockRate     int
	onStart       func(samplesPerPacket uint32, timestampStep uint32)
	onReport      func(retimed uint64)

	initialized bool
	active      bool
	under       int
	prevSeq     uint16
	prevIn      uint32
	prevOut     uint32
	prevSamples uint32
	retimed     uint64
	lastReport  time.Time
	prevArrival time.Time
	over        int
	overStarted time.Time
	overSamples uint64

	// RFC 3640 AAC (MPEG-4 Audio, not LATM): the sample count is the number of access units in
	// the AU-header section times the frame length. aacFrameLength is 0 for the fixed-width codecs.
	aacFrameLength  int
	aacFirstHeader  int
	aacFollowHeader int
	holding         bool
	holdStarted     time.Time
	holdSamples     uint64
	holdSteps       int

	// offset is the sum of the absorbed jumps: every stamp of the sender is lowered by it.
	offset uint32
	// lead is how far the stamps ran ahead of the sample count, less the absorbed jumps. leadMin and
	// leadMinPrev are its low points in this and the previous sampleClockResyncWindow, leadAfter is
	// the low point since the last jump.
	lead, leadMin, leadMinPrev, leadAfter int64
	leadWindow                            time.Time
	// videoStepped says whether a video track of the same source made such a step since that time.
	videoStepped func(since time.Time) bool
	absorbed     uint64
	absorbedLog  time.Time
	onAbsorb     func(jump time.Duration, count uint64)

	// AAC re-sync: lag is the arrival time since the clock was anchored minus the output time since
	// it, summed packet by packet so a session of weeks cannot overflow or wrap.
	lagTracking bool
	lag         time.Duration
	lagMin      time.Duration
	lagWindow   time.Time
	lagSeen     bool
	resyncs     uint64
}

// newSampleClock returns nil for a format whose sample count cannot be read off its payload.
func newSampleClock(forma format.Format) *sampleClock {
	switch forma := forma.(type) {
	case *format.MPEG4Audio:
		// Without an AudioSpecificConfig and AU-header lengths there is nothing to count.
		if forma.Config == nil || forma.SizeLength <= 0 || forma.IndexLength < 0 || forma.IndexDeltaLength < 0 {
			return nil
		}
		frameLength := 1024
		if forma.Config.FrameLengthFlag {
			frameLength = 960
		}
		return &sampleClock{
			clockRate:       forma.ClockRate(),
			aacFrameLength:  frameLength,
			aacFirstHeader:  forma.SizeLength + forma.IndexLength,
			aacFollowHeader: forma.SizeLength + forma.IndexDeltaLength,
		}
	case *format.G711:
		return &sampleClock{bitsPerSample: 8 * forma.ChannelCount, clockRate: forma.ClockRate()}
	case *format.LPCM:
		return &sampleClock{bitsPerSample: forma.BitDepth * forma.ChannelCount, clockRate: forma.ClockRate()}
	case *format.G726:
		switch forma.BitRate {
		case 16, 24, 32, 40:
			return &sampleClock{bitsPerSample: forma.BitRate / 8, clockRate: forma.ClockRate()}
		}
	}
	return nil
}

// samplesOf returns the number of samples a payload carries, or false when it cannot say.
func (c *sampleClock) samplesOf(payload []byte) (uint32, bool) {
	if c.aacFrameLength > 0 {
		return c.aacSamples(payload)
	}
	if c.bitsPerSample <= 0 {
		return 0, false
	}
	// A packed G726 codeword cannot straddle RTP packets. Do not invent a
	// fractional sample when an invalid payload does not align to its codewords.
	if len(payload)*8%c.bitsPerSample != 0 {
		return 0, false
	}
	return uint32(len(payload) * 8 / c.bitsPerSample), true
}

// aacSamples counts the access units named by an RFC 3640 AU-header section (16 bits of
// AU-headers-length in bits, then the headers) and multiplies by the frame length. A section
// whose length does not split into whole headers, or does not fit the payload, has no count.
func (c *sampleClock) aacSamples(payload []byte) (uint32, bool) {
	if len(payload) < 2 {
		return 0, false
	}
	headerBits := int(payload[0])<<8 | int(payload[1])
	if headerBits < c.aacFirstHeader || 2+(headerBits+7)/8 > len(payload) {
		return 0, false
	}
	rest := headerBits - c.aacFirstHeader
	if c.aacFollowHeader <= 0 {
		if rest != 0 {
			return 0, false
		}
		return uint32(c.aacFrameLength), true
	}
	if rest%c.aacFollowHeader != 0 {
		return 0, false
	}
	return uint32(1+rest/c.aacFollowHeader) * uint32(c.aacFrameLength), true
}

func (c *sampleClock) process(pkt *rtp.Packet) {
	samples, ok := c.samplesOf(pkt.Payload)
	if !ok {
		return
	}
	now := sampleClockNow()

	if !c.initialized {
		c.initialized = true
		c.prevArrival = now
		c.remember(pkt, pkt.Timestamp, samples)
		return
	}

	step := pkt.SequenceNumber - c.prevSeq

	// duplicate or reordered packet: place it relative to the newest one, keep the state.
	if step == 0 || step >= 0x8000 {
		if c.active || c.holding || c.offset != 0 {
			back := uint32(c.prevSeq - pkt.SequenceNumber)
			pkt.Timestamp = c.prevOut - back*samples
			c.retimed++
		}
		return
	}

	in := pkt.Timestamp
	justActivated := false

	if !c.active {
		expected := int64(c.prevSamples) * int64(step)
		if samples > 0 && c.prevSamples > 0 && int64(int32(in-c.prevIn)) < expected {
			c.under++
		} else {
			c.under = 0
		}

		// A forward timestamp gap can be legitimate silence suppression. Only
		// count an over-advance when consecutive packets arrive at their actual
		// sample rate. Parking's G726-16 sends 320 samples every 40 ms but stamps
		// them 1024 ticks apart, then jumps backwards once each second.
		if step == 1 && samples > 0 && expected > 0 && int64(int32(in-c.prevIn)) > 2*expected {
			if c.over == 0 {
				c.overStarted = c.prevArrival
				c.overSamples = 0
			}
			c.over++
			c.overSamples += uint64(c.prevSamples)
		} else {
			c.over = 0
		}
		var expectedArrival time.Duration
		if c.clockRate > 0 {
			expectedArrival = time.Duration(c.overSamples) * time.Second / time.Duration(c.clockRate)
		}
		elapsed := now.Sub(c.overStarted)
		overAdvances := c.clockRate > 0 && c.over >= sampleClockUnderAdvances &&
			elapsed >= expectedArrival*65/100 && elapsed <= expectedArrival*135/100
		if c.over >= sampleClockUnderAdvances && !overAdvances {
			c.over = 0
		}

		if c.under >= sampleClockUnderAdvances || overAdvances || c.impossibleSteps(step, now, int64(int32(in-c.prevIn))) {
			c.active = true
			justActivated = true
			c.holding = false
			c.lastReport = sampleClockNow()
			c.onStart(c.prevSamples, in-c.prevIn)
		}
	}

	if c.active || c.holding {
		pkt.Timestamp = c.prevOut + c.prevSamples*uint32(step)
	} else if c.offset != 0 {
		pkt.Timestamp = in - c.offset
		// The held stamps can lead the sender's by a packet's wobble when the hold ends: slow down over
		// a few packets instead of stepping back.
		if slowest := c.prevSamples * uint32(step) / 2; int32(pkt.Timestamp-c.prevOut) < int32(slowest) {
			pkt.Timestamp = c.prevOut + slowest
		}
	}
	if c.aacFrameLength > 0 {
		c.resync(pkt, step, now, justActivated)
	}
	if c.active {
		c.retimed++

		if now := sampleClockNow(); now.Sub(c.lastReport) >= sampleClockReportEvery {
			c.lastReport = now
			c.onReport(c.retimed)
		}
	}

	c.remember(pkt, in, samples)
	c.prevArrival = now
}

// impossibleSteps reports whether an AAC sender keeps stamping steps that cannot be real: more than
// sampleClockHoldStep ahead of the time that passed since the previous packet, or backwards by as
// much. From the first such step the track is held to its sample count, so no reader ever sees the
// jump. After sampleClockHoldWindow, sampleClockUnderAdvances or more of them, with the samples
// arriving at no more than 1/0.65 of the clock rate, mean the stamps are wrong for good. Fewer mean
// one jump, and the hold ends. When a video track of the source stepped too, the sender moved its
// clock and the track follows it. When only this track jumped, the jump is taken off every later
// stamp: a camera behind a Dahua recorder jumps its audio alone by 0x400000 (65 s), 2 to 3 times
// in a busy minute and then not for ten, and following those stamps put the sound of its files 28
// minutes away from their picture.
// A sender slower than its clock is retimed too, because resync steps over what it never sent: the
// second stream of the recorder below makes the same jumps at 48 percent of its clock rate.
//
// Measured on a camera behind a Dahua recorder,
// 21 Dec 2026: two MPEG4-GENERIC/64000 tracks, one 1024-sample access unit per packet at about 59
// packets a second, stamp 1024 on three of every five packets and 1024 + 0x400000 (65 s) on the
// other two (never consecutive, so the consecutive over-advance trigger cannot see it). The recorder
// reset about 1734 times an hour. Holding matters: tx.22 let the jumps of the first 2 s through, and
// the audio of every file then began 47 minutes after its video.
//
// It is blind to wrong steps under sampleClockHoldStep, to a jump of the audio within
// sampleClockHoldWindow of a jump of the video, and to a sender that is also much faster
// than its clock. Fixed-width codecs keep their own two triggers only.
func (c *sampleClock) impossibleSteps(step uint16, now time.Time, advance int64) bool {
	if c.aacFrameLength == 0 || c.clockRate <= 0 {
		return false
	}
	expected := int64(c.prevSamples) * int64(step)
	c.lead += advance - expected
	impossible := impossibleStep(advance, c.clockRate, now.Sub(c.prevArrival))
	if !c.holding {
		if !impossible {
			c.trackLead(now, advance > 2*expected)
			return false
		}
		c.holding = true
		c.holdStarted = c.prevArrival
		c.holdSamples = 0
		c.holdSteps = 0
	}
	c.holdSamples += uint64(c.prevSamples) * uint64(step)
	if impossible {
		c.holdSteps++
		c.leadAfter = c.lead
	}
	c.leadAfter = min(c.leadAfter, c.lead)

	elapsed := now.Sub(c.holdStarted)
	if elapsed < sampleClockHoldWindow {
		return false
	}
	c.holding = false
	expectedArrival := time.Duration(c.holdSamples) * time.Second / time.Duration(c.clockRate)
	if c.holdSteps >= sampleClockUnderAdvances && elapsed >= expectedArrival*65/100 {
		return true
	}
	if c.videoStepped != nil && c.videoStepped(c.holdStarted.Add(-sampleClockHoldWindow)) {
		c.leadMin, c.leadMinPrev = c.leadAfter, c.leadAfter
		return false
	}
	c.absorb(c.leadAfter-min(c.leadMin, c.leadMinPrev), now)
	return false
}

// trackLead keeps the low point of the lead over the last one to two windows. The stamps of a real
// sender wobble around its sample count (the camera below by up to 1152 ticks, in a fixed pattern),
// so a jump measured between two single packets is off by as much, every time the same way; between
// two low points it is exact. A silence gap moves the lead for good, so the low points restart there.
func (c *sampleClock) trackLead(now time.Time, gap bool) {
	switch {
	case gap:
		c.leadMin, c.leadMinPrev, c.leadWindow = c.lead, c.lead, now
	case now.Sub(c.leadWindow) >= sampleClockResyncWindow:
		c.leadMin, c.leadMinPrev, c.leadWindow = c.lead, c.leadMin, now
	default:
		c.leadMin = min(c.leadMin, c.lead)
	}
}

// absorb takes a jump of this track alone off every later stamp.
func (c *sampleClock) absorb(jump int64, now time.Time) {
	c.offset += uint32(jump)
	c.lead -= jump
	c.absorbed++
	if c.onAbsorb != nil && (c.absorbed == 1 || now.Sub(c.absorbedLog) >= sampleClockReportEvery) {
		c.absorbedLog = now
		c.onAbsorb(time.Duration(jump)*time.Second/time.Duration(c.clockRate), c.absorbed)
	}
}

// impossibleStep reports a timestamp step over sampleClockHoldStep ahead of the time that passed, or
// backwards by as much.
func impossibleStep(advance int64, clockRate int, passed time.Duration) bool {
	stamped := time.Duration(advance) * time.Second / time.Duration(clockRate)
	return stamped-passed > sampleClockHoldStep || stamped < -sampleClockHoldStep
}

// resync steps a sample-timed AAC clock forward over the access units its sender never sent. It
// measures the lag of the output clock behind arrival, from the packet before the hold started
// (whose output stamp is the anchor), and takes the smallest lag over each sampleClockResyncWindow of
// arrival. A lag that persists for the whole window is a real gap and the next stamp is moved
// forward by it; a late packet or a TCP burst has a packet in the window with no lag, so it moves
// nothing. The clock never steps backwards.
//
// Measured on the same Dahua recorder, 21 Dec 2026: about
// 59.4 access units a second against the 62.5 its 64000 Hz clock implies, so the sample count fell
// 5 to 8 percent behind real time and the audio-to-video offset moved 46 s in 9.5 minutes.
//
// It is blind to a gap under sampleClockResyncLag, to a sender that sends faster than its clock
// (the output leads and stays there), and to the packets before the verdict: a hold that is
// released as a one-off clock step never steps.
func (c *sampleClock) resync(pkt *rtp.Packet, step uint16, now time.Time, justActivated bool) {
	if c.clockRate <= 0 || (!c.active && !c.holding) {
		c.lagTracking = false
		return
	}
	if !c.lagTracking {
		c.lagTracking, c.lag, c.lagSeen = true, 0, false
	}
	c.lag += now.Sub(c.prevArrival) - samplesDuration(uint64(c.prevSamples)*uint64(step), c.clockRate)
	if !c.lagSeen {
		// The window runs from its first packet: a stall just before it must not count towards it,
		// or that one late packet would be the whole window.
		c.lagMin, c.lagSeen, c.lagWindow = c.lag, true, now
	}
	c.lagMin = min(c.lagMin, c.lag)
	if !c.active || justActivated || now.Sub(c.lagWindow) < sampleClockResyncWindow {
		return
	}
	if c.lagMin > sampleClockResyncLag {
		forward := uint64(c.lagMin) * uint64(c.clockRate) / uint64(time.Second)
		pkt.Timestamp += uint32(forward)
		c.lag -= samplesDuration(forward, c.clockRate)
		c.resyncs++
	}
	c.lagSeen = false
}

func samplesDuration(samples uint64, clockRate int) time.Duration {
	return time.Duration(samples) * time.Second / time.Duration(clockRate)
}

func (c *sampleClock) remember(pkt *rtp.Packet, in uint32, samples uint32) {
	c.prevSeq = pkt.SequenceNumber
	c.prevIn = in
	c.prevOut = pkt.Timestamp
	c.prevSamples = samples
}

// timestampRepairSource is the RTSP client as rtsp.ToStream sees it, with a sampleClock in
// front of every G.711 / LPCM / G.726 / MPEG-4 Audio (AAC) format and a wallClock in front of every audio and video format
// (sample repair disables sender-report correction for that track). Everything downstream
// (recorder, HLS, WebRTC, RTSP readers) receives the repaired timestamps.
type timestampRepairSource struct {
	*gortsplib.Client
	log           logger.Writer
	walls         map[*description.Media][]*wallClock
	videoSteps    videoSteps
	preserveNTP   bool
	absoluteTimes sync.Map // Only populated during absolute-timestamp RTP callbacks.
}

// videoSteps remembers when a video track last stamped a step that cannot be real, by the rule the
// AAC sample clock uses, so audio can tell a jump of its own from a step of the sender's clock.
type videoSteps struct {
	mutex sync.Mutex // UDP callbacks of two tracks can run concurrently.
	last  time.Time
}

func (s *videoSteps) since(t time.Time) bool {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return !s.last.IsZero() && !s.last.Before(t)
}

// watch returns the check to call with every packet of one video track.
func (s *videoSteps) watch(clockRate int) func(*rtp.Packet) {
	var arrival time.Time
	var stamp uint32
	return func(pkt *rtp.Packet) {
		now := sampleClockNow()
		if !arrival.IsZero() && impossibleStep(int64(int32(pkt.Timestamp-stamp)), clockRate, now.Sub(arrival)) {
			s.mutex.Lock()
			s.last = now
			s.mutex.Unlock()
		}
		arrival, stamp = now, pkt.Timestamp
	}
}

type packetAbsoluteTime struct {
	media     *description.Media
	ntp       time.Time
	available bool
}

// PacketNTP returns the incoming packet's original sender mapping. ToStream
// queries it synchronously inside the RTP callback, after the RTP timestamp has
// been repaired. Passing the repaired value into Client.PacketNTP would apply
// the correction to the original sender-report coordinates a second time.
func (s *timestampRepairSource) PacketNTP(media *description.Media, packet *rtp.Packet) (time.Time, bool) {
	if !s.preserveNTP || (media.Type != description.MediaTypeAudio && media.Type != description.MediaTypeVideo) {
		return s.Client.PacketNTP(media, packet)
	}
	if value, ok := s.absoluteTimes.Load(packet); ok {
		saved := value.(packetAbsoluteTime)
		if saved.media == media {
			return saved.ntp, saved.available
		}
	}
	// A packet outside its callback lifetime cannot be mapped safely after repair.
	return time.Time{}, false
}

func (s *timestampRepairSource) OnPacketRTP(medi *description.Media, forma format.Format, cb gortsplib.OnPacketRTPFunc) {
	if medi.Type != description.MediaTypeAudio && medi.Type != description.MediaTypeVideo {
		s.Client.OnPacketRTP(medi, forma, cb)
		return
	}

	codec := forma.Codec()
	rate := forma.ClockRate()

	clock := newSampleClock(forma)
	if clock != nil {
		clock.videoStepped = s.videoSteps.since
		clock.onStart = func(samplesPerPacket uint32, timestampStep uint32) {
			s.log.Log(logger.Warn, "sample clock: %s %d Hz RTP timestamps advance %d per %d-sample packet; "+
				"timing the track by its sample count from now on",
				codec, rate, int32(timestampStep), samplesPerPacket)
		}
		clock.onAbsorb = func(jump time.Duration, count uint64) {
			s.log.Log(logger.Warn, "sample clock: %s %d Hz RTP timestamps jumped by %v while the video did not; "+
				"taking the jump off the track, %d so far", codec, rate, jump, count)
		}
		clock.onReport = func(retimed uint64) {
			s.log.Log(logger.Warn, "sample clock: %s %d Hz still timed by sample count, %d packets retimed",
				codec, rate, retimed)
		}
	}

	wall := newWallClock(rate)
	if s.walls == nil {
		s.walls = make(map[*description.Media][]*wallClock)
	}
	if wall != nil {
		s.walls[medi] = append(s.walls[medi], wall)
		// Registered before PLAY, after every format is installed by ToStream.
		s.Client.OnPacketRTCP(medi, func(packet rtcp.Packet) {
			if report, ok := packet.(*rtcp.SenderReport); ok {
				for _, track := range s.walls[medi] {
					track.senderReport(report)
				}
			}
		})
	}
	if wall != nil {
		wall.onStart = func(ppm float64, drift time.Duration) {
			s.log.Log(logger.Warn, "wall clock: %s %d Hz RTP clock runs %+.0f ppm against sender NTP "+
				"(%v adrift); slewing its timestamps using sender reports", codec, rate, ppm, drift)
		}
		wall.onReport = func(ppm float64, correction time.Duration) {
			s.log.Log(logger.Warn, "wall clock: %s %d Hz still slewed using sender reports, RTP clock %+.0f ppm, correction %v",
				codec, rate, ppm, correction)
		}
		wall.onDistrust = func(disagreement, allowed, after time.Duration) {
			s.log.Log(logger.Warn, "wall clock: %s %d Hz sender NTP disagrees with arrival by %v (allowed %v after %v); "+
				"distrusting sender reports for this session", codec, rate, disagreement, allowed, after)
		}
	}

	var watchVideo func(*rtp.Packet)
	if medi.Type == description.MediaTypeVideo && rate > 0 {
		watchVideo = s.videoSteps.watch(rate)
	}

	if clock == nil && wall == nil {
		s.Client.OnPacketRTP(medi, forma, cb)
		return
	}

	s.Client.OnPacketRTP(medi, forma, func(pkt *rtp.Packet) {
		if s.preserveNTP {
			ntp, available := s.Client.PacketNTP(medi, pkt)
			s.absoluteTimes.Store(pkt, packetAbsoluteTime{medi, ntp, available})
			defer s.absoluteTimes.Delete(pkt)
		}
		if watchVideo != nil {
			watchVideo(pkt)
		}
		if clock != nil {
			clock.process(pkt)
		}
		if wall != nil {
			if clock != nil && clock.active {
				wall.disable()
			}
			wall.process(pkt)
		}
		cb(pkt)
	})
}
