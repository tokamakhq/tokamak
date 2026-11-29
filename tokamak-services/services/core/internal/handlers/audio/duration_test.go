package audio

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// The seconds a provider decoding each fixture would bill. A bound below them
// would settle over the admitted ceiling. The chrome_mediarecorder files are
// synthetic tone mixes (no speech) muxed to reproduce a browser MediaRecorder
// capture's header quirks.
var billedSeconds = map[string]int64{
	"chrome_mediarecorder.mp4":  12,  // fragmented MP4; its headers state 0.02 s
	"chrome_mediarecorder.webm": 12,  // no Duration element: read from the blocks
	"silence120.m4a":            120, // ~1 kbit/s: under any bitrate floor
	"silence120_dtx.ogg":        120, // Opus DTX, ~3 kbit/s
	"speech20.flac":             20,
	"speech20.m4a":              21,
	"speech20_frag.mp4":         21,
	"speech20_live.webm":        20,
	"speech20.webm":             20, // with a Duration element
	"speech20_vbr.mp3":          20,
	"speech20_vorbis.ogg":       20,
}

func TestDurationBoundCoversWhatTheProviderBills(t *testing.T) {
	for name, billed := range billedSeconds {
		raw, err := os.ReadFile(filepath.Join("testdata", name))
		require.NoError(t, err)
		bound := durationBound(raw)
		require.GreaterOrEqual(t, bound, billed, name)
		// Tight, too: within three seconds of the bill.
		require.LessOrEqual(t, bound, billed+3, name)
	}
}

func TestDurationBoundOfATruncatedFileIsNotInvented(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "speech20.m4a"))
	require.NoError(t, err)
	require.Zero(t, durationBound(raw[:64]))
	require.Zero(t, durationBound(nil))
	require.Zero(t, durationBound([]byte("OggS")))
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return raw
}

