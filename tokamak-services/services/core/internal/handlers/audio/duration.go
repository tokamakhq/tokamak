package audio

import (
	"bytes"
	"encoding/binary"
	"math"
)

// audioDuration reads the duration, in seconds, that a file's container
// states, for each container OpenAI's transcription endpoint accepts (wav,
// flac, mp3/mpeg/mpga, mp4/m4a, ogg, webm). ok is false when the file is
// none of them or its container cannot be read; the caller then has no bound.
//
// No bitrate floor stands in for a duration: a silent stretch under Opus DTX
// or AAC compresses far below any codec's nominal minimum (an hour of AAC
// silence is 0.5 kbit/s), so a size-derived bound under-admits exactly the
// long, quiet recordings a call transcript is made of.
func audioDuration(b []byte) (float64, bool) {
	switch {
	case len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WAVE":
		return wavDuration(b)
	case len(b) >= 4 && string(b[0:4]) == "fLaC":
		return flacDuration(b)
	case len(b) >= 4 && string(b[0:4]) == "OggS":
		return oggDuration(b)
	case len(b) >= 4 && binary.BigEndian.Uint32(b[0:4]) == 0x1A45DFA3:
		return webmDuration(b)
	case len(b) >= 8 && string(b[4:8]) == "ftyp":
		return mp4Duration(b)
	}
	return mp3Duration(b)
}

// wavDuration is the data's bytes over the byte rate, trusted only for an
// uncompressed format (PCM, IEEE float, G.711 A-law or µ-law, or an
// extensible header naming PCM or float) whose fields agree: a block that is
// the channels times the sample size, and a byte rate that is the sample
// rate times the block. A compressed or inconsistent header states nothing a
// decoder is bound by. The data runs to the end of the file whatever its
// chunk states, since a decoder may play it all.
func wavDuration(b []byte) (float64, bool) {
	var byteRate, sampleRate, blockAlign, channels, bits uint64
	var format uint16
	var dataBytes uint64
	for off := 12; off+8 <= len(b); {
		id := string(b[off : off+4])
		size := uint64(binary.LittleEndian.Uint32(b[off+4 : off+8]))
		body := off + 8
		switch id {
		case "fmt ":
			if body+16 > len(b) {
				return 0, false
			}
			format = binary.LittleEndian.Uint16(b[body : body+2])
			channels = uint64(binary.LittleEndian.Uint16(b[body+2 : body+4]))
			sampleRate = uint64(binary.LittleEndian.Uint32(b[body+4 : body+8]))
			byteRate = uint64(binary.LittleEndian.Uint32(b[body+8 : body+12]))
			blockAlign = uint64(binary.LittleEndian.Uint16(b[body+12 : body+14]))
			bits = uint64(binary.LittleEndian.Uint16(b[body+14 : body+16]))
			if format == 0xFFFE {
				format = 0 // extensible: the subformat GUID's first two bytes
				if size >= 26 && body+26 <= len(b) {
					format = binary.LittleEndian.Uint16(b[body+24 : body+26])
				}
			}
		case "data":
			dataBytes = uint64(len(b) - body) //nolint:gosec // G115: len is non-negative
		}
		if id == "data" {
			break
		}
		next := uint64(body) + size + size%2
		if next > uint64(len(b)) {
			break
		}
		off = int(next) //nolint:gosec // G115: next is checked against len(b) above
	}
	switch {
	case format == 1 && (bits == 8 || bits == 16 || bits == 24 || bits == 32):
	case format == 3 && (bits == 32 || bits == 64):
	case (format == 6 || format == 7) && bits == 8:
	default:
		return 0, false
	}
	if channels == 0 || channels > 32 || sampleRate == 0 || blockAlign != channels*bits/8 || byteRate != sampleRate*blockAlign {
		return 0, false
	}
	if dataBytes == 0 {
		dataBytes = uint64(len(b))
	}
	return float64(dataBytes) / float64(byteRate), true
}

