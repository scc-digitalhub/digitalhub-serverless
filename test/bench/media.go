// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"

	"github.com/scc-digitalhub/digitalhub-serverless/test/harness"
)

// localServer serves handler on a free loopback port.
func localServer(handler http.Handler) (*http.Server, string, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", err
	}
	server := &http.Server{Handler: handler}
	go server.Serve(listener) // nolint: errcheck
	return server, "http://" + listener.Addr().String(), nil
}

// webhookCounter is the sink of the media scenarios: it counts what the
// interface sends after the handler processed an item.
type webhookCounter struct {
	requests atomic.Int64
	bytes    atomic.Int64
}

func (c *webhookCounter) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	size, _ := io.Copy(io.Discard, request.Body)
	c.requests.Add(1)
	c.bytes.Add(size)
	w.WriteHeader(http.StatusOK)
}

func webhookSink(url string) map[string]any {
	return map[string]any{
		"kind":       "webhook",
		"attributes": map[string]any{"url": url, "method": "POST", "timeout": 10, "maxRetries": 0},
	}
}

// testFrames returns a few different 1280×720 JPEG frames with enough detail
// to have a realistic size.
func testFrames(count int) ([][]byte, error) {
	frames := make([][]byte, count)
	for index := range frames {
		picture := image.NewRGBA(image.Rect(0, 0, 1280, 720))
		seed := uint32(index + 1)
		for y := range 720 {
			for x := range 1280 {
				// a gradient with pseudo-random texture
				seed = seed*1664525 + 1013904223
				noise := uint8(seed >> 27)
				picture.SetRGBA(x, y, color.RGBA{
					R: uint8(x*255/1280) + noise,
					G: uint8(y*255/720) + noise,
					B: uint8((x+y+index*40)%256) + noise,
					A: 255,
				})
			}
		}
		var encoded bytes.Buffer
		if err := jpeg.Encode(&encoded, picture, &jpeg.Options{Quality: 80}); err != nil {
			return nil, err
		}
		frames[index] = encoded.Bytes()
	}
	return frames, nil
}

// mjpegSource is a camera: it serves JPEG frames at a fixed rate as
// multipart/x-mixed-replace. Like a camera it does not wait for a slow
// reader: a frame that cannot be sent in time is skipped.
type mjpegSource struct {
	frames  [][]byte
	fps     int
	sent    atomic.Int64
	skipped atomic.Int64
}

func (s *mjpegSource) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=frame")
	flusher, _ := w.(http.Flusher)
	interval := time.Second / time.Duration(s.fps)
	start := time.Now()
	for tick := 0; ; tick++ {
		due := start.Add(time.Duration(tick) * interval)
		if late := time.Since(due); late > interval {
			// the previous write blocked: drop the frames whose time has passed
			missed := int(late / interval)
			s.skipped.Add(int64(missed))
			tick += missed
			due = start.Add(time.Duration(tick) * interval)
		}
		select {
		case <-request.Context().Done():
			return
		case <-time.After(time.Until(due)):
		}
		frame := s.frames[tick%len(s.frames)]
		if _, err := fmt.Fprintf(w, "--frame\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(frame)); err != nil {
			return
		}
		if _, err := w.Write(frame); err != nil {
			return
		}
		if _, err := io.WriteString(w, "\r\n"); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
		s.sent.Add(1)
	}
}

// mjpeg feeds a 720p, 30 frames per second MJPEG stream to a handler that
// decodes and re-encodes each frame, and counts the frames that reach the sink.
func (r *runner) mjpeg() ScenarioResult {
	const fps = 30
	result := ScenarioResult{
		Name:        "mjpeg-720p30",
		Description: "MJPEG 1280×720 at 30 frames/s, the handler decodes and re-encodes each frame (Pillow), results to a webhook sink",
		Workers:     2,
	}
	frames, err := testFrames(4)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	result.BodyBytes = len(frames[0])
	source := &mjpegSource{frames: frames, fps: fps}
	sourceServer, sourceURL, err := localServer(source)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer sourceServer.Close()
	sink := &webhookCounter{}
	sinkServer, sinkURL, err := localServer(sink)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer sinkServer.Close()

	instance, err := r.start(result.Name, harness.Function{
		Handler: "bench_media:jpeg", Kind: harness.KindMJPEG, Workers: 2,
		Attributes: map[string]any{"url": sourceURL + "/stream", "processing_factor": 1, "sink": webhookSink(sinkURL)},
	})
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer instance.Stop()

	r.measureMedia(&result, instance, &sink.requests, fps, &source.skipped)
	return result
}

