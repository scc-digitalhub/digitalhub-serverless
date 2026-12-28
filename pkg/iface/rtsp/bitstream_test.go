// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package rtsp

import (
	"bytes"
	"fmt"
	"image"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/pion/rtp"

	"github.com/scc-digitalhub/digitalhub-serverless/pkg/pipeline/pipelinetest"
)

// The video of the benchmarks: 150 frames of 1280×720, each with its index
// as a bar code in the top-left corner (test/bench/README.md).
const syntheticVideo = "../../../test/bench/media/synthetic-720p30.h264"

// accessUnits cuts an Annex B stream, in which a delimiter starts every
// frame, into the NAL units of each frame.
func accessUnits(t *testing.T, path string) (frames [][][]byte, sps, pps []byte) {
	t.Helper()
	data, err := os.ReadFile(filepath.FromSlash(path))
	if err != nil {
		t.Skipf("the synthetic video is not there: %v", err)
	}
	var current [][]byte
	startCode := []byte{0, 0, 1}
	position := bytes.Index(data, startCode)
	for position >= 0 {
		begin := position + len(startCode)
		next := bytes.Index(data[begin:], startCode)
		end := len(data)
		if next >= 0 {
			end = begin + next
			if end > begin && data[end-1] == 0 {
				end--
			}
		}
		if unit := data[begin:end]; len(unit) > 0 {
			switch unit[0] & 0x1f {
			case 9: // access unit delimiter
				if len(current) > 0 {
					frames = append(frames, current)
				}
				current = nil
			case 6: // SEI
			case 7:
				sps = unit
				current = append(current, unit)
			case 8:
				pps = unit
				current = append(current, unit)
			default:
				current = append(current, unit)
			}
		}
		if next < 0 {
			break
		}
		position = begin + next
	}
	if len(current) > 0 {
		frames = append(frames, current)
	}
	return frames, sps, pps
}

// barCode reads the index a frame of the synthetic video carries; valid is
// false when the two rows of the code do not agree.
func barCode(picture image.Image) (index int, valid bool) {
	const bits, square, left, top = 16, 40, 8, 8
	var rows [2]int
	for row := range rows {
		for bit := range bits {
			luma, _, _, _ := picture.At(left+bit*square+square/2, top+row*square+square/2).RGBA()
			rows[row] <<= 1
			if luma > 0x7fff {
				rows[row] |= 1
			}
		}
	}
	return rows[0], rows[0]^rows[1] == 1<<bits-1
}

// sendAccessUnit sends one frame of the video on the first track of a
// station, with the timestamp of its index at 30 frames per second.
func (s *station) sendAccessUnit(encoder interface {
	Encode([][]byte) ([]*rtp.Packet, error)
}, index int, accessUnit [][]byte) {
	s.t.Helper()
	packets, err := encoder.Encode(accessUnit)
	if err != nil {
		s.t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, packet := range packets {
		packet.Timestamp = uint32(index * 3000)
		if err := s.stream.WritePacketRTP(s.medias[0], packet); err != nil {
			s.t.Fatal(err)
		}
	}
}

// decodeWithFFmpeg decodes an Annex B stream with ffmpeg into the luma of its
// frames. Without ffmpeg it returns false: what the stream decodes to is not
// checked, the rest is.
func decodeWithFFmpeg(t *testing.T, stream []byte, width, height int) ([]*image.Gray, bool) {
	t.Helper()
	path, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Log("ffmpeg is not installed: the H.264 given to the function is not decoded")
		return nil, false
	}
	command := exec.Command(path, "-hide_banner", "-loglevel", "error", "-f", "h264", "-i", "pipe:0",
		"-fps_mode", "passthrough", "-f", "rawvideo", "-pix_fmt", "gray", "pipe:1")
	command.Stdin = bytes.NewReader(stream)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil || stderr.Len() > 0 {
		t.Fatalf("ffmpeg could not decode the stream: %v\n%s", err, stderr.String())
	}
	size := width * height
	if len(output)%size != 0 {
		t.Fatalf("ffmpeg wrote %d bytes, not frames of %d×%d", len(output), width, height)
	}
	var frames []*image.Gray
	for start := 0; start < len(output); start += size {
		frames = append(frames, &image.Gray{Pix: output[start : start+size], Stride: width, Rect: image.Rect(0, 0, width, height)})
	}
	return frames, true
}