// flacDuration is the larger of STREAMINFO's total samples over its rate and
// the frames actually present, each at its own header's sample rate (which
// decoders follow): STREAMINFO can state less audio, or a higher rate, than
// the frames carry, and the provider bills what it decodes.
func flacDuration(b []byte) (float64, bool) {
	// The STREAMINFO block is first: 4-byte block header, then sample rate
	// (20 bits) and total samples (36 bits) at bytes 10..17 of its body.
	if len(b) < 8+18 || b[4]&0x7F != 0 {
		return 0, false
	}
	si := b[8:]
	packed := binary.BigEndian.Uint64(si[10:18])
	rate := packed >> 44
	total := packed & (1<<36 - 1)
	if rate == 0 {
		return 0, false
	}
	// Frames start after the last metadata block.
	off := 4
	for off+4 <= len(b) {
		last := b[off]&0x80 != 0
		off += 4 + (int(b[off+1])<<16 | int(b[off+2])<<8 | int(b[off+3]))
		if last {
			break
		}
	}
	seconds := max(float64(total)/float64(rate), flacFrameSeconds(b, off, rate))
	return seconds, seconds > 0
}

// flacRates are the sample rates a FLAC frame header's 4-bit code names
// (RFC 9639 §9.1.2); 0 defers to STREAMINFO, 12–14 are stored in the header.
var flacRates = [12]float64{0, 88200, 176400, 192000, 8000, 16000, 22050, 24000, 32000, 44100, 48000, 96000}

// flacFrameSeconds sums the durations of the FLAC frames from off — each
// frame's block size over its own sample rate — found by their sync code and
// accepted only when their header CRC-8 holds. A false match inside audio
// data can only add.
func flacFrameSeconds(b []byte, off int, streamRate uint64) float64 {
	var total float64
	for i := off; i+6 <= len(b); i++ {
		if b[i] != 0xFF || b[i+1]&0xFE != 0xF8 {
			continue
		}
		bsCode, srCode := b[i+2]>>4, b[i+2]&0x0F
		if bsCode == 0 || srCode == 15 || b[i+3]&0x01 != 0 {
			continue
		}
		at := i + 4
		// The UTF-8 coded frame or sample number: one byte, or as many as
		// its first byte's leading ones (two to seven).
		ones := 0
		for c := b[at]; c&0x80 != 0 && ones < 8; c <<= 1 {
			ones++
		}
		n := ones
		if ones == 0 {
			n = 1
		}
		if ones == 1 || n > 7 || at+n > len(b) {
			continue
		}
		at += n
		var block uint64
		switch {
		case bsCode == 1:
			block = 192
		case bsCode <= 5:
			block = 576 << (bsCode - 2)
		case bsCode == 6:
			if at+1 > len(b) {
				continue
			}
			block = uint64(b[at]) + 1
			at++
		case bsCode == 7:
			if at+2 > len(b) {
				continue
			}
			block = uint64(binary.BigEndian.Uint16(b[at:at+2])) + 1
			at += 2
		default:
			block = 256 << (bsCode - 8)
		}
		rate := float64(streamRate)
		switch {
		case srCode == 12 && at+1 <= len(b):
			rate = float64(b[at]) * 1000
			at++
		case (srCode == 13 || srCode == 14) && at+2 <= len(b):
			rate = float64(binary.BigEndian.Uint16(b[at : at+2]))
			if srCode == 14 {
				rate *= 10
			}
			at += 2
		case srCode >= 1 && srCode <= 11:
			rate = flacRates[srCode]
		}
		if at >= len(b) || crc8(b[i:at]) != b[at] || rate <= 0 {
			continue
		}
		total += float64(block) / rate
		i = at
	}
	return total
}

// crc8 is FLAC's frame-header CRC (polynomial x^8 + x^2 + x + 1).
func crc8(data []byte) byte {
	var c byte
	for _, d := range data {
		c ^= d
		for k := 0; k < 8; k++ {
			if c&0x80 != 0 {
				c = c<<1 ^ 0x07
			} else {
				c <<= 1
			}
		}
	}
	return c
}