// A container may state less audio than it carries; the provider bills what
// it decodes. Each forgery below states about one second over a file that
// carries 20 (or 12); the bound must still cover the seconds billed.
func TestDurationBoundIsNotFooledByAHeaderStatingLess(t *testing.T) {
	forge := map[string]func([]byte){
		// MP4: every mvhd/mdhd duration rewritten to one tick, and every
		// stts delta to one tick.
		"speech20.m4a": func(b []byte) {
			if i := bytes.Index(b, []byte("stts")); i >= 0 {
				entries := int(binary.BigEndian.Uint32(b[i+8 : i+12]))
				for e := 0; e < entries; e++ {
					binary.BigEndian.PutUint32(b[i+12+8*e+4:i+12+8*e+8], 1)
				}
			}
			for _, box := range []string{"mvhd", "mdhd"} {
				for i := bytes.Index(b, []byte(box)); i >= 0; {
					body := i + 4
					if b[body] == 1 {
						binary.BigEndian.PutUint64(b[body+24:body+32], 1)
					} else {
						binary.BigEndian.PutUint32(b[body+16:body+20], 1)
					}
					next := bytes.Index(b[i+4:], []byte(box))
					if next < 0 {
						break
					}
					i += 4 + next
				}
			}
		},
		// Fragmented MP4: every fragment's base decode time rewritten to 0 and
		// every run's sample durations to one tick.
		"speech20_frag.mp4": func(b []byte) {
			for i := bytes.Index(b, []byte("tfdt")); i >= 0; {
				if b[i+4] == 1 {
					binary.BigEndian.PutUint64(b[i+8:i+16], 0)
				} else {
					binary.BigEndian.PutUint32(b[i+8:i+12], 0)
				}
				next := bytes.Index(b[i+4:], []byte("tfdt"))
				if next < 0 {
					break
				}
				i += 4 + next
			}
			// Each run's per-sample durations, when it states them.
			for i := bytes.Index(b, []byte("trun")); i >= 0; {
				flags := binary.BigEndian.Uint32(b[i+4:i+8]) & 0xFFFFFF
				count := int(binary.BigEndian.Uint32(b[i+8 : i+12]))
				at := i + 12
				if flags&0x01 != 0 {
					at += 4
				}
				if flags&0x04 != 0 {
					at += 4
				}
				if flags&0x100 != 0 {
					per := 0
					for _, bit := range []uint32{0x100, 0x200, 0x400, 0x800} {
						if flags&bit != 0 {
							per += 4
						}
					}
					for k := 0; k < count; k++ {
						binary.BigEndian.PutUint32(b[at+k*per:at+k*per+4], 1)
					}
				}
				next := bytes.Index(b[i+4:], []byte("trun"))
				if next < 0 {
					break
				}
				i += 4 + next
			}
			for i := bytes.Index(b, []byte("trex")); i >= 0; i = -1 {
				binary.BigEndian.PutUint32(b[i+16:i+20], 1) // default sample duration
			}
			for i := bytes.Index(b, []byte("tfhd")); i >= 0; {
				flags := binary.BigEndian.Uint32(b[i+4:i+8]) & 0xFFFFFF
				at := i + 12
				if flags&0x01 != 0 {
					at += 8
				}
				if flags&0x02 != 0 {
					at += 4
				}
				if flags&0x08 != 0 {
					binary.BigEndian.PutUint32(b[at:at+4], 1)
				}
				next := bytes.Index(b[i+4:], []byte("tfhd"))
				if next < 0 {
					break
				}
				i += 4 + next
			}
		},
		// Ogg: every page's granule position rewritten to one second.
		"silence120_dtx.ogg": func(b []byte) {
			for i := bytes.Index(b, []byte("OggS")); i >= 0; {
				if g := binary.LittleEndian.Uint64(b[i+6 : i+14]); g != 0 && g != ^uint64(0) {
					binary.LittleEndian.PutUint64(b[i+6:i+14], 48000)
				}
				next := bytes.Index(b[i+4:], []byte("OggS"))
				if next < 0 {
					break
				}
				i += 4 + next
			}
		},
		"speech20_vorbis.ogg": func(b []byte) {
			for i := bytes.Index(b, []byte("OggS")); i >= 0; {
				if g := binary.LittleEndian.Uint64(b[i+6 : i+14]); g != 0 && g != ^uint64(0) {
					binary.LittleEndian.PutUint64(b[i+6:i+14], 16000)
				}
				next := bytes.Index(b[i+4:], []byte("OggS"))
				if next < 0 {
					break
				}
				i += 4 + next
			}
		},
		// FLAC: STREAMINFO's total samples rewritten to one second.
		"speech20.flac": func(b []byte) {
			si := b[8:]
			packed := binary.BigEndian.Uint64(si[10:18])
			rate := packed >> 44
			binary.BigEndian.PutUint64(si[10:18], packed&^(1<<36-1)|rate)
		},
	}
	for name, f := range forge {
		raw := append([]byte(nil), fixture(t, name)...)
		f(raw)
		require.GreaterOrEqual(t, durationBound(raw), billedSeconds[name], name)
	}

	// WebM: Segment/Info/Duration (ffmpeg writes an 8-byte float, in
	// milliseconds at the default timecode scale) rewritten to 1 s.
	raw := append([]byte(nil), fixture(t, "speech20.webm")...)
	i := bytes.Index(raw, []byte{0x44, 0x89, 0x88})
	require.Positive(t, i)
	binary.BigEndian.PutUint64(raw[i+3:i+11], math.Float64bits(1000))
	d, ok := webmDuration(raw)
	require.True(t, ok)
	require.Greater(t, d, 19.0, "the blocks, not the forged Duration")
	require.GreaterOrEqual(t, durationBound(raw), billedSeconds["speech20.webm"])
}

// ebml encodes one element with a 1-byte-class size (or 8 bytes when large).
func ebml(id []byte, body []byte) []byte {
	out := append([]byte(nil), id...)
	if len(body) < 127 {
		out = append(out, 0x80|byte(len(body)))
	} else {
		size := make([]byte, 8)
		binary.BigEndian.PutUint64(size, uint64(len(body)))
		size[0] = 0x01
		out = append(out, size...)
	}
	return append(out, body...)
}