// units cuts an Annex B stream into its NAL units.
func units(t *testing.T, stream []byte) [][]byte {
	t.Helper()
	var annexB h264.AnnexB
	if err := annexB.Unmarshal(stream); err != nil {
		t.Fatalf("Not an Annex B stream: %v", err)
	}
	return annexB
}

func unitTypes(t *testing.T, stream []byte) []h264.NALUType {
	t.Helper()
	var types []h264.NALUType
	for _, unit := range units(t, stream) {
		types = append(types, h264.NALUType(unit[0]&0x1f))
	}
	return types
}

func TestH264IsGivenUndecodedFromTheLatestKeyFrame(t *testing.T) {
	frames, sps, pps := accessUnits(t, syntheticVideo)
	video := &format.H264{PayloadTyp: 96, SPS: sps, PPS: pps, PacketizationMode: 1}
	source := newStation(t, nil, video)
	encoder, err := video.CreateEncoder()
	if err != nil {
		t.Fatal(err)
	}
	recorder := &pipelinetest.Recorder{}
	server := startInterface(t, Options{
		Configuration: configuration(t, fmt.Sprintf(`{"name": "door", "rtsp_url": %q, "media_type": "video", "video_output": "h264", "processing_interval": 20}`, source.url())),
		Pipeline:      recorder.Pipeline(),
	})
	eventually(t, "a session", server.Connected)

	// joined in the middle: nothing until the key frame, which is frame 30
	for index := 10; index < 30; index++ {
		source.sendAccessUnit(encoder, index, frames[index])
	}
	time.Sleep(100 * time.Millisecond)
	if events := recorder.Events(); len(events) != 0 {
		t.Fatalf("%d events before the first key frame", len(events))
	}
	for index := 30; index < 60; index++ {
		source.sendAccessUnit(encoder, index, frames[index])
		time.Sleep(5 * time.Millisecond)
	}
	eventually(t, "the group up to the last frame", func() bool {
		events := recorder.Events()
		return len(events) > 0 && events[len(events)-1].Fields["frames"] == 30
	})
	events := recorder.Events()
	if len(events) >= 30 {
		t.Errorf("%d events for 30 frames in 150 ms at one event every 20 ms", len(events))
	}
	previous := 0
	for _, ev := range events {
		if ev.ContentType != "video/h264" || ev.Method != "rtsp" || ev.Interface != "rtsp" || ev.Name != "door" {
			t.Errorf("Unexpected event: %+v", ev)
		}
		if ev.Fields["media_type"] != "video" || ev.Fields["width"] != 1280 || ev.Fields["height"] != 720 || ev.Fields["url"] != source.url() {
			t.Errorf("Unexpected fields: %v", ev.Fields)
		}
		// every event is the group from frame 30, which grows
		count, _ := ev.Fields["frames"].(int)
		if count <= previous {
			t.Errorf("An event of %d frames after one of %d", count, previous)
		}
		previous = count
		if types := unitTypes(t, ev.Body); types[0] != h264.NALUTypeSPS || types[1] != h264.NALUTypePPS || types[2] != h264.NALUTypeIDR {
			t.Errorf("An event starts with the units %v, want SPS, PPS, IDR", types[:3])
		}
		// each event is decoded on its own, and its last picture is the
		// latest frame that was sent
		if pictures, decoded := decodeWithFFmpeg(t, ev.Body, 1280, 720); decoded {
			index, valid := barCode(pictures[len(pictures)-1])
			if len(pictures) != count || !valid || index != 30+count-1 {
				t.Errorf("An event of %d frames decodes to %d pictures, the last with index %d (valid: %v)", count, len(pictures), index, valid)
			}
		}
	}
	if call := recorder.Calls()[0]; call.Operation != "process door" {
		t.Errorf("Unexpected call: %+v", call)
	}
	last := events[len(events)-1].Body

	// no new frame: no new event
	count := len(recorder.Events())
	time.Sleep(100 * time.Millisecond)
	if got := len(recorder.Events()); got != count {
		t.Errorf("%d events without a new frame", got-count)
	}

	// the next key frame starts a new group, and the one given before is
	// not written to
	copied := bytes.Clone(last)
	source.sendAccessUnit(encoder, 60, frames[60])
	eventually(t, "the next group", func() bool {
		events := recorder.Events()
		return len(events) > count && events[len(events)-1].Fields["frames"] == 1
	})
	if !bytes.Equal(last, copied) {
		t.Error("The body of an event changed after it was given")
	}
	if pictures, decoded := decodeWithFFmpeg(t, lastBody(recorder), 1280, 720); decoded {
		if index, valid := barCode(pictures[0]); len(pictures) != 1 || !valid || index != 60 {
			t.Errorf("The new group decodes to %d pictures, the first with index %d (valid: %v)", len(pictures), index, valid)
		}
	}
}

