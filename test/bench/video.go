// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"

	"github.com/scc-digitalhub/digitalhub-serverless/test/harness"
)

// H.264 NAL unit types used here.
const (
	nalSEI = 6
	nalSPS = 7
	nalPPS = 8
	nalAUD = 9
)

// h264Video is an H.264 stream cut into frames.
type h264Video struct {
	// frames holds the NAL units of each access unit, without delimiters.
	frames   [][][]byte
	sps, pps []byte
}

// loadH264 reads an Annex B stream in which an access unit delimiter starts
// every frame, as test/bench/genvideo writes it.
func loadH264(path string) (*h264Video, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w; make it with: go run ./test/bench/genvideo", err)
	}
	video := &h264Video{}
	var current [][]byte
	for _, unit := range splitAnnexB(data) {
		switch unit[0] & 0x1f {
		case nalAUD:
			if len(current) > 0 {
				video.frames = append(video.frames, current)
			}
			current = nil
			continue
		case nalSEI:
			continue
		case nalSPS:
			video.sps = unit
		case nalPPS:
			video.pps = unit
		}
		current = append(current, unit)
	}
	if len(current) > 0 {
		video.frames = append(video.frames, current)
	}
	if len(video.frames) < 2 || video.sps == nil || video.pps == nil {
		return nil, fmt.Errorf("%s is not an H.264 stream with access unit delimiters and parameter sets", path)
	}
	return video, nil
}

// splitAnnexB returns the NAL units between the start codes (00 00 01, or
// 00 00 00 01) of an Annex B stream.
func splitAnnexB(data []byte) [][]byte {
	var units [][]byte
	startCode := []byte{0, 0, 1}
	position := bytes.Index(data, startCode)
	for position >= 0 {
		begin := position + len(startCode)
		next := bytes.Index(data[begin:], startCode)
		end := len(data)
		if next >= 0 {
			end = begin + next
			// the zero before a 3-byte start code belongs to a 4-byte one
			if end > begin && data[end-1] == 0 {
				end--
			}
		}
		if end > begin {
			units = append(units, data[begin:end])
		}
		if next < 0 {
			break
		}
		position = begin + next
	}
	return units
}

// rtspVideoSource is an RTSP server that plays an H.264 video in a loop, in
// real time.
type rtspVideoSource struct {
	stream *gortsplib.ServerStream
	// sent counts the frames sent since the start.
	sent atomic.Int64
}

func (s *rtspVideoSource) OnDescribe(*gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return &base.Response{StatusCode: base.StatusOK}, s.stream, nil
}

func (s *rtspVideoSource) OnSetup(*gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return &base.Response{StatusCode: base.StatusOK}, s.stream, nil
}

func (s *rtspVideoSource) OnPlay(*gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	return &base.Response{StatusCode: base.StatusOK}, nil
}

// videoSink receives what the handler read from each frame and works out how
// old the frame was: the source knows which frame it is sending now.
type videoSink struct {
	source *rtspVideoSource
	frames int // length of the loop
	fps    int

	requests atomic.Int64
	invalid  atomic.Int64

	mu      sync.Mutex
	samples []lagSample
}

type lagSample struct {
	at  time.Time
	lag time.Duration
}

func (s *videoSink) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	sentNow := s.source.sent.Load()
	now := time.Now()
	body, _ := io.ReadAll(request.Body)
	w.WriteHeader(http.StatusOK)

	var seen struct {
		Frame int  `json:"frame"`
		Valid bool `json:"valid"`
	}
	if json.Unmarshal(body, &seen) != nil || !seen.Valid || seen.Frame >= s.frames {
		s.invalid.Add(1)
		s.requests.Add(1)
		return
	}
	// the last frame sent has index sentNow-1 in the loop
	behind := (int(sentNow-1) - seen.Frame) % s.frames
	if behind < 0 {
		behind += s.frames
	}
	s.mu.Lock()
	s.samples = append(s.samples, lagSample{at: now, lag: time.Duration(behind) * time.Second / time.Duration(s.fps)})
	s.mu.Unlock()
	s.requests.Add(1)
}