// measureMedia waits for the first processed item, then counts the items
// processed during the measured window, which it returns.
func (r *runner) measureMedia(result *ScenarioResult, instance *harness.Instance, processedCount *atomic.Int64, offeredPerSec float64, skipped *atomic.Int64) (from, to time.Time) {
	deadline := time.Now().Add(60 * time.Second)
	for processedCount.Load() == 0 {
		select {
		case err := <-instance.Done:
			result.Error = fmt.Sprintf("target exited: %v\n%s", err, instance.LogTail(20))
			return from, to
		default:
		}
		if time.Now().After(deadline) {
			result.Error = "nothing reached the sink within 60 s\n" + instance.LogTail(20)
			return from, to
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(r.warmup)

	processedBefore := processedCount.Load()
	var skippedBefore int64
	if skipped != nil {
		skippedBefore = skipped.Load()
	}
	before, errBefore := groupStats(instance.ProcessGroup())
	from = time.Now()
	time.Sleep(r.duration)
	to = time.Now()
	after, errAfter := groupStats(instance.ProcessGroup())
	processed := processedCount.Load() - processedBefore

	result.Requests = int(processed)
	result.OfferedPerSec = offeredPerSec
	result.ProcessedPerSec = round(float64(processed)/r.duration.Seconds(), 1)
	if skipped != nil {
		result.SourceSkipped = int(skipped.Load() - skippedBefore)
	}
	if processed == 0 {
		result.Error = "nothing was processed in the measured window\n" + instance.LogTail(20)
		return from, to
	}
	if errBefore == nil && errAfter == nil {
		result.CPUMsPerRequest = round((after.cpuSeconds-before.cpuSeconds)*1000/float64(processed), 3)
	}
	return from, to
}

// rtspAudioSource is an RTSP server with one stream of 16-bit mono PCM.
type rtspAudioSource struct {
	stream *gortsplib.ServerStream
}

func (s *rtspAudioSource) OnDescribe(*gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return &base.Response{StatusCode: base.StatusOK}, s.stream, nil
}

func (s *rtspAudioSource) OnSetup(*gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return &base.Response{StatusCode: base.StatusOK}, s.stream, nil
}

func (s *rtspAudioSource) OnPlay(*gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	return &base.Response{StatusCode: base.StatusOK}, nil
}

// rtspAudio feeds live 16 kHz mono PCM over RTSP to a handler that reads each
// window of audio, and counts the windows that reach the sink.
func (r *runner) rtspAudio() ScenarioResult {
	const (
		sampleRate       = 16000
		bytesPerSecond   = sampleRate * 2
		intervalMs       = 200
		packetMs         = 20
		expectedPerSec   = 1000.0 / intervalMs
		bytesPerPacket   = bytesPerSecond * packetMs / 1000
		samplesPerPacket = bytesPerPacket / 2
	)
	result := ScenarioResult{
		Name:        "rtsp-audio",
		Description: "RTSP, 16 kHz mono 16-bit PCM in real time; every 200 ms the handler gets the last 2 s of audio; results to a webhook sink",
		Workers:     1,
	}
	port, err := harness.FreePort()
	if err != nil {
		result.Error = err.Error()
		return result
	}
	audioFormat := &format.LPCM{PayloadTyp: 96, BitDepth: 16, SampleRate: sampleRate, ChannelCount: 1}
	session := &description.Session{
		Title:  "bench",
		Medias: []*description.Media{{Type: description.MediaTypeAudio, Formats: []format.Format{audioFormat}}},
	}
	source := &rtspAudioSource{}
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
	encoder, err := audioFormat.CreateEncoder()
	if err != nil {
		result.Error = err.Error()
		return result
	}

	// a 440 Hz tone, sent in real time
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		samples := make([]byte, bytesPerPacket)
		var position, timestamp uint32
		ticker := time.NewTicker(packetMs * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
			for index := range samplesPerPacket {
				value := int16(8000 * math.Sin(2*math.Pi*440*float64(position)/sampleRate))
				samples[2*index] = byte(uint16(value) >> 8) // L16 is big-endian
				samples[2*index+1] = byte(uint16(value))
				position++
			}
			packets, err := encoder.Encode(samples)
			if err != nil {
				return
			}
			for _, packet := range packets {
				packet.Timestamp += timestamp
				source.stream.WritePacketRTP(session.Medias[0], packet) // nolint: errcheck
			}
			timestamp += samplesPerPacket
		}
	}()

	sink := &webhookCounter{}
	sinkServer, sinkURL, err := localServer(sink)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer sinkServer.Close()

	instance, err := r.start(result.Name, harness.Function{
		Handler: "bench_media:audio", Kind: harness.KindRTSP, Workers: 1,
		Attributes: map[string]any{
			"rtsp_url":            fmt.Sprintf("rtsp://127.0.0.1:%d/stream", port),
			"media_type":          "audio",
			"chunk_bytes":         bytesPerSecond / 10,
			"max_bytes":           2 * bytesPerSecond,
			"trim_bytes":          bytesPerSecond,
			"processing_interval": intervalMs,
			"sink":                webhookSink(sinkURL),
		},
	})
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer instance.Stop()

	r.measureMedia(&result, instance, &sink.requests, expectedPerSec, nil)
	return result
}