// oggDuration is the larger of the last page's granule position and the
// duration of the packets actually present, at the stream's rate: Opus
// packets state their own duration in their TOC byte; a Vorbis packet lasts
// at most half its long block. A granule can state less audio than the file
// carries, and the provider bills what it decodes. Ogg FLAC, whose packets
// core does not read, is not bounded.
func oggDuration(b []byte) (float64, bool) {
	if len(b) < 27+1 {
		return 0, false
	}
	segments := int(b[26])
	first := 27 + segments
	if first+19 > len(b) {
		return 0, false
	}
	serial := binary.LittleEndian.Uint32(b[14:18])
	packet := b[first:]
	var rate, longBlock uint64
	opus := false
	switch {
	case bytes.HasPrefix(packet, []byte("OpusHead")):
		rate, opus = 48000, true
	case len(packet) >= 29 && bytes.HasPrefix(packet, []byte("\x01vorbis")):
		rate = uint64(binary.LittleEndian.Uint32(packet[12:16]))
		longBlock = 1 << (packet[28] >> 4)
	default:
		return 0, false
	}
	if rate == 0 {
		return 0, false
	}
	var granule uint64
	for i := bytes.LastIndex(b, []byte("OggS")); i >= 0; i = bytes.LastIndex(b[:i], []byte("OggS")) {
		if i+18 <= len(b) && b[i+4] == 0 && binary.LittleEndian.Uint32(b[i+14:i+18]) == serial {
			if g := binary.LittleEndian.Uint64(b[i+6 : i+14]); g != math.MaxUint64 {
				granule = g
				break
			}
		}
	}
	var samples uint64
	headers := 2 // Opus: OpusHead, OpusTags
	if !opus {
		headers = 3 // Vorbis: identification, comment, setup
	}
	index := 0
	oggPackets(b, serial, func(head []byte) {
		if index++; index <= headers {
			return
		}
		if opus {
			samples += opusPacketSamples(head)
		} else {
			samples += longBlock / 2
		}
	})
	if samples > granule {
		granule = samples
	}
	if granule == 0 {
		return 0, false
	}
	return float64(granule) / float64(rate), true
}

// oggPackets walks the pages of the logical stream serial in order and calls
// each with the first bytes (up to two) of every packet that starts there.
func oggPackets(b []byte, serial uint32, each func(head []byte)) {
	continuing := false
	for off := 0; off+27 <= len(b); {
		if string(b[off:off+4]) != "OggS" {
			next := bytes.Index(b[off+1:], []byte("OggS"))
			if next < 0 {
				return
			}
			off += 1 + next
			continue
		}
		nseg := int(b[off+26])
		table := off + 27
		body := table + nseg
		if body > len(b) {
			return
		}
		mine := binary.LittleEndian.Uint32(b[off+14:off+18]) == serial
		pos := body
		for k := 0; k < nseg; k++ {
			lace := int(b[table+k])
			if mine && !continuing && pos < len(b) {
				end := pos + 2
				if end > len(b) {
					end = len(b)
				}
				if lace > 0 {
					each(b[pos:end])
				}
			}
			if mine {
				continuing = lace == 255
			}
			pos += lace
		}
		if pos > len(b) {
			return
		}
		off = pos
	}
}

// opusPacketSamples is an Opus packet's duration at 48 kHz, from its TOC
// byte (RFC 6716 §3.1).
func opusPacketSamples(head []byte) uint64 {
	if len(head) == 0 {
		return 0
	}
	toc := head[0]
	config := toc >> 3
	var frame uint64
	switch {
	case config < 12:
		frame = [4]uint64{480, 960, 1920, 2880}[config%4]
	case config < 16:
		frame = [2]uint64{480, 960}[config%2]
	default:
		frame = [4]uint64{120, 240, 480, 960}[config%4]
	}
	frames := uint64(1)
	switch toc & 3 {
	case 1, 2:
		frames = 2
	case 3:
		if len(head) < 2 {
			return frame * 48 // at most 48 frames, 120 ms in all
		}
		frames = uint64(head[1] & 0x3F)
	}
	return frame * frames
}

// mp4Track is what mp4Duration gathers about one track.
type mp4Track struct {
	scale   uint64  // media timescale (mdhd)
	audio   bool    // its handler is 'soun' (or it names none)
	named   bool    // a handler was read
	frame   float64 // seconds one sample (codec frame) decodes to, at most
	stts    uint64  // the sample table's total duration, in scale
	runs    uint64  // the fragments' run durations added up, in scale
	runEnd  uint64  // the furthest fragment end, in scale
	samples uint64  // samples in the sample table and every fragment run
	opus    bool    // the codec is Opus: a sample states its own duration
	// opusRead counts the samples whose Opus TOC was read; opusSamples is
	// the 48 kHz samples they decode to.
	opusRead    uint64
	opusSamples uint64
	defaultSize uint64 // the traf's tfhd default sample size
}

