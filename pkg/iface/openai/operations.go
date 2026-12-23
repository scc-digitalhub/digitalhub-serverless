// SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
// SPDX-License-Identifier: Apache-2.0

package openai

import (
	"net/http"
	"strings"
)

// operation is an endpoint the gateway recognises. Recognising one decides
// only what telemetry is produced: every request is relayed, known or not.
type operation struct {
	// suffix is the end of the path, so that /v1/chat/completions and
	// /openai/v1/chat/completions are the same operation.
	suffix string
	// name is gen_ai.operation.name: the value of the semantic conventions
	// where they have one, else the suffix.
	name   string
	method string
	// bodies says whether the bodies carry something to read: a model, a
	// usage.
	bodies bool
}

// The operations, the longer suffixes first: /chat/completions also ends
// with /completions.
var operations = []operation{
	{suffix: "/chat/completions", name: "chat", method: http.MethodPost, bodies: true},
	{suffix: "/audio/transcriptions", name: "audio/transcriptions", method: http.MethodPost, bodies: true},
	{suffix: "/audio/translations", name: "audio/translations", method: http.MethodPost, bodies: true},
	{suffix: "/images/generations", name: "images/generations", method: http.MethodPost, bodies: true},
	{suffix: "/images/edits", name: "images/edits", method: http.MethodPost, bodies: true},
	{suffix: "/audio/speech", name: "audio/speech", method: http.MethodPost, bodies: true},
	{suffix: "/completions", name: "text_completion", method: http.MethodPost, bodies: true},
	{suffix: "/embeddings", name: "embeddings", method: http.MethodPost, bodies: true},
	{suffix: "/moderations", name: "moderations", method: http.MethodPost, bodies: true},
	{suffix: "/responses", name: "responses", method: http.MethodPost, bodies: true},
	{suffix: "/realtime", name: "realtime", method: http.MethodGet},
	// extensions of the engines
	{suffix: "/classify", name: "classify", method: http.MethodPost, bodies: true},
	{suffix: "/pooling", name: "pooling", method: http.MethodPost, bodies: true},
	{suffix: "/rerank", name: "rerank", method: http.MethodPost, bodies: true},
	{suffix: "/score", name: "score", method: http.MethodPost, bodies: true},
}

// recognise returns the operation of a request, or nil for one that is
// relayed as plain HTTP: /models, /files, the native API of an engine, an
// endpoint that did not exist when this was written.
func recognise(method, path string) *operation {
	path = strings.TrimSuffix(path, "/")
	for index := range operations {
		candidate := &operations[index]
		if candidate.method == method && strings.HasSuffix(path, candidate.suffix) {
			return candidate
		}
	}
	return nil
}
