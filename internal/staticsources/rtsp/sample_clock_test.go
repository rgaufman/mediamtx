package rtsp

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"
)

type sampleClockLog struct {
	starts  []uint32
	reports []uint64
}

func newTestSampleClock(t *testing.T, forma format.Format) (*sampleClock, *sampleClockLog) {
	clock := newSampleClock(forma)
	require.NotNil(t, clock)
	log := &sampleClockLog{}
	clock.onStart = func(samples uint32, _ uint32) { log.starts = append(log.starts, samples) }
	clock.onReport = func(retimed uint64) { log.reports = append(log.reports, retimed) }
	return clock, log
}

func feed(clock *sampleClock, seqs []uint16, timestamps []uint32, payload int) []uint32 {
	out := make([]uint32, len(seqs))
	for i := range seqs {
		pkt := &rtp.Packet{
			Header:  rtp.Header{SequenceNumber: seqs[i], Timestamp: timestamps[i]},
			Payload: make([]byte, payload),
		}
		clock.process(pkt)
		out[i] = pkt.Timestamp
	}
	return out
}

// The first 13 audio packets of a Uniview IPC3618SB-ADF28KM-I0 (fw GIPC-B6203.10.6.230515),
// captured raw on TetherBox 912d47ac8953c20ed67f, camera 68eb66ab585cfffc318c6291,
// by `bin/check_recording --rtp-clock-raw`:
// PCMU/8000, 256-byte payloads, sequence numbers advancing, every timestamp 0.
func TestSampleClockRetimesTimestampsThatNeverAdvance(t *testing.T) {
	clock, log := newTestSampleClock(t, &format.G711{PayloadTyp: 0, MULaw: true, SampleRate: 8000, ChannelCount: 1})

	seqs := []uint16{15533, 15534, 15535, 15536, 15537, 15538, 15539, 15540, 15541, 15542, 15543, 15544, 15545}
	out := feed(clock, seqs, make([]uint32, len(seqs)), 256)

	// the first three keep the camera's 0 while the under-advance is counted
	require.Equal(t, []uint32{0, 0, 0}, out[:3])
	for i := 3; i < len(out); i++ {
		require.Equal(t, uint32(256*(i-2)), out[i], "packet %d", i)
	}
	require.Equal(t, []uint32{256}, log.starts)
}

// The other camera on 912d47ac8953c20ed67f (68eb66ab585cfffc318c6282), read the same way over
// 600 s: 512-byte PCMU packets whose timestamps advance 256 each, 8000 samples per wall second.
func TestSampleClockRetimesTimestampsAdvancingAtHalfRate(t *testing.T) {
	clock, log := newTestSampleClock(t, &format.G711{PayloadTyp: 0, MULaw: true, SampleRate: 8000, ChannelCount: 1})

	in := []uint32{1050083840, 1050084096, 1050084352, 1050084608, 1050084864, 1050085120}
	out := feed(clock, []uint16{1, 2, 3, 4, 5, 6}, in, 512)

	require.Equal(t, []uint32{1050083840, 1050084096, 1050084352, 1050084352 + 512, 1050084352 + 1024, 1050084352 + 1536}, out)
	require.Equal(t, []uint32{512}, log.starts)
}

func TestSampleClockIgnoresOneTimestampGlitch(t *testing.T) {
	clock, log := newTestSampleClock(t, &format.G711{PayloadTyp: 0, MULaw: true, SampleRate: 8000, ChannelCount: 1})

	in := []uint32{0, 160, 160, 480, 640, 800}
	out := feed(clock, []uint16{1, 2, 3, 4, 5, 6}, in, 160)

	require.Equal(t, in, out)
	require.Empty(t, log.starts)
}

func TestSampleClockLeavesAdvancingTimestampsAlone(t *testing.T) {
	clock, log := newTestSampleClock(t, &format.G711{PayloadTyp: 127, MULaw: true, SampleRate: 16000, ChannelCount: 1})

	seqs := []uint16{65534, 65535, 0, 1, 3} // wraps, and one packet lost
	in := []uint32{4294966000, 4294966320, 344, 664, 1304}
	out := feed(clock, seqs, in, 320)

	require.Equal(t, in, out)
	require.Empty(t, log.starts)
}

