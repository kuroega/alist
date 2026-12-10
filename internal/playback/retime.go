package playback

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
)

// Open-GOP releases (x265's default) open most GOPs with a CRA keyframe whose
// leading pictures are decoded after it but presented before it, referencing
// the previous GOP. Each segment is copied from its keyframe to the next one,
// so those pictures must travel with the keyframe that follows them in decode
// order: left at the end of the previous segment without that keyframe, every
// decoder drops them, and playback froze for 5–12 frames (0.2–0.5 s) at every
// segment boundary while audio ran on.
//
// retimeVideo therefore receives a segment that still holds the next
// keyframe and everything decoded after it, and
//   - cuts the video run at the next keyframe, in decode order;
//   - starts the decode timeline earlier by the leading pictures' span, so
//     segments stay contiguous in decode time: each segment's video
//     durations end exactly where the next segment's first decode time
//     begins, as VLC 4 accumulates them;
//   - sets every sample's composition offset so it is presented at its
//     source time plus the session's video delay.
//
// It returns the rewritten segment and that delay in seconds, which the
// audio must carry too.
//
// start is the segment's playlist time and keyframe how far past it the
// boundary keyframe is presented (the first segment's video can begin after
// its audio); end is where the next segment begins.
func retimeVideo(data []byte, start, keyframe, end float64, cut bool, settleDelay func(float64) float64) ([]byte, float64, error) {
	moov, ok := findTopBox(data, "moov", 1<<20)
	if !ok {
		return nil, 0, errors.New("moov not found")
	}
	videoID := trackIDWithHandler(moov, "vide")
	timescale := int64(trackTimescales(moov)[videoID])
	if videoID == 0 || timescale == 0 {
		return nil, 0, errors.New("video track not found")
	}
	frag, err := parseFragment(data)
	if err != nil {
		return nil, 0, err
	}
	var video *fragmentTrack
	for _, track := range frag.tracks {
		if track.id == videoID {
			video = track
		}
	}
	if video == nil || len(video.runs) != 1 || len(video.runs[0].samples) == 0 {
		return nil, 0, errors.New("video run not found")
	}
	samples := video.runs[0].samples
	// The bitstream filter set the first sample's DTS to bsfDecodeOrigin and
	// advanced it one tick per sample, which the muxer kept as durations, so
	// these are presentation times relative to the segment start.
	at := make([]int64, len(samples))
	var dts int64
	for i, s := range samples {
		at[i] = dts + s.offset + int64(math.Round(bsfDecodeOrigin*float64(timescale)))
		dts += int64(s.duration)
	}
	// The seek can land on an earlier keyframe; begin at the boundary's own.
	first := -1
	want := int64(math.Round(keyframe * float64(timescale)))
	for i, s := range samples {
		if s.flags&sampleIsNonSync == 0 && abs(at[i]-want) <= timescale/1000 {
			first = i
			break
		}
	}
	if first < 0 {
		return nil, 0, errors.New("the boundary keyframe is missing")
	}
	samples, at = samples[first:], at[first:]
	// Presentation times relative to the boundary keyframe.
	p := make([]int64, len(samples))
	for i := range samples {
		p[i] = at[i] - at[0]
	}
	origin := int64(math.Round((start + keyframe) * float64(timescale)))
	slot := int64(math.Round(end*float64(timescale))) - origin
	kept := len(samples)
	var nextLead int64
	if cut {
		// Every picture decoded before a keyframe is presented before it,
		// so the first sample at or past the slot end is the next keyframe.
		tolerance := timescale / 2000
		for i := 1; i < len(samples); i++ {
			if p[i] >= slot-tolerance {
				kept = i
				break
			}
		}
		for _, q := range p[kept:] {
			if q < slot {
				nextLead = max(nextLead, slot-q)
			}
		}
	}
	samples, p = samples[:kept], p[:kept]
	var lead int64
	for _, q := range p {
		lead = max(lead, -q)
	}
	frame := frameInterval(p)
	decodeStart := origin - lead
	if decodeStart < 0 {
		return nil, 0, fmt.Errorf("leading pictures span %d ticks before %d", lead, origin)
	}
	count := int64(len(samples))
	var total int64
	if cut {
		latest := p[0]
		for _, q := range p {
			latest = max(latest, q)
		}
		if missing := slot - nextLead - (latest + frame); 2*missing > frame {
			return nil, 0, fmt.Errorf("video ends %d ticks before the next keyframe's pictures: a frame is missing", missing)
		}
		total = slot + origin - nextLead - decodeStart
	} else {
		// The final interval ends with the container: give the run its
		// average frame interval rather than the median of rounded ones.
		earliest, latest := p[0], p[0]
		for _, q := range p {
			earliest, latest = min(earliest, q), max(latest, q)
		}
		total = latest - earliest + frame
		if count > 1 {
			total = int64(math.Round(float64(latest-earliest) * float64(count) / float64(count-1)))
		}
	}
	if total < count {
		return nil, 0, fmt.Errorf("video interval spans %d ticks for %d samples", total, count)
	}
	uniform := make([]int64, count+1)
	for i := range uniform {
		uniform[i] = decodeStart + total*int64(i)/count
	}
	// The session delay is the smallest that presents no sample of the
	// first segment encoded before its decode time on a uniform schedule.
	var need int64
	for i := range samples {
		need = max(need, uniform[i]-origin-p[i])
	}
	delay := float64(need) / float64(timescale)
	if settleDelay != nil {
		delay = settleDelay(delay)
	}
	shift := int64(math.Round(delay * float64(timescale)))
	// Other segments, open-GOP ones especially, can need more: decode such
	// samples earlier instead. A negative composition offset would make
	// FFmpeg shift the whole track. The run's first decode time and its end
	// stay fixed, so segments remain contiguous.
	decode := make([]int64, count)
	next := uniform[count]
	for i := count - 1; i >= 0; i-- {
		decode[i] = min(uniform[i], origin+shift+p[i], next-1)
		next = decode[i]
	}
	if decode[0] < decodeStart {
		// Only when the delay cannot cover even the opening pictures.
		for i := range decode {
			decode[i] = max(decode[i], decodeStart+int64(i))
		}
	}
	for i := range samples {
		end := uniform[count]
		if int64(i)+1 < count {
			end = decode[i+1]
		}
		samples[i].duration = uint32(end - decode[i])
		offset := origin + shift + p[i] - decode[i]
		if offset < math.MinInt32 || offset > math.MaxInt32 {
			return nil, 0, errors.New("composition offset overflows")
		}
		samples[i].offset = offset
	}
	video.runs[0].samples = samples
	video.runs[0].rewrite = true
	video.decodeTime = uint64(decodeStart)
	video.setDecodeTime = true
	out, err := frag.build(data)
	if err != nil {
		return nil, 0, err
	}
	return out, delay, nil
}