// rtspVideo plays the synthetic video over RTSP. The interface decodes the
// H.264 stream and, every 100 ms, gives the latest frame to the handler as a
// JPEG; the handler decodes it and reads the frame index from its bar code.
func (r *runner) rtspVideo() ScenarioResult {
	const (
		fps        = 30
		intervalMs = 100
	)
	result := ScenarioResult{
		Name:        "rtsp-video",
		Description: "RTSP, H.264 1280×720 at 30 frames/s; every 100 ms the handler gets the latest frame as a JPEG and decodes it (Pillow); results to a webhook sink",
		Workers:     1,
	}
	video, err := loadH264(r.video)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	binary, err := r.videoBinary()
	if err != nil {
		result.Error = "the RTSP video interface needs a build with cgo and libopenh264: " + err.Error()
		return result
	}

	port, err := harness.FreePort()
	if err != nil {
		result.Error = err.Error()
		return result
	}
	videoFormat := &format.H264{PayloadTyp: 96, SPS: video.sps, PPS: video.pps, PacketizationMode: 1}
	session := &description.Session{
		Title:  "bench",
		Medias: []*description.Media{{Type: description.MediaTypeVideo, Formats: []format.Format{videoFormat}}},
	}
	source := &rtspVideoSource{}
	server := &gortsplib.Server{Handler: source, RTSPAddress: fmt.Sprintf("127.0.0.1:%d", port)}
	if err := server.Start(); err != nil {
		result.Error = "starting the RTSP source: " + err.Error()
		return result
	}
	defer server.Close()
	source.stream = &gortsplib.ServerStream{Server: server, Desc: session}
	if err := source.stream.Initialize(); err != nil {
		result.Error = "starting the RTSP stream: " + err.Error()
		return result
	}
	defer source.stream.Close()
	encoder, err := videoFormat.CreateEncoder()
	if err != nil {
		result.Error = err.Error()
		return result
	}

	stop := make(chan struct{})
	defer close(stop)
	go func() {
		const clockRate = 90000
		start := time.Now()
		for index := 0; ; index++ {
			select {
			case <-stop:
				return
			case <-time.After(time.Until(start.Add(time.Duration(index) * time.Second / fps))):
			}
			packets, err := encoder.Encode(video.frames[index%len(video.frames)])
			if err != nil {
				return
			}
			for _, packet := range packets {
				packet.Timestamp = uint32(index * clockRate / fps)
				source.stream.WritePacketRTP(session.Medias[0], packet) // nolint: errcheck
			}
			source.sent.Add(1)
		}
	}()

	sink := &videoSink{source: source, frames: len(video.frames), fps: fps}
	sinkServer, sinkURL, err := localServer(sink)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer sinkServer.Close()

	instance, err := r.startWith(binary, result.Name, harness.Function{
		Handler: "bench_media:video", Kind: harness.KindRTSP, Workers: 1,
		Attributes: map[string]any{
			"rtsp_url":            fmt.Sprintf("rtsp://127.0.0.1:%d/stream", port),
			"media_type":          "video",
			"processing_interval": intervalMs,
			"sink":                webhookSink(sinkURL),
		},
	})
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer instance.Stop()

	from, to := r.measureMedia(&result, instance, &sink.requests, 1000.0/intervalMs, nil)
	if result.Error != "" {
		return result
	}
	var lags []time.Duration
	sink.mu.Lock()
	for _, sample := range sink.samples {
		if !sample.at.Before(from) && !sample.at.After(to) {
			lags = append(lags, sample.lag)
		}
	}
	sink.mu.Unlock()
	if len(lags) == 0 {
		result.Error = fmt.Sprintf("no frame index could be read from the frames (%d results without a valid bar code)\n%s",
			sink.invalid.Load(), instance.LogTail(20))
		return result
	}
	result.Errors = int(sink.invalid.Load())
	sort.Slice(lags, func(i, j int) bool { return lags[i] < lags[j] })
	result.LagP50Ms = percentileMs(lags, 0.50)
	result.LagP99Ms = percentileMs(lags, 0.99)
	return result
}

// videoBinary builds, once, the target with the H.264 decoder.
func (r *runner) videoBinary() (string, error) {
	if r.h264Binary != "" || r.h264BuildErr != nil {
		return r.h264Binary, r.h264BuildErr
	}
	r.h264Binary, r.h264BuildErr = harness.BuildBinaryWith(r.target, r.workRoot, harness.BuildOptions{
		Name: "target-h264", Strip: true, CGO: true, Tags: []string{"openh264"}, WithoutTVM: true,
	})
	if r.h264BuildErr == nil && r.h264Binary == "" {
		r.h264BuildErr = errors.New("nothing to build for this target")
	}
	return r.h264Binary, r.h264BuildErr
}