func TestSampleClockKeepsTheSlotOfALostPacket(t *testing.T) {
	clock, _ := newTestSampleClock(t, &format.G711{PayloadTyp: 8, SampleRate: 8000, ChannelCount: 1})

	out := feed(clock, []uint16{10, 11, 12, 13, 14, 16, 15}, []uint32{0, 0, 0, 0, 0, 0, 0}, 160)

	// 16 follows a lost 15 two slots on; 15 then arrives late and is placed one packet before 16.
	require.Equal(t, []uint32{0, 0, 0, 160, 320, 640, 480}, out)
}

func TestSampleClockCountsLPCMByBitDepthAndChannels(t *testing.T) {
	clock, log := newTestSampleClock(t, &format.LPCM{PayloadTyp: 96, BitDepth: 16, SampleRate: 48000, ChannelCount: 2})

	out := feed(clock, []uint16{1, 2, 3, 4, 5}, []uint32{7, 7, 7, 7, 7}, 1920)

	require.Equal(t, []uint32{7, 7, 7, 487, 967}, out)
	require.Equal(t, []uint32{480}, log.starts)
}

func TestSampleClockKeepsReporting(t *testing.T) {
	now := time.Date(2026, 10, 13, 0, 0, 0, 0, time.UTC)
	sampleClockNow = func() time.Time { return now }
	defer func() { sampleClockNow = time.Now }()

	clock, log := newTestSampleClock(t, &format.G711{PayloadTyp: 0, MULaw: true, SampleRate: 8000, ChannelCount: 1})
	feed(clock, []uint16{1, 2, 3, 4, 5}, []uint32{0, 0, 0, 0, 0}, 256)
	require.Empty(t, log.reports)

	now = now.Add(sampleClockReportEvery)
	feed(clock, []uint16{6}, []uint32{0}, 256)
	require.Equal(t, []uint64{3}, log.reports)
}

func TestSampleClockMPEG4AudioNeedsItsAUHeaderLengths(t *testing.T) {
	// A zero value has neither an AudioSpecificConfig nor AU-header lengths.
	require.Nil(t, newSampleClock(&format.MPEG4Audio{}))
	require.Nil(t, newSampleClock(&format.MPEG4Audio{Config: &mpeg4audio.AudioSpecificConfig{Type: 2, SampleRate: 64000, ChannelConfig: 1}}))
	// LATM is a different format and has no AU-header section to count.
	require.Nil(t, newSampleClock(&format.MPEG4AudioLATM{}))
	require.NotNil(t, newSampleClock(jumpingAACFormat()))
}

func jumpingAACFormat() *format.MPEG4Audio {
	return &format.MPEG4Audio{
		PayloadTyp:       97,
		Config:           &mpeg4audio.AudioSpecificConfig{Type: mpeg4audio.ObjectTypeAACLC, SampleRate: 64000, ChannelConfig: 1},
		SizeLength:       13,
		IndexLength:      3,
		IndexDeltaLength: 3,
	}
}

// aacPayload builds an RFC 3640 AAC-hbr payload of the given total length holding one access unit.
func aacPayload(length int) []byte {
	payload := make([]byte, length)
	payload[0], payload[1] = 0x00, 0x10
	size := length - 4
	payload[2], payload[3] = byte(size>>5), byte(size<<3)
	return payload
}

type aacRecord struct {
	seq       uint16
	timestamp uint32
	arrival   time.Time
	length    int
}

// loadJumpingAAC reads the audio records of the Dahua AAC capture, grouped by RTP channel.
func loadJumpingAAC(t *testing.T) map[int][]aacRecord {
	return loadAACTiming(t, "testdata/dahua_aac_jump_timing.csv")
}

func loadAACTiming(t *testing.T, path string) map[int][]aacRecord {
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	byChannel := map[int][]aacRecord{}
	for i, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if i == 0 {
			continue
		}
		f := strings.Split(line, ",")
		require.Len(t, f, 5, line)
		channel, err := strconv.Atoi(f[0])
		require.NoError(t, err)
		seq, err := strconv.ParseUint(f[1], 10, 16)
		require.NoError(t, err)
		ts, err := strconv.ParseUint(f[2], 10, 32)
		require.NoError(t, err)
		arrival, err := strconv.ParseFloat(f[3], 64)
		require.NoError(t, err)
		length, err := strconv.Atoi(f[4])
		require.NoError(t, err)
		byChannel[channel] = append(byChannel[channel], aacRecord{
			seq: uint16(seq), timestamp: uint32(ts), length: length,
			arrival: time.Unix(0, 0).Add(time.Duration(arrival * float64(time.Second))),
		})
	}
	return byChannel
}