// bsfDecodeOrigin is the DTS, in seconds from the segment start, that the
// segment's bitstream filter gives the first video packet it passes. It lies
// before every packet's PTS: earlier ones are dropped by the same filter.
const bsfDecodeOrigin = -8.0

func abs(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// frameInterval is the median spacing of consecutive presentation times.
func frameInterval(p []int64) int64 {
	sorted := append([]int64(nil), p...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	var gaps []int64
	for i := 1; i < len(sorted); i++ {
		if gap := sorted[i] - sorted[i-1]; gap > 0 {
			gaps = append(gaps, gap)
		}
	}
	if len(gaps) == 0 {
		return 1
	}
	sort.Slice(gaps, func(i, j int) bool { return gaps[i] < gaps[j] })
	return gaps[len(gaps)/2]
}

const (
	trunDataOffset       = 0x1
	trunFirstSampleFlags = 0x4
	trunDuration         = 0x100
	trunSize             = 0x200
	trunFlags            = 0x400
	trunOffset           = 0x800

	tfhdBaseDataOffset  = 0x1
	tfhdDescription     = 0x2
	tfhdDefaultDuration = 0x8
	tfhdDefaultSize     = 0x10
	tfhdDefaultFlags    = 0x20
	tfhdBaseIsMoof      = 0x20000

	sampleIsNonSync = 0x10000
)

type fragmentSample struct {
	duration, size, flags uint32
	offset                int64
}

type fragmentRun struct {
	payload []byte // original trun payload
	samples []fragmentSample
	data    []byte // the run's sample bytes
	rewrite bool   // serialize samples instead of copying payload
}

type fragmentTrack struct {
	id            uint32
	children      []fragmentBox
	runs          []*fragmentRun
	decodeTime    uint64
	setDecodeTime bool
}

type fragmentBox struct {
	typ     string
	payload []byte
	run     *fragmentRun // set for trun children
}

// fragment is a segment's single moof and the mdat holding its samples.
type fragment struct {
	moofStart, mdatEnd int
	mfhd               []byte
	tracks             []*fragmentTrack
}

func parseFragment(data []byte) (*fragment, error) {
	frag := &fragment{moofStart: -1}
	var moof []byte
	var mdatStart, mdatPayload int
	moofs := 0
	walkTopBoxes(data, func(typ string, start, stop, payload int) bool {
		switch typ {
		case "moof":
			moofs++
			frag.moofStart, moof = start, data[payload:stop]
		case "mdat":
			if moofs == 1 && frag.mdatEnd == 0 {
				mdatStart, mdatPayload, frag.mdatEnd = start, payload, stop
			}
		}
		return true
	})
	if moofs != 1 || frag.mdatEnd == 0 || mdatStart < frag.moofStart {
		return nil, fmt.Errorf("segment has %d fragments, want 1 followed by its mdat", moofs)
	}
	var err error
	eachBox(moof, func(typ string, payload []byte) bool {
		switch typ {
		case "mfhd":
			frag.mfhd = payload
		case "traf":
			var track *fragmentTrack
			track, err = parseTrackFragment(data, frag.moofStart, mdatPayload, frag.mdatEnd, payload)
			frag.tracks = append(frag.tracks, track)
		default:
			err = fmt.Errorf("unexpected %q in moof", typ)
		}
		return err == nil
	})
	if err != nil {
		return nil, err
	}
	if frag.mfhd == nil || len(frag.tracks) == 0 {
		return nil, errors.New("moof has no tracks")
	}
	return frag, nil
}

func parseTrackFragment(data []byte, moofStart, mdatStart, mdatEnd int, traf []byte) (*fragmentTrack, error) {
	track := &fragmentTrack{}
	var tfhdFlags, defaultDuration, defaultSize, defaultFlags uint32
	haveTfhd := false
	var err error
	eachBox(traf, func(typ string, p []byte) bool {
		child := fragmentBox{typ: typ, payload: p}
		switch typ {
		case "tfhd":
			if len(p) < 8 {
				err = errors.New("short tfhd")
				return false
			}
			haveTfhd = true
			tfhdFlags = binary.BigEndian.Uint32(p[0:4]) & 0xffffff
			track.id = binary.BigEndian.Uint32(p[4:8])
			if tfhdFlags&tfhdBaseDataOffset != 0 || tfhdFlags&tfhdBaseIsMoof == 0 {
				err = errors.New("track fragment data is not addressed from its moof")
				return false
			}
			at := 8
			if tfhdFlags&tfhdDescription != 0 {
				at += 4
			}
			for _, field := range []struct {
				flag uint32
				dst  *uint32
			}{{tfhdDefaultDuration, &defaultDuration}, {tfhdDefaultSize, &defaultSize}, {tfhdDefaultFlags, &defaultFlags}} {
				if tfhdFlags&field.flag == 0 {
					continue
				}
				if at+4 > len(p) {
					err = errors.New("short tfhd")
					return false
				}
				*field.dst = binary.BigEndian.Uint32(p[at : at+4])
				at += 4
			}
		case "tfdt":
		case "trun":
			if !haveTfhd {
				err = errors.New("trun precedes tfhd")
				return false
			}
			child.run, err = parseRun(data, moofStart, mdatStart, mdatEnd, p, defaultDuration, defaultSize, defaultFlags, tfhdFlags)
			if err != nil {
				return false
			}
			track.runs = append(track.runs, child.run)
		default:
			err = fmt.Errorf("unexpected %q in traf", typ)
			return false
		}
		track.children = append(track.children, child)
		return true
	})
	if err == nil && !haveTfhd {
		err = errors.New("traf has no tfhd")
	}
	return track, err
}

func parseRun(data []byte, moofStart, mdatStart, mdatEnd int, p []byte, defaultDuration, defaultSize, defaultFlags, tfhdFlags uint32) (*fragmentRun, error) {
	if len(p) < 8 {
		return nil, errors.New("short trun")
	}
	flags := binary.BigEndian.Uint32(p[0:4]) & 0xffffff
	count := int(binary.BigEndian.Uint32(p[4:8]))
	if flags&trunDataOffset == 0 {
		return nil, errors.New("trun has no data offset")
	}
	at := 8
	need := func(n int) bool { return at+n <= len(p) }
	if !need(4) {
		return nil, errors.New("short trun")
	}
	dataOffset := int(int32(binary.BigEndian.Uint32(p[at : at+4])))
	at += 4
	firstFlags, haveFirst := uint32(0), false
	if flags&trunFirstSampleFlags != 0 {
		if !need(4) {
			return nil, errors.New("short trun")
		}
		firstFlags, haveFirst = binary.BigEndian.Uint32(p[at:at+4]), true
		at += 4
	}
	stride := 0
	for _, bit := range []uint32{trunDuration, trunSize, trunFlags, trunOffset} {
		if flags&bit != 0 {
			stride += 4
		}
	}
	if count < 0 || !need(count*stride) {
		return nil, errors.New("truncated trun")
	}
	if flags&trunDuration == 0 && tfhdFlags&tfhdDefaultDuration == 0 ||
		flags&trunSize == 0 && tfhdFlags&tfhdDefaultSize == 0 {
		return nil, errors.New("trun sample durations or sizes are unknown")
	}
	run := &fragmentRun{payload: p, samples: make([]fragmentSample, count)}
	total := 0
	for i := range run.samples {
		s := fragmentSample{duration: defaultDuration, size: defaultSize, flags: defaultFlags}
		if i == 0 && haveFirst {
			s.flags = firstFlags
		}
		if flags&trunDuration != 0 {
			s.duration = binary.BigEndian.Uint32(p[at : at+4])
			at += 4
		}
		if flags&trunSize != 0 {
			s.size = binary.BigEndian.Uint32(p[at : at+4])
			at += 4
		}
		if flags&trunFlags != 0 {
			s.flags = binary.BigEndian.Uint32(p[at : at+4])
			at += 4
		}
		if flags&trunOffset != 0 {
			v := binary.BigEndian.Uint32(p[at : at+4])
			if p[0] == 1 {
				s.offset = int64(int32(v))
			} else {
				s.offset = int64(v)
			}
			at += 4
		}
		total += int(s.size)
		run.samples[i] = s
	}
	from := moofStart + dataOffset
	if from < mdatStart || total < 0 || from+total > mdatEnd {
		return nil, errors.New("trun data lies outside its mdat")
	}
	run.data = data[from : from+total]
	return run, nil
}

// build serializes the fragment over data's moof and mdat: each run's kept
// sample bytes, in track order, become the new mdat.
func (f *fragment) build(data []byte) ([]byte, error) {
	var media [][]byte
	mediaSize := 0
	for _, track := range f.tracks {
		for _, run := range track.runs {
			if run.rewrite {
				size := 0
				for _, s := range run.samples {
					size += int(s.size)
				}
				run.data = run.data[:size]
			}
			media = append(media, run.data)
			mediaSize += len(run.data)
		}
	}
	// Box sizes do not depend on the data offsets, so the first pass only
	// measures the moof the second one addresses from.
	moof := f.moof(0)
	moof = f.moof(len(moof) + 8)
	if uint64(len(moof))+8+uint64(mediaSize) > math.MaxUint32 {
		return nil, errors.New("segment fragment is too large")
	}
	mdatHeader := make([]byte, 8)
	binary.BigEndian.PutUint32(mdatHeader[0:4], uint32(8+mediaSize))
	copy(mdatHeader[4:8], "mdat")
	out := make([]byte, 0, f.moofStart+len(moof)+8+mediaSize+len(data)-f.mdatEnd)
	out = append(out, data[:f.moofStart]...)
	out = append(out, moof...)
	out = append(out, mdatHeader...)
	for _, run := range media {
		out = append(out, run...)
	}
	return append(out, data[f.mdatEnd:]...), nil
}

// moof serializes the fragment header with each run's data offset counted
// from the moof start, its samples placed in order from mediaStart.
func (f *fragment) moof(mediaStart int) []byte {
	next := mediaStart
	trafs := [][]byte{mkBox("mfhd", f.mfhd)}
	for _, track := range f.tracks {
		var children [][]byte
		for _, child := range track.children {
			switch {
			case child.typ == "tfdt" && track.setDecodeTime:
				p := make([]byte, 12)
				p[0] = 1
				binary.BigEndian.PutUint64(p[4:12], track.decodeTime)
				children = append(children, mkBox("tfdt", p))
			case child.run != nil:
				run := child.run
				var p []byte
				if run.rewrite {
					// Version 1: composition offsets are signed.
					p = make([]byte, 12+16*len(run.samples))
					binary.BigEndian.PutUint32(p[0:4], 1<<24|trunDataOffset|trunDuration|trunSize|trunFlags|trunOffset)
					binary.BigEndian.PutUint32(p[4:8], uint32(len(run.samples)))
					for i, s := range run.samples {
						at := 12 + 16*i
						binary.BigEndian.PutUint32(p[at:], s.duration)
						binary.BigEndian.PutUint32(p[at+4:], s.size)
						binary.BigEndian.PutUint32(p[at+8:], s.flags)
						binary.BigEndian.PutUint32(p[at+12:], uint32(int32(s.offset)))
					}
				} else {
					p = append([]byte(nil), run.payload...)
				}
				binary.BigEndian.PutUint32(p[8:12], uint32(next))
				next += len(run.data)
				children = append(children, mkBox("trun", p))
			default:
				children = append(children, mkBox(child.typ, child.payload))
			}
		}
		trafs = append(trafs, mkBox("traf", concat(children)))
	}
	return mkBox("moof", concat(trafs))
}

func mkBox(typ string, payload []byte) []byte {
	b := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(b[0:4], uint32(len(b)))
	copy(b[4:8], typ)
	copy(b[8:], payload)
	return b
}

func concat(parts [][]byte) []byte {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	out := make([]byte, 0, n)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}
