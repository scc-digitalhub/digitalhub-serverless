// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

// Command genvideo builds the video used by the rtsp-video benchmark: a
// sequence of images encoded as an H.264 elementary stream.
//
// The images are generated (a moving scene) or taken from files given with
// -images. Every frame carries its index as a bar code in the top-left
// corner, so whoever decodes a frame can tell which one it is; the benchmark
// uses it to measure how old a frame is when the handler sees it.
//
// It needs ffmpeg with libx264 on PATH. See ../README.md.
package main

import (
	"flag"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
)

const (
	// Bar code: two rows of barcodeBits squares. The first row is the frame
	// index, most significant bit first, white for 1; the second row is its
	// complement, so a reader can tell a bar code from picture content.
	barcodeBits   = 16
	barcodeSquare = 40
	barcodeLeft   = 8
	barcodeTop    = 8
)

func main() {
	width := flag.Int("width", 1280, "frame width, a multiple of 2")
	height := flag.Int("height", 720, "frame height, a multiple of 2")
	fps := flag.Int("fps", 30, "frames per second")
	seconds := flag.Int("seconds", 5, "length of the video; the benchmark plays it in a loop")
	bitrate := flag.String("bitrate", "2M", "target bitrate, as ffmpeg writes it")
	images := flag.String("images", "", "glob of JPEG or PNG files to use as the scene, shown one after the other; generated scene when empty")
	out := flag.String("out", filepath.Join("test", "bench", "media", "synthetic-720p30.h264"), "output file, an H.264 Annex B stream")
	flag.Parse()

	frames := *fps * *seconds
	if frames >= 1<<barcodeBits {
		fatal(fmt.Errorf("%d frames do not fit the %d-bit frame index", frames, barcodeBits))
	}
	if *width%2 != 0 || *height%2 != 0 || *width < barcodeLeft+barcodeBits*barcodeSquare || *height < barcodeTop+2*barcodeSquare {
		fatal(fmt.Errorf("the frame must have even sides and be at least %dx%d, the size of the bar code",
			barcodeLeft+barcodeBits*barcodeSquare, barcodeTop+2*barcodeSquare))
	}
	var pictures []image.Image
	if *images != "" {
		var err error
		if pictures, err = loadImages(*images); err != nil {
			fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		fatal(err)
	}

	// One key frame per second and no B-frames: a reader that joins gets a
	// picture within a second and frames arrive in display order. An access
	// unit delimiter starts every frame and the parameter sets are repeated at
	// every key frame, which makes the stream easy to cut into frames.
	ffmpeg := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "rawvideo", "-pix_fmt", "rgb24", "-s", fmt.Sprintf("%dx%d", *width, *height), "-r", fmt.Sprint(*fps), "-i", "-",
		"-an", "-c:v", "libx264", "-profile:v", "baseline", "-pix_fmt", "yuv420p", "-preset", "medium",
		"-g", fmt.Sprint(*fps), "-keyint_min", fmt.Sprint(*fps), "-sc_threshold", "0", "-bf", "0",
		"-b:v", *bitrate, "-maxrate", *bitrate, "-bufsize", *bitrate,
		"-x264-params", "aud=1:repeat-headers=1",
		"-f", "h264", *out)
	ffmpeg.Stderr = os.Stderr
	input, err := ffmpeg.StdinPipe()
	if err != nil {
		fatal(err)
	}
	if err := ffmpeg.Start(); err != nil {
		fatal(fmt.Errorf("starting ffmpeg: %w", err))
	}

	scene := newScene(*width, *height, *fps, pictures)
	frame := make([]byte, *width**height*3)
	for index := range frames {
		scene.render(frame, index)
		drawBarcode(frame, *width, index)
		if _, err := input.Write(frame); err != nil {
			fatal(fmt.Errorf("writing frame %d to ffmpeg: %w", index, err))
		}
	}
	input.Close()
	if err := ffmpeg.Wait(); err != nil {
		fatal(fmt.Errorf("ffmpeg: %w", err))
	}
	info, err := os.Stat(*out)
	if err != nil {
		fatal(err)
	}
	fmt.Printf("%s: %d frames, %dx%d at %d frames/s, %.1f MB\n", *out, frames, *width, *height, *fps, float64(info.Size())/(1024*1024))
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}

func loadImages(pattern string) ([]image.Image, error) {
	paths, err := filepath.Glob(pattern)
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("no file matches %s", pattern)
	}
	sort.Strings(paths)
	pictures := make([]image.Image, 0, len(paths))
	for _, path := range paths {
		file, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		picture, _, err := image.Decode(file)
		file.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		pictures = append(pictures, picture)
	}
	return pictures, nil
}

// shape is an object that moves across the scene and bounces off its edges.
type shape struct {
	x, y, dx, dy  float64 // position of the centre and movement per frame
	halfW, halfH  int
	red, green, b uint8
	round         bool
}