type aacRun struct {
	out         []uint32
	activeAt    int // index of the first packet processed while active, -1 if never
	activeAfter time.Duration
	starts      int

	absorbed      []time.Duration // the jumps logged
	absorbedCount uint64
}

func runAAC(t *testing.T, records []aacRecord, stamp func(i int, r aacRecord) uint32) aacRun {
	return runAACBesideVideo(t, records, stamp, false)
}

// runAACBesideVideo also says whether the video of the source stepped with the audio.
func runAACBesideVideo(
	t *testing.T, records []aacRecord, stamp func(i int, r aacRecord) uint32, videoStepped bool,
) aacRun {
	t.Helper()
	clock, log := newTestSampleClock(t, jumpingAACFormat())
	clock.videoStepped = func(time.Time) bool { return videoStepped }
	var absorbed []time.Duration
	clock.onAbsorb = func(jump time.Duration, _ uint64) { absorbed = append(absorbed, jump) }
	var now time.Time
	sampleClockNow = func() time.Time { return now }
	t.Cleanup(func() { sampleClockNow = time.Now })
	run := aacRun{activeAt: -1}
	for i, r := range records {
		now = r.arrival
		pkt := &rtp.Packet{Header: rtp.Header{SequenceNumber: r.seq, Timestamp: stamp(i, r)}, Payload: aacPayload(r.length)}
		clock.process(pkt)
		if clock.active && run.activeAt < 0 {
			run.activeAt = i
			run.activeAfter = r.arrival.Sub(records[0].arrival)
		}
		run.out = append(run.out, pkt.Timestamp)
	}
	run.starts = len(log.starts)
	run.absorbed, run.absorbedCount = absorbed, clock.absorbed
	return run
}

// Captured from a camera behind a Dahua recorder, 21 Dec 2026:
// two MPEG4-GENERIC/64000 tracks whose timestamps step 1024 on three of every five packets and
// 1024 + 0x400000 on the other two, while the packets arrive at real time.
func TestSampleClockRetimesJumpingAACByItsSampleCount(t *testing.T) {
	for channel, records := range loadJumpingAAC(t) {
		t.Run(strconv.Itoa(channel), func(t *testing.T) {
			require.Greater(t, len(records), 3000)
			run := runAAC(t, records, func(_ int, r aacRecord) uint32 { return r.timestamp })

			require.GreaterOrEqual(t, run.activeAt, 0, "never retimed")
			require.Less(t, run.activeAfter, 3*time.Second)
			require.Equal(t, 1, run.starts)
			for i := run.activeAt + 1; i < len(run.out); i++ {
				step := records[i].seq - records[i-1].seq
				// One sequence step is 1024 samples, plus the odd forward re-sync step over the
				// access units the camera never sent; never a jump of a second or more.
				delta := run.out[i] - run.out[i-1]
				require.GreaterOrEqual(t, delta, uint32(step)*1024, "packet %d", i)
				require.Less(t, delta, uint32(64000), "packet %d", i)
			}
			for i := 1; i < len(run.out); i++ {
				require.Less(t, run.out[i]-run.out[i-1], uint32(64000), "packet %d", i)
			}

			// No jump may get out, not even before the verdict: tx.22 let 2 s of them through, and
			// every file's audio began 47 minutes after its video.
			for i := range run.activeAt + 1 {
				require.Equal(t, uint32(records[i].seq-records[0].seq)*1024, run.out[i]-run.out[0], "packet %d", i)
			}

			last := len(records) - 1
			wall := records[last].arrival.Sub(records[run.activeAt].arrival).Seconds()
			clockSeconds := float64(run.out[last]-run.out[run.activeAt]) / 64000
			ratio := clockSeconds / wall
			t.Logf("channel %d: active after %v (packet %d), output clock %.1f s over %.1f s wall, ratio %.3f",
				channel, run.activeAfter, run.activeAt, clockSeconds, wall, ratio)
			require.InDelta(t, 1.0, ratio, 0.1)
		})
	}
}