// mp4Duration is the longest of the movie header's and each track's media
// header's duration and, for each audio track, the longest of what its
// samples add up to: the sample table (stts), the fragment runs (summed, and
// the furthest run end — a fragmented file is what a browser's MediaRecorder
// writes, whose headers state almost nothing) and its sample count times the
// most audio one codec frame decodes to. Timing boxes can state less audio
// than the samples carry; the decoder plays every sample.
func mp4Duration(b []byte) (float64, bool) {
	var best float64
	tracks := map[uint32]*mp4Track{}
	trackOf := func(id uint32) *mp4Track {
		t := tracks[id]
		if t == nil {
			t = &mp4Track{audio: true}
			tracks[id] = t
		}
		return t
	}
	defaults := map[uint32]uint64{}  // track id -> trex default sample duration
	var track uint32                 // the trak or traf being read
	var fragDefault, fragBase uint64 // the traf's tfhd default and tfdt base
	var moofStart, dataBase int      // where the moof starts; its runs' data base
	var walk func(buf []byte, abs, depth int)
	walk = func(buf []byte, abs, depth int) {
		for off := 0; off+8 <= len(buf) && depth < 8; {
			size := uint64(binary.BigEndian.Uint32(buf[off : off+4]))
			typ := string(buf[off+4 : off+8])
			header := uint64(8)
			switch size {
			case 1:
				if off+16 > len(buf) {
					return
				}
				size = binary.BigEndian.Uint64(buf[off+8 : off+16])
				header = 16
			case 0:
				size = uint64(len(buf) - off)
			}
			// size is untrusted: compare it with what is left, never add it
			// to an offset (a 64-bit size near 2^64 would wrap).
			if size < header || size > uint64(len(buf)-off) {
				return
			}
			body := buf[off+int(header) : off+int(size)] //nolint:gosec // G115: size is checked against the remaining buffer above
			bodyAbs := abs + off + int(header)
			switch typ {
			case "moof":
				moofStart = abs + off
				walk(body, bodyAbs, depth+1)
			case "moov", "trak", "mdia", "minf", "stbl", "mvex":
				walk(body, bodyAbs, depth+1)
			case "traf":
				track, fragDefault, fragBase, dataBase = 0, 0, 0, moofStart
				walk(body, bodyAbs, depth+1)
			case "tkhd":
				if len(body) >= 24 {
					at := 12
					if body[0] == 1 {
						at = 20
					}
					track = binary.BigEndian.Uint32(body[at : at+4])
				}
			case "mvhd", "mdhd":
				if d, ok := fullBoxDuration(body); ok && d > best {
					best = d
				}
				if typ == "mdhd" && len(body) >= 24 {
					at := 12
					if body[0] == 1 {
						at = 20
					}
					trackOf(track).scale = uint64(binary.BigEndian.Uint32(body[at : at+4]))
				}
			case "hdlr":
				if len(body) >= 12 {
					t := trackOf(track)
					t.named, t.audio = true, string(body[8:12]) == "soun"
				}
			case "stsd":
				t := trackOf(track)
				t.frame = mp4FrameSeconds(body)
				t.opus = len(body) >= 16 && string(body[12:16]) == "Opus"
			case "stts":
				if len(body) >= 8 {
					var sum uint64
					entries := int(binary.BigEndian.Uint32(body[4:8]))
					for e, at := 0, 8; e < entries && at+8 <= len(body); e, at = e+1, at+8 {
						sum += uint64(binary.BigEndian.Uint32(body[at:at+4])) * uint64(binary.BigEndian.Uint32(body[at+4:at+8]))
					}
					trackOf(track).stts += sum
				}
			case "stsz":
				if len(body) >= 12 {
					trackOf(track).samples += uint64(binary.BigEndian.Uint32(body[8:12]))
				}
			case "trex":
				if len(body) >= 24 {
					defaults[binary.BigEndian.Uint32(body[4:8])] = uint64(binary.BigEndian.Uint32(body[12:16]))
				}
			case "tfhd":
				if len(body) >= 8 {
					flags := binary.BigEndian.Uint32(body[0:4]) & 0xFFFFFF
					track = binary.BigEndian.Uint32(body[4:8])
					fragDefault = defaults[track]
					t := trackOf(track)
					t.defaultSize = 0
					at := 8
					if flags&0x01 != 0 && at+8 <= len(body) {
						dataBase = int(binary.BigEndian.Uint64(body[at : at+8])) //nolint:gosec // G115: untrusted container field; offsets are range-checked before slicing
						at += 8
					}
					if flags&0x02 != 0 {
						at += 4
					}
					if flags&0x08 != 0 && at+4 <= len(body) {
						fragDefault = uint64(binary.BigEndian.Uint32(body[at : at+4]))
						at += 4
					}
					if flags&0x10 != 0 && at+4 <= len(body) {
						t.defaultSize = uint64(binary.BigEndian.Uint32(body[at : at+4]))
					}
				}
			case "tfdt":
				if len(body) >= 8 {
					if body[0] == 1 && len(body) >= 12 {
						fragBase = binary.BigEndian.Uint64(body[4:12])
					} else {
						fragBase = uint64(binary.BigEndian.Uint32(body[4:8]))
					}
				}
			case "trun":
				if len(body) < 8 {
					break
				}
				t := trackOf(track)
				// The run's samples count whether or not it states their
				// durations: they are what bounds a file whose timing boxes
				// say little.
				t.samples += uint64(binary.BigEndian.Uint32(body[4:8]))
				if t.opus {
					read, decoded := trunOpusSamples(b, body, dataBase, t.defaultSize)
					t.opusRead += read
					t.opusSamples += decoded
				}
				if end, ok := trunEnd(body, fragBase, fragDefault); ok {
					t.runs += end - fragBase
					t.runEnd = max(t.runEnd, end)
				}
			}
			off += int(size) //nolint:gosec // G115: size is checked against the remaining buffer above
		}
	}
	walk(b, 0, 0)
	for _, t := range tracks {
		if t.named && !t.audio {
			continue
		}
		if t.scale > 0 {
			best = max(best, float64(max(t.stts, t.runs, t.runEnd))/float64(t.scale))
		}
		frame := t.frame
		if frame == 0 {
			frame = maxFrameSeconds
		}
		// An Opus sample read decodes to what its TOC states; the rest count
		// at the codec's longest frame.
		unread := t.samples - min(t.opusRead, t.samples)
		best = max(best, float64(t.opusSamples)/48000+float64(unread)*frame)
	}
	return best, best > 0
}