// fakeH264 builds access units of a made-up H.264 stream for a source to
// take: what is in their slices does not matter to it.
type fakeH264 struct {
	t       *testing.T
	video   *format.H264
	encoder interface {
		Encode([][]byte) ([]*rtp.Packet, error)
	}
	index int
}

func newFakeH264(t *testing.T, video *format.H264) *fakeH264 {
	t.Helper()
	encoder, err := video.CreateEncoder()
	if err != nil {
		t.Fatal(err)
	}
	return &fakeH264{t: t, video: video, encoder: encoder}
}

func (f *fakeH264) send(reader source, accessUnit ...[]byte) {
	f.t.Helper()
	packets, err := f.encoder.Encode(accessUnit)
	if err != nil {
		f.t.Fatal(err)
	}
	f.index++
	for _, packet := range packets {
		packet.Timestamp = uint32(f.index * 3000)
		reader.packet(packet, f.video)
	}
}

var (
	unitAUD    = []byte{0x09, 0xf0}
	unitIDR    = []byte{0x65, 0x88, 0x84, 0x00}
	unitNonIDR = []byte{0x41, 0x9a, 0x02, 0x00}
	unitSEI    = []byte{0x06, 0x05, 0x01, 0x00, 0x80}
)

// The SPS of the synthetic video, and a PPS.
func parameterSets(t *testing.T) (sps, pps []byte) {
	t.Helper()
	_, sps, pps = accessUnits(t, syntheticVideo)
	return sps, pps
}

func TestTheParameterSetsComeBeforeEveryKeyFrame(t *testing.T) {
	sps, pps := parameterSets(t)
	// a stream that gives its parameter sets only in its description
	video := &format.H264{PayloadTyp: 96, SPS: sps, PPS: pps, PacketizationMode: 1}
	reader, err := newBitstreamSource(video)
	if err != nil {
		t.Fatal(err)
	}
	stream := newFakeH264(t, video)
	if reader.emit() != nil {
		t.Error("An event before any frame")
	}
	stream.send(reader, unitNonIDR)
	if reader.emit() != nil {
		t.Error("An event before the first key frame")
	}
	stream.send(reader, unitAUD, unitIDR)
	stream.send(reader, unitAUD, unitNonIDR)
	ready := reader.emit()
	if ready == nil {
		t.Fatal("No event after a key frame")
	}
	// the delimiter stays the first unit of its access unit
	want := []h264.NALUType{h264.NALUTypeAccessUnitDelimiter, h264.NALUTypeSPS, h264.NALUTypePPS, h264.NALUTypeIDR,
		h264.NALUTypeAccessUnitDelimiter, h264.NALUTypeNonIDR}
	if got := unitTypes(t, ready.body); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("Units %v, want %v", got, want)
	}
	if ready.fields["frames"] != 2 || ready.fields["width"] != 1280 || ready.fields["height"] != 720 || ready.contentType != "video/h264" {
		t.Errorf("Unexpected item: %s %v", ready.contentType, ready.fields)
	}
	if !bytes.HasPrefix(ready.body, append([]byte{0, 0, 0, 1}, unitAUD...)) {
		t.Errorf("The stream starts with % x", ready.body[:8])
	}
	if reader.emit() != nil {
		t.Error("A second event without a new frame")
	}

	// parameter sets sent on their own are not a frame, and are the ones the
	// next key frame is given; a key frame that has its own is not given
	// them twice
	other := bytes.Clone(pps)
	other = append(other, 0x80)
	stream.send(reader, sps, other)
	if reader.emit() != nil {
		t.Error("An event for parameter sets without a picture")
	}
	stream.send(reader, unitIDR)
	ready = reader.emit()
	got := units(t, ready.body)
	if len(got) != 3 || !bytes.Equal(got[0], sps) || !bytes.Equal(got[1], other) || !bytes.Equal(got[2], unitIDR) || ready.fields["frames"] != 1 {
		t.Errorf("Units %v, %v", unitTypes(t, ready.body), ready.fields)
	}
	stream.send(reader, sps, pps, unitSEI, unitIDR)
	if types := unitTypes(t, reader.emit().body); fmt.Sprint(types) != fmt.Sprint([]h264.NALUType{h264.NALUTypeSPS, h264.NALUTypePPS, h264.NALUTypeSEI, h264.NALUTypeIDR}) {
		t.Errorf("Units %v", types)
	}
}