// The second stream of the same recorder makes the same jumps, but sends 30 access units a second
// where its 64000 Hz clock implies 62.5. A verdict that also asked for the clock's own packet rate
// released the hold every 2 s and let the jumps through (17 recording resets a minute).
func TestSampleClockRetimesAACJumpsOfASlowSender(t *testing.T) {
	for channel, records := range loadAACTiming(t, "testdata/dahua_aac_jump_slow_timing.csv") {
		t.Run(strconv.Itoa(channel), func(t *testing.T) {
			require.Greater(t, len(records), 1700)
			run := runAAC(t, records, func(_ int, r aacRecord) uint32 { return r.timestamp })
			require.GreaterOrEqual(t, run.activeAt, 0, "never retimed")
			require.Equal(t, 1, run.starts)

			var maxLag float64
			for i := 1; i < len(run.out); i++ {
				require.Positive(t, int32(run.out[i]-run.out[i-1]), "packet %d", i)
				lag := records[i].arrival.Sub(records[0].arrival).Seconds() - float64(run.out[i]-run.out[0])/64000
				require.Greater(t, lag, -0.6, "packet %d", i)
				maxLag = max(maxLag, lag)
			}
			t.Logf("channel %d: max lag %.3f s", channel, maxLag)
			// Up to 2 s held, 1 s for the first re-sync window, at half the clock's rate.
			require.Less(t, maxLag, 1.8)
		})
	}
}

// The same packets and arrival times with the timestamps a correct sender would stamp.
func TestSampleClockLeavesCorrectAACAlone(t *testing.T) {
	for channel, records := range loadJumpingAAC(t) {
		t.Run(strconv.Itoa(channel), func(t *testing.T) {
			base := records[0].timestamp
			stamp := func(_ int, r aacRecord) uint32 { return base + uint32(r.seq-records[0].seq)*1024 }
			run := runAAC(t, records, stamp)
			require.Equal(t, -1, run.activeAt)
			for i, r := range records {
				require.Equal(t, stamp(i, r), run.out[i])
			}
		})
	}
}

// A sender that steps the clock of all its tracks once, forwards or backwards, is otherwise right. tx.22 retimed
// a healthy camera on the same recorder for the whole session; a single step in
// the rate window reproduces that.
func TestSampleClockLeavesOneAACClockStepAlone(t *testing.T) {
	records := loadJumpingAAC(t)[2]
	minute := uint32(60 * 64000)
	for name, jump := range map[string]uint32{"forwards": minute, "backwards": -minute} {
		t.Run(name, func(t *testing.T) {
			stamp := func(i int, r aacRecord) uint32 {
				ts := records[0].timestamp + uint32(r.seq-records[0].seq)*1024
				if i >= 200 {
					ts += jump
				}
				return ts
			}
			run := runAACBesideVideo(t, records, stamp, true)
			require.Equal(t, -1, run.activeAt)
			// The step reaches readers once, at most the hold window later, and nothing else changes.
			released := records[200].arrival.Add(sampleClockHoldWindow + 100*time.Millisecond)
			for i, r := range records {
				if i < 200 || r.arrival.After(released) {
					require.Equal(t, stamp(i, r), run.out[i], "packet %d", i)
				}
			}
		})
	}
}

// A jump the video did not make is a fault of the audio stamps alone. Following it put the sound of
// a camera's files 28 minutes away from their picture (21 Dec 2026).
func TestSampleClockAbsorbsAnAACJumpTheVideoDidNotMake(t *testing.T) {
	records := loadJumpingAAC(t)[2]
	minute := uint32(60 * 64000)
	for name, jump := range map[string]uint32{"forwards": minute, "backwards": -minute} {
		t.Run(name, func(t *testing.T) {
			steady := func(r aacRecord) uint32 { return records[0].timestamp + uint32(r.seq-records[0].seq)*1024 }
			// Two jumps, 13 s apart: the second adds to the first.
			run := runAAC(t, records, func(i int, r aacRecord) uint32 {
				ts := steady(r)
				if i >= 200 {
					ts += jump
				}
				if i >= 1000 {
					ts += jump
				}
				return ts
			})
			require.Equal(t, -1, run.activeAt)
			for i, r := range records {
				require.Equal(t, steady(r), run.out[i], "packet %d", i)
			}
			// The first jump is logged; the second waits for the next report.
			require.Equal(t, []time.Duration{time.Duration(int32(jump)) * time.Second / 64000}, run.absorbed)
			require.Equal(t, uint64(2), run.absorbedCount)
		})
	}
}