// mp4FrameSeconds is the most audio one sample of an stsd's first audio
// sample entry decodes to: the codec's frame length over the entry's sample
// rate (8 kHz, the longest, when the rate cannot be read).
func mp4FrameSeconds(stsd []byte) float64 {
	// version/flags, entry count, then the entry: size, format, 6 reserved,
	// data reference index, version, revision, vendor, channels, sample
	// size, compression id, packet size, sample rate (16.16).
	if len(stsd) < 8+36 {
		return 0
	}
	entry := stsd[8:]
	format := string(entry[4:8])
	rate := float64(binary.BigEndian.Uint32(entry[32:36]) >> 16)
	if binary.BigEndian.Uint16(entry[16:18]) == 2 || rate < 8000 {
		rate = 8000 // a QuickTime v2 entry keeps its rate elsewhere
	}
	switch format {
	case "mp4a":
		return 1024 / rate
	case ".mp3", "mp3 ":
		return 1152 / rate
	case "ac-3", "ec-3":
		return 1536 / rate
	case "alac":
		return 4096 / rate
	case "Opus":
		return 0.12
	case "fLaC":
		return 65535 / rate
	}
	return maxFrameSeconds
}

// trunOpusSamples reads the Opus TOC of every sample a track run places in
// the file — at the run's data offset from base, one after another by their
// sizes (or defaultSize) — and answers how many it read and the 48 kHz
// samples they decode to.
func trunOpusSamples(b, trun []byte, base int, defaultSize uint64) (uint64, uint64) {
	if len(trun) < 8 {
		return 0, 0
	}
	flags := binary.BigEndian.Uint32(trun[0:4]) & 0xFFFFFF
	count := int(binary.BigEndian.Uint32(trun[4:8]))
	if flags&0x01 == 0 || len(trun) < 12 {
		return 0, 0
	}
	offset := int64(int32(binary.BigEndian.Uint32(trun[8:12]))) //nolint:gosec // G115: deliberate two's-complement reinterpretation of the signed field
	if base < 0 || int64(base) > int64(len(b)) || int64(base)+offset < 0 || int64(base)+offset > int64(len(b)) {
		return 0, 0
	}
	pos := base + int(offset)
	at := 12
	if flags&0x04 != 0 {
		at += 4
	}
	var read, decoded uint64
	for i := 0; i < count; i++ {
		size := defaultSize
		if flags&0x100 != 0 {
			at += 4
		}
		if flags&0x200 != 0 {
			if at+4 > len(trun) {
				break
			}
			size = uint64(binary.BigEndian.Uint32(trun[at : at+4]))
			at += 4
		}
		if flags&0x400 != 0 {
			at += 4
		}
		if flags&0x800 != 0 {
			at += 4
		}
		// pos and size come from the file: check them against what is left
		// without adding them, which could overflow.
		if size == 0 || pos < 0 || pos >= len(b) || size > uint64(len(b)-pos) { //nolint:gosec // G115: len is non-negative
			break
		}
		if n := opusPacketSamples(b[pos:min(pos+2, len(b))]); n > 0 {
			read++
			decoded += n
		}
		pos += int(size) //nolint:gosec // G115: size is checked against the remaining buffer above
	}
	return read, decoded
}

