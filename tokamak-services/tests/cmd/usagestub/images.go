package main

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// A dummy transparent 1x1 PNG; no remote URL, filesystem write or image fetch.
const syntheticPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aG1sAAAAASUVORK5CYII="

func (s *stub) images(w http.ResponseWriter, r *http.Request) {
	var req generationRequest
	var ok bool
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		var err error
		req, err = decodeImageForm(w, r)
		if err != nil {
			writeError(w, http.StatusBadRequest, false, "invalid bounded multipart request")
			return
		}
		ok = true
	} else {
		req, ok = decodeRequest(w, r, false)
	}
	if !ok {
		return
	}
	if req.Stream {
		// This minimal slice supports native JSON Images, not an invented Chat
		// SSE translation. Messages/Responses use their own native SSE below.
		writeError(w, http.StatusBadRequest, false, "image streaming is outside this synthetic stub slice")
		return
	}
	if !s.prepare(w, r, req, false) {
		return
	}
	count := req.N
	if count == 0 {
		count = s.config.ImageCount
	}
	if count < 1 || count > 10 {
		writeError(w, http.StatusBadRequest, false, "n must be between 1 and 10")
		return
	}
	c := s.usageFor(req.Model)
	data := make([]map[string]any, count)
	for i := range data {
		data[i] = map[string]any{"b64_json": syntheticPNG, "revised_prompt": "dummy synthetic image"}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"created": syntheticCreated, "data": data,
		"usage": map[string]any{
			"input_tokens": c.InputTokens, "output_tokens": c.OutputTokens,
			"total_tokens":         c.InputTokens + c.OutputTokens,
			"input_tokens_details": map[string]any{"text_tokens": c.InputTokens, "image_tokens": 0},
		},
	})
}

func decodeImageForm(w http.ResponseWriter, r *http.Request) (generationRequest, error) {
	var req generationRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	reader, err := r.MultipartReader()
	if err != nil {
		return req, err
	}
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			return req, nil
		}
		if err != nil {
			return req, err
		}
		name := part.FormName()
		if part.FileName() != "" || name != "model" && name != "n" && name != "stream" {
			_, err = io.Copy(io.Discard, part)
		} else {
			value, readErr := io.ReadAll(io.LimitReader(part, 1025))
			err = readErr
			if len(value) > 1024 {
				err = fmt.Errorf("synthetic form field exceeds 1024 bytes")
			}
			if err == nil {
				switch name {
				case "model":
					req.Model = string(value)
				case "n":
					req.N, err = strconv.Atoi(string(value))
				case "stream":
					req.Stream, err = strconv.ParseBool(string(value))
				}
			}
		}
		closeErr := part.Close()
		if err != nil {
			return req, err
		}
		if closeErr != nil {
			return req, closeErr
		}
	}
}