func TestSampleClockMeasuresAnAACJumpNextToOtherFaults(t *testing.T) {
	const jump = 0x400000
	// Every case: a clean 16 ms stream with a jump at packet 300; change edits it before that.
	for name, change := range map[string]func(i int, r *aacRecord) (keep bool){
		"after a silence of ten seconds": func(i int, r *aacRecord) bool {
			if i >= 280 {
				r.timestamp += 10 * 64000
				r.arrival = r.arrival.Add(10 * time.Second)
			}
			return true
		},
		"with the packets around it lost": func(i int, _ *aacRecord) bool { return i < 295 || i > 305 },
		"with a network stall over it": func(i int, r *aacRecord) bool {
			if i >= 290 && i < 340 {
				r.arrival = r.arrival.Add(time.Duration(340-i) * 16 * time.Millisecond)
			}
			return true
		},
	} {
		t.Run(name, func(t *testing.T) {
			var records []aacRecord
			var clean []uint32
			for i := range 1000 {
				r := aacRecord{
					seq: uint16(65000 + i), timestamp: uint32(4294000000 + i*1024),
					arrival: time.Unix(1000, 0).Add(time.Duration(i) * 16 * time.Millisecond), length: 200,
				}
				if !change(i, &r) {
					continue
				}
				clean = append(clean, r.timestamp)
				if i >= 300 {
					r.timestamp += jump
				}
				records = append(records, r)
			}
			run := runAAC(t, records, func(_ int, r aacRecord) uint32 { return r.timestamp })
			require.Equal(t, -1, run.activeAt)
			require.Equal(t, uint64(1), run.absorbedCount)
			require.Equal(t, clean, run.out)
		})
	}
}

// The sender's own clock change still reaches readers whole after a jump was taken off.
func TestSampleClockFollowsAClockStepAfterAnAbsorbedJump(t *testing.T) {
	clock, _ := newTestSampleClock(t, jumpingAACFormat())
	now := time.Unix(1000, 0)
	sampleClockNow = func() time.Time { return now }
	t.Cleanup(func() { sampleClockNow = time.Now })
	stepped := false
	clock.videoStepped = func(time.Time) bool { return stepped }
	var out uint32
	for i := range 1200 {
		ts := uint32(i * 1024)
		if i >= 200 {
			ts += 0x400000
		}
		if i >= 700 {
			stepped = true
			ts += 3600 * 64000
		}
		pkt := &rtp.Packet{Header: rtp.Header{SequenceNumber: uint16(i), Timestamp: ts}, Payload: aacPayload(200)}
		clock.process(pkt)
		out = pkt.Timestamp
		if i == 699 {
			require.Equal(t, uint32(i*1024), out)
		}
		now = now.Add(16 * time.Millisecond)
	}
	require.Equal(t, uint32(1199*1024+3600*64000), out)
}

// Three minutes of one camera behind a Dahua recorder whose audio alone jumps by 0x400000.
func TestSampleClockKeepsRarelyJumpingAACNextToArrival(t *testing.T) {
	for channel, records := range loadAACTiming(t, "testdata/dahua_aac_rare_jump_timing.csv") {
		t.Run(strconv.Itoa(channel), func(t *testing.T) {
			run := runAAC(t, records, func(_ int, r aacRecord) uint32 { return r.timestamp })
			jumps, previous := uint32(0), -1000
			for i := 1; i < len(records); i++ {
				if records[i].timestamp-records[i-1].timestamp > 64000 {
					jumps++
					previous = i
				}
				require.InDelta(t, 1024, int32(run.out[i]-run.out[i-1]), 768, "packet %d", i)
				// Out of the hold the track is the sender's own, less the jumps: nothing is left to add up.
				if i > previous+200 {
					require.Equal(t, records[i].timestamp-jumps*0x400000, run.out[i], "packet %d", i)
				}
			}
			require.Equal(t, uint32(2), jumps)
			require.Equal(t, uint64(2), run.absorbedCount)
			require.Equal(t, -1, run.activeAt)
		})
	}
}

func TestVideoStepsRemembersOnlyImpossibleSteps(t *testing.T) {
	now := time.Unix(1000, 0)
	sampleClockNow = func() time.Time { return now }
	t.Cleanup(func() { sampleClockNow = time.Now })
	var steps videoSteps
	watch := steps.watch(90000)
	frame := func(passed time.Duration, stamp uint32) bool {
		now = now.Add(passed)
		watch(&rtp.Packet{Header: rtp.Header{Timestamp: stamp}})
		return steps.since(now)
	}
	require.False(t, frame(0, 1000))
	require.False(t, frame(40*time.Millisecond, 4600), "a frame interval")
	require.False(t, frame(10*time.Second, 4600+900000), "a pause the stamps account for")
	require.False(t, frame(0, 4600+900000+3600), "a late burst")
	require.True(t, frame(40*time.Millisecond, 4600+900000+3600+90000*60), "a jump of a minute")
	require.True(t, frame(40*time.Millisecond, 4600), "a jump backwards")
	require.False(t, steps.since(now.Add(time.Millisecond)))
}