// trunEnd is the decode time just after a track run: base plus each
// sample's duration (or the fragment's default for each).
func trunEnd(body []byte, base, def uint64) (uint64, bool) {
	if len(body) < 8 {
		return 0, false
	}
	flags := binary.BigEndian.Uint32(body[0:4]) & 0xFFFFFF
	count := uint64(binary.BigEndian.Uint32(body[4:8]))
	at := 8
	if flags&0x01 != 0 {
		at += 4
	}
	if flags&0x04 != 0 {
		at += 4
	}
	if flags&0x100 == 0 {
		return base + count*def, def > 0
	}
	per := 0
	for _, bit := range []uint32{0x100, 0x200, 0x400, 0x800} {
		if flags&bit != 0 {
			per += 4
		}
	}
	end := base
	for i := uint64(0); i < count; i++ {
		if at+4 > len(body) {
			return 0, false
		}
		end += uint64(binary.BigEndian.Uint32(body[at : at+4]))
		at += per
	}
	return end, true
}

// fullBoxDuration reads timescale and duration from an mvhd or mdhd body.
func fullBoxDuration(body []byte) (float64, bool) {
	if len(body) < 4 {
		return 0, false
	}
	var scale, dur uint64
	if body[0] == 1 {
		if len(body) < 4+8+8+4+8 {
			return 0, false
		}
		scale = uint64(binary.BigEndian.Uint32(body[20:24]))
		dur = binary.BigEndian.Uint64(body[24:32])
	} else {
		if len(body) < 4+4+4+4+4 {
			return 0, false
		}
		scale = uint64(binary.BigEndian.Uint32(body[12:16]))
		dur = uint64(binary.BigEndian.Uint32(body[16:20]))
	}
	if scale == 0 || dur == 0 || dur == math.MaxUint32 || dur == math.MaxUint64 {
		return 0, false
	}
	return float64(dur) / float64(scale), true
}

// webmDuration is the largest of Segment/Info/Duration (when the muxer wrote
// one; a browser MediaRecorder writes none), the end of the audio the blocks
// carry — each block's time (cluster timecode plus its own offset) plus the
// duration of every frame laced into it, an Opus frame's from its TOC byte,
// any other codec's at maxFrameSeconds — and, per track, those frame
// durations added up. A Duration, or a block's timecode, can state less
// audio than the blocks carry.
func webmDuration(b []byte) (float64, bool) {
	const (
		idSegment      = 0x18538067
		idInfo         = 0x1549A966
		idTimecodeScal = 0x2AD7B1
		idDuration     = 0x4489
		idTracks       = 0x1654AE6B
		idTrackEntry   = 0xAE
		idTrackNumber  = 0xD7
		idCodecID      = 0x86
		idCluster      = 0x1F43B675
		idTimecode     = 0xE7
		idBlockGroup   = 0xA0
		idSimpleBlock  = 0xA3
		idBlock        = 0xA1
	)
	scale := 1_000_000.0 // nanoseconds per tick
	var duration, end float64
	sums := map[uint64]float64{} // track number -> the audio its blocks carry
	var cluster int64
	opus := map[uint64]bool{} // track number -> its codec is Opus
	var entryTrack uint64
	var entryCodec string
	for off := 0; off < len(b); {
		id, n := ebmlID(b[off:])
		if n == 0 {
			break
		}
		size, m, unknown := ebmlSize(b[off+n:])
		if m == 0 {
			break
		}
		body := off + n + m
		stop := len(b)
		if !unknown && uint64(body)+size <= uint64(len(b)) { //nolint:gosec // G115: body is a non-negative offset
			stop = body + int(size) //nolint:gosec // G115: size is checked against the remaining buffer above
		}
		switch id {
		case 0x1A45DFA3:
			off = stop // the EBML header
			continue
		case idTrackEntry:
			entryTrack, entryCodec = 0, ""
			off = body
			continue
		case idSegment, idInfo, idTracks, idCluster, idBlockGroup:
			off = body // descend into the master element
			continue
		case idTimecodeScal:
			if v := ebmlUint(b[body:stop]); v > 0 {
				scale = float64(v)
			}
		case idDuration:
			duration = ebmlFloat(b[body:stop]) * scale / 1e9
		case idTrackNumber:
			entryTrack = ebmlUint(b[body:stop])
			opus[entryTrack] = entryCodec == "A_OPUS"
		case idCodecID:
			entryCodec = string(b[body:stop])
			if entryTrack != 0 {
				opus[entryTrack] = entryCodec == "A_OPUS"
			}
		case idTimecode:
			cluster = int64(ebmlUint(b[body:stop])) //nolint:gosec // G115: untrusted container field; the cluster timecode is range-checked where used
		case idSimpleBlock, idBlock:
			if tr, t, d, ok := webmBlock(b[body:stop], opus); ok {
				end = max(end, float64(cluster+t)*scale/1e9+d)
				sums[tr] += d
			}
		}
		if unknown {
			break
		}
		off = stop
	}
	// Blocks can share or overlap timecodes, and the decoder plays them all:
	// what each track's frames add up to bounds it too.
	best := max(duration, end)
	for _, sum := range sums {
		best = max(best, sum)
	}
	return best, best > 0
}