// scene draws the frames: a background, which is either generated or one of
// the given pictures, and moving shapes on top of it so that consecutive
// frames differ as they do in a camera stream.
type scene struct {
	width, height, fps int
	texture            []uint8  // static fine detail of the generated background
	backgrounds        [][]byte // the pictures, scaled to the frame, as RGB
	shapes             []shape
}

func newScene(width, height, fps int, pictures []image.Image) *scene {
	s := &scene{width: width, height: height, fps: fps}
	seed := uint32(12345)
	next := func() uint32 {
		seed = seed*1664525 + 1013904223
		return seed >> 8
	}
	s.texture = make([]uint8, width*height)
	for index := range s.texture {
		s.texture[index] = uint8(next() % 24)
	}
	for _, picture := range pictures {
		s.backgrounds = append(s.backgrounds, scaleToFrame(picture, width, height))
	}
	for index := range 8 {
		s.shapes = append(s.shapes, shape{
			x: float64(next() % uint32(width)), y: float64(next() % uint32(height)),
			dx: float64(int(next()%13) - 6), dy: float64(int(next()%9) - 4),
			halfW: 30 + int(next()%60), halfH: 30 + int(next()%60),
			red: uint8(next()), green: uint8(next()), b: uint8(next()),
			round: index%2 == 0,
		})
		if s.shapes[index].dx == 0 {
			s.shapes[index].dx = 3
		}
		if s.shapes[index].dy == 0 {
			s.shapes[index].dy = 2
		}
	}
	return s
}

// scaleToFrame scales a picture to cover the frame, cropping what exceeds it,
// with nearest-neighbour sampling.
func scaleToFrame(picture image.Image, width, height int) []byte {
	bounds := picture.Bounds()
	scale := max(float64(width)/float64(bounds.Dx()), float64(height)/float64(bounds.Dy()))
	offsetX := (float64(bounds.Dx()) - float64(width)/scale) / 2
	offsetY := (float64(bounds.Dy()) - float64(height)/scale) / 2
	pixels := make([]byte, width*height*3)
	for y := range height {
		sourceY := bounds.Min.Y + min(int(offsetY+float64(y)/scale), bounds.Dy()-1)
		for x := range width {
			sourceX := bounds.Min.X + min(int(offsetX+float64(x)/scale), bounds.Dx()-1)
			pixel := color.RGBAModel.Convert(picture.At(sourceX, sourceY)).(color.RGBA)
			offset := (y*width + x) * 3
			pixels[offset], pixels[offset+1], pixels[offset+2] = pixel.R, pixel.G, pixel.B
		}
	}
	return pixels
}

func (s *scene) render(frame []byte, index int) {
	if len(s.backgrounds) > 0 {
		// one picture per second
		copy(frame, s.backgrounds[(index/s.fps)%len(s.backgrounds)])
	} else {
		// a gradient that drifts slowly, with a static texture
		for y := range s.height {
			for x := range s.width {
				detail := s.texture[y*s.width+x]
				offset := (y*s.width + x) * 3
				frame[offset] = uint8((x+index)*200/s.width) + detail
				frame[offset+1] = uint8(y*200/s.height) + detail
				frame[offset+2] = uint8((x+y+2*index)%200) + detail
			}
		}
	}
	for _, sh := range s.shapes {
		// position after `index` frames, reflected at the edges
		centreX := bounce(sh.x+sh.dx*float64(index), float64(s.width))
		centreY := bounce(sh.y+sh.dy*float64(index), float64(s.height))
		for y := max(centreY-sh.halfH, 0); y < min(centreY+sh.halfH, s.height); y++ {
			for x := max(centreX-sh.halfW, 0); x < min(centreX+sh.halfW, s.width); x++ {
				if sh.round {
					nx := float64(x-centreX) / float64(sh.halfW)
					ny := float64(y-centreY) / float64(sh.halfH)
					if nx*nx+ny*ny > 1 {
						continue
					}
				}
				offset := (y*s.width + x) * 3
				frame[offset], frame[offset+1], frame[offset+2] = sh.red, sh.green, sh.b
			}
		}
	}
}

// bounce folds a position that grows without limit into [0, size).
func bounce(position, size float64) int {
	period := 2 * size
	folded := position - period*float64(int(position/period))
	if folded < 0 {
		folded += period
	}
	if folded >= size {
		folded = period - folded - 1
	}
	return int(folded)
}

func drawBarcode(frame []byte, width, index int) {
	for row := range 2 {
		for bit := range barcodeBits {
			white := index>>(barcodeBits-1-bit)&1 == 1
			if row == 1 {
				white = !white
			}
			value := uint8(0)
			if white {
				value = 255
			}
			for y := barcodeTop + row*barcodeSquare; y < barcodeTop+(row+1)*barcodeSquare; y++ {
				for x := barcodeLeft + bit*barcodeSquare; x < barcodeLeft+(bit+1)*barcodeSquare; x++ {
					offset := (y*width + x) * 3
					frame[offset], frame[offset+1], frame[offset+2] = value, value, value
				}
			}
		}
	}
}
