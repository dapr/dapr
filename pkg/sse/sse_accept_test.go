/*
Copyright 2025 The Dapr Authors
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at
    http://www.apache.org/licenses/LICENSE-2.0
Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package sse

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsSSEHttpRequestAcceptMediaRanges(t *testing.T) {
	tests := []struct {
		name   string
		accept string
		want   bool
	}{
		{"bare event stream", "text/event-stream", true},
		{"event stream with wildcard fallback", "text/event-stream, */*", true},
		{"event stream after other types", "application/json, text/event-stream", true},
		{"event stream with quality value", "text/event-stream;q=0.9, */*;q=0.1", true},
		{"case insensitive", "Text/Event-Stream", true},
		{"json only", "application/json", false},
		{"wildcard only", "*/*", false},
		{"event stream refused", "text/event-stream;q=0, */*", false},
		{"event stream with charset parameter", "text/event-stream; charset=utf-8", true},
		{"empty", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &http.Request{Header: http.Header{}}
			if tt.accept != "" {
				r.Header.Set("Accept", tt.accept)
			}
			assert.Equal(t, tt.want, IsSSEHttpRequest(r))
		})
	}

	t.Run("event stream in second Accept header line", func(t *testing.T) {
		r := &http.Request{Header: http.Header{}}
		r.Header.Add("Accept", "application/json")
		r.Header.Add("Accept", "text/event-stream")
		assert.True(t, IsSSEHttpRequest(r))
	})
}