func TestAStreamWithoutParameterSetsIsGivenAsItCame(t *testing.T) {
	// what the stream carries is given, even when it cannot be decoded
	// alone: the parameter sets may come later
	video := &format.H264{PayloadTyp: 96, PacketizationMode: 1}
	reader, err := newBitstreamSource(video)
	if err != nil {
		t.Fatal(err)
	}
	newFakeH264(t, video).send(reader, unitIDR)
	ready := reader.emit()
	if ready == nil || !bytes.Equal(ready.body, append([]byte{0, 0, 0, 1}, unitIDR...)) {
		t.Fatalf("Item %+v", ready)
	}
	if _, sized := ready.fields["width"]; sized || ready.fields["frames"] != 1 {
		t.Errorf("Fields %v without an SPS", ready.fields)
	}
}

func TestAGroupStopsGrowingAtItsLimit(t *testing.T) {
	defer func(limit int) { maxGroupBytes = limit }(maxGroupBytes)
	maxGroupBytes = 3 * (4 + len(unitIDR))
	video := &format.H264{PayloadTyp: 96, PacketizationMode: 1}
	reader, err := newBitstreamSource(video)
	if err != nil {
		t.Fatal(err)
	}
	stream := newFakeH264(t, video)
	stream.send(reader, unitIDR)
	stream.send(reader, unitNonIDR)
	stream.send(reader, unitNonIDR)
	if ready := reader.emit(); ready == nil || ready.fields["frames"] != 3 || len(ready.body) != maxGroupBytes {
		t.Fatalf("Item %+v", ready)
	}
	// what does not fit is left out, up to the next key frame
	stream.send(reader, unitNonIDR)
	if ready := reader.emit(); ready != nil {
		t.Errorf("An event of %v for a frame that does not fit", ready.fields)
	}
	stream.send(reader, unitIDR)
	if ready := reader.emit(); ready == nil || ready.fields["frames"] != 1 {
		t.Errorf("Item %+v after the next key frame", ready)
	}
}

func TestTheEventsOfAGroupAreNotWrittenTo(t *testing.T) {
	video := &format.H264{PayloadTyp: 96, PacketizationMode: 1}
	reader, err := newBitstreamSource(video)
	if err != nil {
		t.Fatal(err)
	}
	stream := newFakeH264(t, video)
	stream.send(reader, unitIDR)
	first := reader.emit().body
	copied := bytes.Clone(first)
	// what takes the event and appends to it does not reach the group, nor
	// the group what was given
	_ = append(first, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff)
	stream.send(reader, unitNonIDR)
	second := reader.emit().body
	if !bytes.Equal(first, copied) || !bytes.HasPrefix(second, copied) || len(second) != len(copied)+4+len(unitNonIDR) {
		t.Errorf("First % x, second % x", first, second)
	}
}

func TestOnlyTheChosenFormatIsRead(t *testing.T) {
	video := &format.H264{PayloadTyp: 96, PacketizationMode: 1}
	reader, err := newBitstreamSource(video)
	if err != nil {
		t.Fatal(err)
	}
	newFakeH264(t, &format.H264{PayloadTyp: 97, PacketizationMode: 1}).send(reader, unitIDR)
	if ready := reader.emit(); ready != nil {
		t.Errorf("An event of another format: %v", ready.fields)
	}
}

