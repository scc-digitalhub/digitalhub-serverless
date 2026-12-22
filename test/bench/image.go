// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
)

// imageSize measures a local container image: its size on disk and the size
// of its gzip-compressed export, which approximates what a pull transfers.
// Pull time is not measured: it depends on the network and the registry, and
// measuring it would mean removing the image from the local store.
func (r *runner) imageSize(which string) ScenarioResult {
	reference := r.images[which]
	result := ScenarioResult{
		Name:        "image-size-" + which,
		Description: fmt.Sprintf("size of the %s image %s: on disk, and gzip-compressed as exported by docker save", which, reference),
	}
	out, err := exec.Command("docker", "image", "inspect", reference).Output()
	if err != nil {
		result.Error = fmt.Sprintf("docker image inspect %s: %v", reference, err)
		return result
	}
	var inspected []struct {
		Size   int64 `json:"Size"`
		RootFS struct {
			Layers []string `json:"Layers"`
		} `json:"RootFS"`
	}
	if err := json.Unmarshal(out, &inspected); err != nil || len(inspected) == 0 {
		result.Error = fmt.Sprintf("unexpected output of docker image inspect: %v", err)
		return result
	}
	result.SizeMB = round(float64(inspected[0].Size)/(1024*1024), 1)
	result.Layers = len(inspected[0].RootFS.Layers)

	save := exec.Command("docker", "save", reference)
	exported, err := save.StdoutPipe()
	if err != nil {
		result.Error = err.Error()
		return result
	}
	if err := save.Start(); err != nil {
		result.Error = err.Error()
		return result
	}
	counter := &countingWriter{}
	compressor := gzip.NewWriter(counter)
	_, copyErr := io.Copy(compressor, exported)
	compressor.Close()
	if err := save.Wait(); err != nil || copyErr != nil {
		result.Error = fmt.Sprintf("docker save %s: %v %v", reference, err, copyErr)
		return result
	}
	result.CompressedSizeMB = round(float64(counter.bytes)/(1024*1024), 1)
	return result
}

type countingWriter struct{ bytes int64 }

func (w *countingWriter) Write(p []byte) (int, error) {
	w.bytes += int64(len(p))
	return len(p), nil
}