// lacedWebM is a WebM whose one block, at timecode 0, laces frames Opus
// frames of 20 ms each with lacing (1 Xiph, 2 fixed, 3 EBML).
func lacedWebM(frames int, lacing byte) []byte {
	frame := []byte{19 << 3, 0, 0, 0} // CELT, 20 ms, one frame per packet
	block := []byte{0x81, 0, 0, 0x80 | lacing<<1, byte(frames - 1)}
	switch lacing {
	case 1:
		for f := 0; f < frames-1; f++ {
			block = append(block, byte(len(frame)))
		}
	case 3:
		block = append(block, 0x80|byte(len(frame)))
		for f := 1; f < frames-1; f++ {
			block = append(block, 0xBF) // a difference of 0
		}
	}
	for f := 0; f < frames; f++ {
		block = append(block, frame...)
	}
	track := ebml([]byte{0xAE}, append(ebml([]byte{0xD7}, []byte{1}), ebml([]byte{0x86}, []byte("A_OPUS"))...))
	tracks := ebml([]byte{0x16, 0x54, 0xAE, 0x6B}, track)
	cluster := ebml([]byte{0x1F, 0x43, 0xB6, 0x75}, append(ebml([]byte{0xE7}, []byte{0}), ebml([]byte{0xA3}, block)...))
	header := ebml([]byte{0x1A, 0x45, 0xDF, 0xA3}, ebml([]byte{0x42, 0x82}, []byte("webm")))
	return append(header, ebml([]byte{0x18, 0x53, 0x80, 0x67}, append(tracks, cluster...))...)
}

// Frames laced into one block carry audio past the block's timecode; each
// lacing scheme is read, so five seconds packed into a block at 0 s bound
// five seconds, not one.
func TestWebMDurationReadsLacedFrames(t *testing.T) {
	for _, lacing := range []byte{1, 2, 3} {
		d, ok := webmDuration(lacedWebM(250, lacing))
		require.True(t, ok, "lacing %d", lacing)
		require.InDelta(t, 5.0, d, 0.001, "lacing %d", lacing)
	}
}

// Blocks can share a timecode and the decoder plays them all: ten blocks at
// 0 s, each carrying 1 s of Opus, bound ten seconds, not one.
func TestWebMDurationAddsUpBlocksThatShareATimecode(t *testing.T) {
	one := lacedWebM(50, 1) // one block: 50 x 20 ms at timecode 0
	i := bytes.Index(one, []byte{0x1F, 0x43, 0xB6, 0x75})
	require.Positive(t, i)
	// The cluster is the file's last element: append nine more copies of
	// its SimpleBlock inside a fresh cluster each.
	cluster := one[i:]
	raw := append([]byte(nil), one...)
	for k := 0; k < 9; k++ {
		raw = append(raw, cluster...)
	}
	d, ok := webmDuration(raw)
	require.True(t, ok)
	require.InDelta(t, 10.0, d, 0.001)
}

// A fragmented MP4 whose runs state no sample durations, with no default
// either, is still bounded by its sample count.
func TestMP4DurationCountsRunsThatStateNoDurations(t *testing.T) {
	raw := append([]byte(nil), fixture(t, "speech20_frag.mp4")...)
	for i := bytes.Index(raw, []byte("trun")); i >= 0; {
		flags := binary.BigEndian.Uint32(raw[i+4 : i+8])
		binary.BigEndian.PutUint32(raw[i+4:i+8], flags&^0x100)
		next := bytes.Index(raw[i+4:], []byte("trun"))
		if next < 0 {
			break
		}
		i += 4 + next
	}
	if i := bytes.Index(raw, []byte("trex")); i >= 0 {
		binary.BigEndian.PutUint32(raw[i+16:i+20], 0)
	}
	for _, box := range []string{"mvhd", "mdhd"} {
		if i := bytes.Index(raw, []byte(box)); i >= 0 {
			binary.BigEndian.PutUint32(raw[i+20:i+24], 0)
		}
	}
	if i := bytes.Index(raw, []byte("stts")); i >= 0 {
		binary.BigEndian.PutUint32(raw[i+8:i+12], 0) // no entries
	}
	require.GreaterOrEqual(t, durationBound(raw), billedSeconds["speech20_frag.mp4"])
}