// A decoder that starts on a group reads its parameter sets in order: the
// SPS, then the PPS that refers to it. A key frame that carries one of the two
// is given both before it, in that order.
func TestAKeyFrameWithOneParameterSetIsGivenBothInOrder(t *testing.T) {
	sps, pps := parameterSets(t)
	video := &format.H264{PayloadTyp: 96, SPS: sps, PPS: pps, PacketizationMode: 1}
	for name, test := range map[string]struct {
		accessUnit [][]byte
		want       []h264.NALUType
	}{
		"its SPS only": {[][]byte{sps, unitIDR},
			[]h264.NALUType{h264.NALUTypeSPS, h264.NALUTypePPS, h264.NALUTypeSPS, h264.NALUTypeIDR}},
		"its PPS only": {[][]byte{pps, unitIDR},
			[]h264.NALUType{h264.NALUTypeSPS, h264.NALUTypePPS, h264.NALUTypePPS, h264.NALUTypeIDR}},
		"its SPS, after a delimiter": {[][]byte{unitAUD, sps, unitIDR},
			[]h264.NALUType{h264.NALUTypeAccessUnitDelimiter, h264.NALUTypeSPS, h264.NALUTypePPS, h264.NALUTypeSPS, h264.NALUTypeIDR}},
		"both": {[][]byte{sps, pps, unitIDR},
			[]h264.NALUType{h264.NALUTypeSPS, h264.NALUTypePPS, h264.NALUTypeIDR}},
	} {
		reader, err := newBitstreamSource(video)
		if err != nil {
			t.Fatal(err)
		}
		newFakeH264(t, video).send(reader, test.accessUnit...)
		if got := unitTypes(t, reader.emit().body); fmt.Sprint(got) != fmt.Sprint(test.want) {
			t.Errorf("A key frame with %s: units %v, want %v", name, got, test.want)
		}
	}

	// A new SPS that comes with a key frame, without its PPS, is the one given
	// first: the stored PPS follows it.
	changed := append(bytes.Clone(sps), 0x80)
	reader, err := newBitstreamSource(video)
	if err != nil {
		t.Fatal(err)
	}
	newFakeH264(t, video).send(reader, changed, unitIDR)
	if got := units(t, reader.emit().body); len(got) != 4 || !bytes.Equal(got[0], changed) || !bytes.Equal(got[1], pps) {
		t.Errorf("Units %v", unitTypes(t, reader.emit().body))
	}

	// and such a group decodes: the key frame of the synthetic video with its
	// PPS taken out, and the frames after it
	frames, _, _ := accessUnits(t, syntheticVideo)
	reader, err = newBitstreamSource(video)
	if err != nil {
		t.Fatal(err)
	}
	stream := newFakeH264(t, video)
	var withoutPPS [][]byte
	for _, unit := range frames[0] {
		if h264.NALUType(unit[0]&0x1f) != h264.NALUTypePPS {
			withoutPPS = append(withoutPPS, unit)
		}
	}
	if len(withoutPPS) != len(frames[0])-1 {
		t.Fatalf("The first frame of the synthetic video has %d units and no PPS among them", len(frames[0]))
	}
	stream.send(reader, withoutPPS...)
	for _, frame := range frames[1:10] {
		stream.send(reader, frame...)
	}
	ready := reader.emit()
	if decoded, ran := decodeWithFFmpeg(t, ready.body, 1280, 720); ran && len(decoded) != 10 {
		t.Errorf("%d of 10 frames decoded from a group whose key frame came without its PPS", len(decoded))
	}
}