// maxFrameSeconds bounds a frame of a codec whose frames core does not read:
// Vorbis's largest block (8192 samples) yields at most 4096 samples, half a
// second at 8 kHz.
const maxFrameSeconds = 0.512

// webmBlock reads a SimpleBlock or Block: its track, its timecode relative
// to the cluster (in ticks) and the seconds of audio its frames carry,
// through any Xiph, fixed-size or EBML lacing.
func webmBlock(b []byte, opus map[uint64]bool) (uint64, int64, float64, bool) {
	track, k := ebmlSizeVint(b)
	if k == 0 || k+3 > len(b) {
		return 0, 0, 0, false
	}
	rel := int64(int16(binary.BigEndian.Uint16(b[k : k+2]))) //nolint:gosec // G115: deliberate two's-complement reinterpretation of the signed field
	flags := b[k+2]
	data := b[k+3:]
	frames := [][]byte{data}
	if lacing := (flags >> 1) & 3; lacing != 0 {
		if len(data) == 0 {
			return track, rel, 0, true
		}
		count := int(data[0]) + 1
		data = data[1:]
		sizes := make([]int, 0, count)
		switch lacing {
		case 1: // Xiph: each size as a run of 255s plus a final byte
			for f := 0; f < count-1; f++ {
				n := 0
				for len(data) > 0 {
					c := data[0]
					data = data[1:]
					n += int(c)
					if c != 255 {
						break
					}
				}
				sizes = append(sizes, n)
			}
		case 2: // fixed-size
			for f := 0; f < count-1; f++ {
				sizes = append(sizes, len(data)/count)
			}
		case 3: // EBML: the first size, then signed differences
			first, n := ebmlSizeVint(data)
			if n == 0 {
				return track, rel, 0, false
			}
			data = data[n:]
			sizes = append(sizes, int(first)) //nolint:gosec // G115: untrusted container field; lace sizes are range-checked before slicing
			prev := int(first)                //nolint:gosec // G115: untrusted container field; lace sizes are range-checked before slicing
			for f := 1; f < count-1; f++ {
				raw, n := ebmlSizeVint(data)
				if n == 0 {
					return track, rel, 0, false
				}
				data = data[n:]
				prev += int(int64(raw) - (int64(1)<<(7*n-1) - 1)) //nolint:gosec // G115: untrusted container field; lace sizes are range-checked before slicing
				sizes = append(sizes, prev)
			}
		}
		frames = frames[:0]
		for _, size := range sizes {
			if size < 0 || size > len(data) {
				size = len(data)
			}
			frames = append(frames, data[:size])
			data = data[size:]
		}
		frames = append(frames, data)
	}
	var seconds float64
	for _, f := range frames {
		if opus[track] {
			if n := opusPacketSamples(f); n > 0 {
				seconds += float64(n) / 48000
				continue
			}
		}
		seconds += maxFrameSeconds
	}
	return track, rel, seconds, true
}

func ebmlID(b []byte) (uint32, int) {
	if len(b) == 0 {
		return 0, 0
	}
	n := 0
	for i := 0; i < 4; i++ {
		if b[0]&(0x80>>i) != 0 {
			n = i + 1
			break
		}
	}
	if n == 0 || len(b) < n {
		return 0, 0
	}
	var id uint32
	for i := 0; i < n; i++ {
		id = id<<8 | uint32(b[i])
	}
	return id, n
}