// A WAV is trusted only for an uncompressed format whose fields agree: a
// self-consistent header with a huge block, or a compressed format tag, would
// state seconds for hours of audio.
func TestWAVDurationTrustsOnlyAConsistentUncompressedHeader(t *testing.T) {
	pcm := append(wavHeader(16000, 1, 16), make([]byte, 2*16000*5)...) // 5 s
	d, ok := wavDuration(pcm)
	require.True(t, ok)
	require.InDelta(t, 5.0, d, 0.01)

	huge := append([]byte(nil), pcm...)
	binary.LittleEndian.PutUint16(huge[32:34], 65535)       // block
	binary.LittleEndian.PutUint32(huge[28:32], 48000*65535) // byte rate = rate x block
	binary.LittleEndian.PutUint32(huge[24:28], 48000)
	_, ok = wavDuration(huge)
	require.False(t, ok, "a block that is not channels x sample size")

	mp3 := append([]byte(nil), pcm...)
	binary.LittleEndian.PutUint16(mp3[20:22], 0x0055)
	_, ok = wavDuration(mp3)
	require.False(t, ok, "a compressed format tag")

	// A data chunk stating fewer bytes than follow does not shorten it.
	short := append([]byte(nil), pcm...)
	binary.LittleEndian.PutUint32(short[40:44], 32000) // 1 s
	d, ok = wavDuration(short)
	require.True(t, ok)
	require.InDelta(t, 5.0, d, 0.01)
}

// Sizes and offsets in a file are untrusted: a box declaring a 64-bit size
// near 2^64, or a fragment whose data base is near MaxInt64, must not wrap
// an offset into a slice panic.
func TestMP4DurationSurvivesHostileSizesAndOffsets(t *testing.T) {
	box := func(typ string, body []byte) []byte {
		out := make([]byte, 8, 8+len(body))
		binary.BigEndian.PutUint32(out[0:4], uint32(8+len(body)))
		copy(out[4:8], typ)
		return append(out, body...)
	}
	huge := append(box("ftyp", []byte("M4A \x00\x00\x00\x00")), 0, 0, 0, 1, 'f', 'r', 'e', 'e')
	tail := make([]byte, 8)
	binary.BigEndian.PutUint64(tail, ^uint64(0)-7) // 2^64 - 8: off + size wraps
	huge = append(huge, tail...)
	require.NotPanics(t, func() { _, _ = mp4Duration(huge) })

	// A fragment whose tfhd base_data_offset is near MaxInt64.
	tfhd := make([]byte, 16)
	binary.BigEndian.PutUint32(tfhd[0:4], 0x01) // base-data-offset present
	binary.BigEndian.PutUint32(tfhd[4:8], 1)
	binary.BigEndian.PutUint64(tfhd[8:16], uint64(math.MaxInt64-4))
	trun := make([]byte, 20)
	binary.BigEndian.PutUint32(trun[0:4], 0x201) // data offset + sizes
	binary.BigEndian.PutUint32(trun[4:8], 1)
	binary.BigEndian.PutUint32(trun[12:16], 100)
	stsd := make([]byte, 8+36)
	copy(stsd[12:16], "Opus")
	moov := box("moov", box("trak", append(box("tkhd", make([]byte, 24)),
		box("mdia", box("minf", box("stbl", box("stsd", stsd))))...)))
	frag := append(box("ftyp", []byte("iso6\x00\x00\x00\x00")), moov...)
	frag = append(frag, box("moof", box("traf", append(box("tfhd", tfhd), box("trun", trun)...)))...)
	require.NotPanics(t, func() { _, _ = mp4Duration(frag) })
}

// A FLAC frame's own sample rate is what decoders follow: a STREAMINFO
// forged to state a far higher rate does not shrink the bound.
func TestFLACDurationUsesEachFramesSampleRate(t *testing.T) {
	raw := append([]byte(nil), fixture(t, "speech20.flac")...)
	si := raw[8:]
	packed := binary.BigEndian.Uint64(si[10:18])
	packed = packed&^(uint64(1<<20-1)<<44) | uint64(1<<20-1)<<44 // rate 1 048 575 Hz
	binary.BigEndian.PutUint64(si[10:18], packed)
	require.GreaterOrEqual(t, durationBound(raw), billedSeconds["speech20.flac"])
}