// Real silence suppression: the sender stops for ten seconds and the RTP clock jumps forward by
// the whole gap, while few packets arrive. Fewer samples than the clock rate is not a fault.
func TestSampleClockLeavesAACSilenceGapAlone(t *testing.T) {
	records := loadJumpingAAC(t)[2]
	var gapped []aacRecord
	var ts uint32 = 1000
	at := records[0].arrival
	for i := range 400 {
		seq := records[0].seq + uint16(i)
		if i == 200 {
			ts += 10 * 64000
			at = at.Add(10 * time.Second)
		}
		gapped = append(gapped, aacRecord{seq: seq, timestamp: ts, arrival: at, length: 200})
		ts += 1024
		at = at.Add(16 * time.Millisecond)
	}
	// 1024 samples per 16 ms is 64000 samples per second: a clean stream around the gap.
	run := runAAC(t, gapped, func(_ int, r aacRecord) uint32 { return r.timestamp })
	require.Equal(t, -1, run.activeAt)

	// A sparse stream (one packet every 200 ms, 5120 samples per second, 8 percent of the clock rate).
	var sparse []aacRecord
	ts, at = 0, records[0].arrival
	for i := range 100 {
		sparse = append(sparse, aacRecord{seq: uint16(i), timestamp: ts, arrival: at, length: 200})
		ts += 1024 * 12 // sender stamps the silence it skipped
		at = at.Add(200 * time.Millisecond)
	}
	run = runAAC(t, sparse, func(_ int, r aacRecord) uint32 { return r.timestamp })
	require.Equal(t, -1, run.activeAt)
}

func TestSampleClockCountsAACAccessUnits(t *testing.T) {
	forma := jumpingAACFormat()
	forma.Config.FrameLengthFlag = true
	clock := newSampleClock(forma)
	require.NotNil(t, clock)

	samples := func(payload []byte) (uint32, bool) { return clock.samplesOf(payload) }

	// two access units: first header 16 bits, second 16 bits.
	two := []byte{0x00, 0x20, 0x00, 0x28, 0x00, 0x30, 1, 2, 3, 4, 5, 6}
	n, ok := samples(two)
	require.True(t, ok)
	require.Equal(t, uint32(2*960), n)

	forma.Config.FrameLengthFlag = false
	clock = newSampleClock(forma)
	n, ok = clock.samplesOf(two)
	require.True(t, ok)
	require.Equal(t, uint32(2*1024), n)

	for name, payload := range map[string][]byte{
		"empty":           {},
		"one byte":        {0x00},
		"zero headers":    {0x00, 0x00, 1, 2},
		"partial header":  {0x00, 0x11, 0x00, 0x00},
		"header past end": {0x00, 0x20, 0x00, 0x28},
	} {
		_, ok := clock.samplesOf(payload)
		require.False(t, ok, name)
	}
}