// ebmlSize reads an element size; unknown is the all-ones "size unknown"
// that a live muxer writes on Segment and Cluster.
func ebmlSize(b []byte) (uint64, int, bool) {
	v, n := ebmlSizeVint(b)
	if n == 0 {
		return 0, 0, false
	}
	return v, n, v == (uint64(1)<<(7*n))-1
}

func ebmlSizeVint(b []byte) (uint64, int) {
	if len(b) == 0 {
		return 0, 0
	}
	n := 0
	for i := 0; i < 8; i++ {
		if b[0]&(0x80>>i) != 0 {
			n = i + 1
			break
		}
	}
	if n == 0 || len(b) < n {
		return 0, 0
	}
	v := uint64(b[0] & (0xFF >> n))
	for i := 1; i < n; i++ {
		v = v<<8 | uint64(b[i])
	}
	return v, n
}

func ebmlUint(b []byte) uint64 {
	if len(b) > 8 {
		return 0
	}
	var v uint64
	for _, c := range b {
		v = v<<8 | uint64(c)
	}
	return v
}

func ebmlFloat(b []byte) float64 {
	switch len(b) {
	case 4:
		return float64(math.Float32frombits(binary.BigEndian.Uint32(b)))
	case 8:
		return math.Float64frombits(binary.BigEndian.Uint64(b))
	}
	return 0
}

// mp3Duration walks every MPEG audio frame after any ID3v2 tag and sums
// their samples, so VBR files are exact. It needs a run of consistent frames
// to accept the file as MPEG audio at all.
func mp3Duration(b []byte) (float64, bool) {
	off := 0
	if len(b) >= 10 && string(b[0:3]) == "ID3" {
		size := int(b[6]&0x7F)<<21 | int(b[7]&0x7F)<<14 | int(b[8]&0x7F)<<7 | int(b[9]&0x7F)
		off = 10 + size
		if b[5]&0x10 != 0 {
			off += 10
		}
	}
	var seconds float64
	frames := 0
	for off+4 <= len(b) {
		length, samples, rate := mpegFrame(b[off : off+4])
		if length == 0 {
			if frames == 0 && off < 64<<10 {
				off++ // leading junk before the first frame
				continue
			}
			if frames > 0 {
				off++ // resynchronise after a damaged frame
				continue
			}
			break
		}
		seconds += float64(samples) / float64(rate)
		frames++
		off += length
	}
	if frames < 3 {
		return 0, false
	}
	return seconds, true
}

var (
	mpegBitrates = [2][3][16]int{ // [MPEG-1, MPEG-2/2.5][layer I, II, III], kbit/s
		{
			{0, 32, 64, 96, 128, 160, 192, 224, 256, 288, 320, 352, 384, 416, 448, 0},
			{0, 32, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384, 0},
			{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0},
		},
		{
			{0, 32, 48, 56, 64, 80, 96, 112, 128, 144, 160, 176, 192, 224, 256, 0},
			{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0},
			{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0},
		},
	}
	mpegRates = [4][3]int{{11025, 12000, 8000}, {0, 0, 0}, {22050, 24000, 16000}, {44100, 48000, 32000}}
)

// mpegFrame decodes one MPEG audio frame header: its length in bytes, its
// sample count and its sample rate, or zeros when h is not a header.
func mpegFrame(h []byte) (length, samples, rate int) {
	if h[0] != 0xFF || h[1]&0xE0 != 0xE0 {
		return 0, 0, 0
	}
	version := int(h[1]>>3) & 3 // 0: 2.5, 2: 2, 3: 1
	layer := int(h[1]>>1) & 3   // 1: III, 2: II, 3: I
	brIndex := int(h[2] >> 4)
	srIndex := int(h[2]>>2) & 3
	padding := int(h[2]>>1) & 1
	if version == 1 || layer == 0 || brIndex == 0 || brIndex == 15 || srIndex == 3 {
		return 0, 0, 0
	}
	v := 0
	if version != 3 {
		v = 1
	}
	l := 3 - layer // 0: I, 1: II, 2: III
	kbps := mpegBitrates[v][l][brIndex]
	rate = mpegRates[version][srIndex]
	switch {
	case l == 0:
		samples = 384
		length = (12*kbps*1000/rate + padding) * 4
	case l == 1 || v == 0:
		samples = 1152
		length = 144*kbps*1000/rate + padding
	default: // layer III, MPEG-2/2.5
		samples = 576
		length = 72*kbps*1000/rate + padding
	}
	if length < 4 {
		return 0, 0, 0
	}
	return length, samples, rate
}