// The events of one group carry its number: a function that keeps a decoder
// feeds it only what is new, and starts again when the number changes.
func TestAGroupHasANumberThatAFunctionCanFollow(t *testing.T) {
	video := &format.H264{PayloadTyp: 96, PacketizationMode: 1}
	reader, err := newBitstreamSource(video)
	if err != nil {
		t.Fatal(err)
	}
	stream := newFakeH264(t, video)

	// what a function with a decoder of its own does with the events
	var group any
	var fed int
	var decoderInput [][]byte // what it gave its decoder, one stream for each group
	consume := func(ready *item) {
		if ready.fields["group"] != group {
			group, fed = ready.fields["group"], 0
			decoderInput = append(decoderInput, nil)
		}
		last := len(decoderInput) - 1
		decoderInput[last] = append(decoderInput[last], ready.body[fed:]...)
		fed = len(ready.body)
	}

	stream.send(reader, unitIDR)
	first := reader.emit()
	consume(first)
	stream.send(reader, unitNonIDR)
	// an event the function never sees: a newer one replaced it in the buffer
	skipped := reader.emit()
	stream.send(reader, unitNonIDR)
	third := reader.emit()
	consume(third)
	if first.fields["group"] != skipped.fields["group"] || first.fields["group"] != third.fields["group"] {
		t.Errorf("Events of one group have the numbers %v, %v and %v", first.fields["group"], skipped.fields["group"], third.fields["group"])
	}
	// a key frame: another number, and the decoder starts again
	stream.send(reader, unitIDR)
	stream.send(reader, unitNonIDR)
	fourth := reader.emit()
	consume(fourth)
	if fourth.fields["group"] == first.fields["group"] {
		t.Errorf("Two groups have the number %v", fourth.fields["group"])
	}
	// the decoder was given each group once, whole, whatever it missed
	if len(decoderInput) != 2 || !bytes.Equal(decoderInput[0], third.body) || !bytes.Equal(decoderInput[1], fourth.body) {
		t.Errorf("The decoder was given %d streams of %d and %d bytes, want the two groups of %d and %d",
			len(decoderInput), len(decoderInput[0]), len(decoderInput[len(decoderInput)-1]), len(third.body), len(fourth.body))
	}

	// another session, another source: its groups do not take the numbers of this one
	other, err := newBitstreamSource(video)
	if err != nil {
		t.Fatal(err)
	}
	newFakeH264(t, video).send(other, unitIDR)
	if number := other.emit().fields["group"]; number == first.fields["group"] || number == fourth.fields["group"] {
		t.Errorf("A group of another session has the number %v of a group of this one", number)
	}
	// the number reaches a worker as JSON
	if _, isNumber := first.fields["group"].(uint64); !isNumber {
		t.Errorf("The number of a group is a %T", first.fields["group"])
	}
}

// A stream without the key frames the source starts from gives the function
// nothing. That is said in the log, once and not for every picture.
func TestAStreamWithoutKeyFramesIsReported(t *testing.T) {
	defer func(wait, reminder time.Duration, limit int) {
		keyFrameWait, keyFrameReminder, maxGroupBytes = wait, reminder, limit
	}(keyFrameWait, keyFrameReminder, maxGroupBytes)
	keyFrameWait, keyFrameReminder = 30*time.Millisecond, time.Hour
	video := &format.H264{PayloadTyp: 96, PacketizationMode: 1}

	// joined after the only key frame of a stream that refreshes gradually
	log := &syncWriter{}
	reader, err := newBitstreamSource(video)
	if err != nil {
		t.Fatal(err)
	}
	reader.setLogger(testLogger(log))
	stream := newFakeH264(t, video)
	stream.send(reader, unitNonIDR)
	if log.String() != "" {
		t.Errorf("A warning for the first picture of a session:\n%s", log.String())
	}
	time.Sleep(50 * time.Millisecond)
	for range 20 {
		stream.send(reader, unitNonIDR)
	}
	if reader.emit() != nil {
		t.Error("An event without a key frame")
	}
	text := log.String()
	if strings.Count(text, "level=WARN") != 1 || !strings.Contains(text, "no key frame since the session began") || !strings.Contains(text, "periodic key frames") {
		t.Errorf("Expected one warning that says what the stream lacks:\n%s", text)
	}
	// a key frame ends the wait, and a new wait is reported again
	stream.send(reader, unitIDR)
	if reader.emit() == nil {
		t.Fatal("No event after the key frame")
	}

	// joined at the key frame: the group fills, and then nothing is given
	log = &syncWriter{}
	reader, err = newBitstreamSource(video)
	if err != nil {
		t.Fatal(err)
	}
	reader.setLogger(testLogger(log))
	maxGroupBytes = 3 * (4 + len(unitIDR))
	stream = newFakeH264(t, video)
	stream.send(reader, unitIDR)
	stream.send(reader, unitNonIDR)
	stream.send(reader, unitNonIDR)
	stream.send(reader, unitNonIDR) // does not fit
	if log.String() != "" {
		t.Errorf("A warning the moment a group is full:\n%s", log.String())
	}
	time.Sleep(50 * time.Millisecond)
	for range 20 {
		stream.send(reader, unitNonIDR)
	}
	text = log.String()
	if strings.Count(text, "level=WARN") != 1 || !strings.Contains(text, "the most one event holds") {
		t.Errorf("Expected one warning about the group that is full:\n%s", text)
	}
	// a source without a logger says nothing and does not fail
	silent, err := newBitstreamSource(video)
	if err != nil {
		t.Fatal(err)
	}
	newFakeH264(t, video).send(silent, unitNonIDR)
	time.Sleep(50 * time.Millisecond)
	newFakeH264(t, video).send(silent, unitNonIDR)
}