// Raw Parking camera RTP, 2026-10-19, captured before MediaMTX/FFmpeg. The
// G711 trial reproduced the identical timestamps with 320-byte payloads.
func TestSampleClockRepairsCapturedParkingSawtooth(t *testing.T) {
	data, err := os.ReadFile("testdata/parking-g726-sawtooth.json")
	require.NoError(t, err)
	var capture struct {
		Records []struct {
			Channel   int     `json:"channel"`
			Arrival   float64 `json:"arrival"`
			Sequence  uint16  `json:"seq"`
			Timestamp uint32  `json:"timestamp"`
			Payload   int     `json:"payload"`
		} `json:"records"`
	}
	require.NoError(t, json.Unmarshal(data, &capture))
	for _, codec := range []string{"G726", "G711"} {
		t.Run(codec, func(t *testing.T) {
			var forma format.Format = &format.G726{PayloadTyp: 102, BitRate: 16}
			if codec == "G711" {
				forma = &format.G711{PayloadTyp: 0, SampleRate: 8000, ChannelCount: 1}
			}
			clock, log := newTestSampleClock(t, forma)
			var now time.Time
			sampleClockNow = func() time.Time { return now }
			defer func() { sampleClockNow = time.Now }()
			var previous, first uint32
			var firstArrival float64
			var maxLead float64
			packets := 0
			for _, record := range capture.Records {
				if record.Channel != 2 {
					continue
				}
				if packets == 0 {
					first, firstArrival = record.Timestamp, record.Arrival
				}
				now = time.Unix(0, int64((record.Arrival-firstArrival)*float64(time.Second)))
				payload := record.Payload
				if codec == "G711" {
					payload *= 4
				}
				pkt := &rtp.Packet{Header: rtp.Header{SequenceNumber: record.Sequence, Timestamp: record.Timestamp}, Payload: make([]byte, payload)}
				clock.process(pkt)
				if clock.active {
					require.Equal(t, uint32(320), pkt.Timestamp-previous)
				}
				if packets > 3 {
					lead := float64(pkt.Timestamp-first)/8000 - (record.Arrival - firstArrival)
					if lead > maxLead {
						maxLead = lead
					}
					// Arrival time includes TCP burst jitter. Bound the offset
					// introduced by repair against the actual sample timeline.
					sampleLead := float64(pkt.Timestamp-first)/8000 - float64(packets*320)/8000
					require.Less(t, sampleLead, 0.2)
					require.GreaterOrEqual(t, sampleLead, 0.0)
				}
				previous = pkt.Timestamp
				packets++
			}
			require.Equal(t, []uint32{320}, log.starts)
			require.Greater(t, packets, 150)
			t.Logf("retimed %d packets; maximum arrival-relative media lead %.3f seconds", clock.retimed, maxLead)
		})
	}
}

func TestSampleClockDoesNotRetimestampGapsOrTCPBursts(t *testing.T) {
	for _, arrivalStep := range []time.Duration{0, 128 * time.Millisecond} {
		t.Run(arrivalStep.String(), func(t *testing.T) {
			clock, log := newTestSampleClock(t, &format.G726{BitRate: 16})
			now := time.Unix(0, 0)
			sampleClockNow = func() time.Time { return now }
			defer func() { sampleClockNow = time.Now }()
			for i := range 10 {
				out := feed(clock, []uint16{uint16(i)}, []uint32{uint32(i * 1024)}, 80)
				require.Equal(t, uint32(i*1024), out[0])
				now = now.Add(arrivalStep)
			}
			require.Empty(t, log.starts)
		})
	}
}

func TestSampleClockCountsNegotiatedG726Codewords(t *testing.T) {
	for _, bitrate := range []int{16, 24, 32, 40} {
		clock, log := newTestSampleClock(t, &format.G726{BitRate: bitrate})
		out := feed(clock, []uint16{1, 2, 3, 4, 5}, []uint32{0, 0, 0, 0, 0}, bitrate*5)
		require.Equal(t, uint32(320), out[3])
		require.Equal(t, []uint32{320}, log.starts)
	}
	require.Nil(t, newSampleClock(&format.G726{BitRate: 0}))
}

func TestSampleClockDoesNotJoinABurstToALaterPause(t *testing.T) {
	clock, log := newTestSampleClock(t, &format.G726{BitRate: 16})
	now := time.Unix(0, 0)
	sampleClockNow = func() time.Time { return now }
	defer func() { sampleClockNow = time.Now }()
	for i := range 4 {
		feed(clock, []uint16{uint16(i)}, []uint32{uint32(i * 1024)}, 80)
	}
	now = now.Add(120 * time.Millisecond)
	feed(clock, []uint16{4}, []uint32{4096}, 80)
	require.Empty(t, log.starts)
}

func TestSampleClockIgnoresMalformedPackedG726Payload(t *testing.T) {
	clock, log := newTestSampleClock(t, &format.G726{BitRate: 24})
	// 80 bytes is not a whole number of 3-bit codewords; 120 bytes is.
	out := feed(clock, []uint16{1, 2, 3, 4, 5}, []uint32{0, 0, 0, 0, 0}, 80)
	require.Equal(t, []uint32{0, 0, 0, 0, 0}, out)
	require.False(t, clock.initialized)
	require.Empty(t, log.starts)
}

// repeatJumpingAAC plays a capture back to back, continuing the sequence numbers, the arrival
// times and the camera's own stamp pattern across every repeat.
func repeatJumpingAAC(records []aacRecord, repeats int) []aacRecord {
	n := len(records)
	gap := records[n-1].arrival.Sub(records[0].arrival) / time.Duration(n-1)
	span := records[n-1].arrival.Sub(records[0].arrival) + gap
	seqSpan := records[n-1].seq - records[0].seq + 1
	// The stamp step into the first packet of a repeat is the one the pattern has into packet 5.
	seam := records[5].timestamp - records[4].timestamp
	var out []aacRecord
	stamp := records[0].timestamp
	for r := range repeats {
		for i, rec := range records {
			if r > 0 || i > 0 {
				if i == 0 {
					stamp += seam
				} else {
					stamp += rec.timestamp - records[i-1].timestamp
				}
			}
			rec.seq += uint16(r) * seqSpan
			rec.arrival = rec.arrival.Add(time.Duration(r) * span)
			rec.timestamp = stamp
			out = append(out, rec)
		}
	}
	return out
}

// The camera delivers about 59.4 access units a second against the 62.5 its clock implies, so
// the sample count alone falls 5 to 8 percent behind real time without bound (production: the
// audio began 46 s from the video after 9.5 minutes). The missing frames are real gaps: the clock
// must step forward over them and stay within 0.6 s of arrival, in both directions.
func TestSampleClockKeepsJumpingAACWithinAHalfSecondOfArrivalForTenMinutes(t *testing.T) {
	for channel, records := range loadJumpingAAC(t) {
		t.Run(strconv.Itoa(channel), func(t *testing.T) {
			replay := repeatJumpingAAC(records, 11)
			run := runAAC(t, replay, func(_ int, r aacRecord) uint32 { return r.timestamp })
			require.GreaterOrEqual(t, run.activeAt, 0, "never retimed")
			require.Equal(t, 1, run.starts)
			require.Greater(t, replay[len(replay)-1].arrival.Sub(replay[0].arrival), 10*time.Minute)

			var maxLag, maxLead float64
			resyncs := 0
			var elapsed int64
			for i := 1; i < len(replay); i++ {
				delta := run.out[i] - run.out[i-1]
				require.Positive(t, int32(delta), "packet %d", i)
				elapsed += int64(int32(delta))
				if i > run.activeAt && delta != uint32(replay[i].seq-replay[i-1].seq)*1024 {
					resyncs++
				}
				lag := replay[i].arrival.Sub(replay[0].arrival).Seconds() - float64(elapsed)/64000
				maxLag, maxLead = max(maxLag, lag), max(maxLead, -lag)
				require.Less(t, lag, 0.6, "packet %d", i)
				require.Less(t, -lag, 0.6, "packet %d", i)
			}
			require.Positive(t, resyncs)
			t.Logf("channel %d: %d packets over %v, max lag %.3f s, max lead %.3f s, %d re-sync steps",
				channel, len(replay), replay[len(replay)-1].arrival.Sub(replay[0].arrival), maxLag, maxLead, resyncs)
		})
	}
}

// The same faulty stamps at exact real time (1024 samples per 16 ms) with one 1.5 s network
// stall and the burst that follows it: the clock is right, so no re-sync step may be made.
func TestSampleClockDoesNotResyncAACAcrossANetworkStall(t *testing.T) {
	stamps := repeatJumpingAAC(loadJumpingAAC(t)[2], 1)[:3000]
	// Every position across two re-sync windows (63 packets each), including the packet right after
	// a window ends, whose late arrival is then the first of its window.
	for stallAt := 300; stallAt < 430; stallAt++ {
		t.Run(strconv.Itoa(stallAt), func(t *testing.T) {
			start := stamps[0].arrival
			stallEnd := start.Add(time.Duration(stallAt)*16*time.Millisecond + 1500*time.Millisecond)
			var records []aacRecord
			for i, r := range stamps {
				r.arrival = start.Add(time.Duration(i) * 16 * time.Millisecond)
				if i >= stallAt && r.arrival.Before(stallEnd) {
					r.arrival = stallEnd
				}
				records = append(records, r)
			}
			run := runAAC(t, records, func(_ int, r aacRecord) uint32 { return r.timestamp })
			require.GreaterOrEqual(t, run.activeAt, 0, "never retimed")
			for i := 1; i < len(records); i++ {
				require.Equal(t, uint32(records[i].seq-records[i-1].seq)*1024, run.out[i]-run.out[i-1], "packet %d", i)
			}
		})
	}
}
