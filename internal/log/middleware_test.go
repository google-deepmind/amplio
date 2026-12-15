// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package log

import (
	"bufio"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type fakeHijacker struct {
	http.ResponseWriter
	hijacked bool
}

func (f *fakeHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	f.hijacked = true
	return nil, nil, nil
}

type fakeDeadlineWriter struct {
	http.ResponseWriter
	writeDeadline time.Time
	called        bool
}

func (f *fakeDeadlineWriter) SetWriteDeadline(d time.Time) error {
	f.writeDeadline = d
	f.called = true
	return nil
}

func TestHTTPMiddlewareHijack(t *testing.T) {
	fh := &fakeHijacker{ResponseWriter: httptest.NewRecorder()}
	h := HTTPMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Fatal("wrapped writer does not implement http.Hijacker")
		}
		if _, _, err := hj.Hijack(); err != nil {
			t.Fatalf("Hijack: %v", err)
		}
	}))
	h.ServeHTTP(fh, httptest.NewRequest(http.MethodGet, "/api/voice/live", nil))
	if !fh.hijacked {
		t.Error("expected underlying Hijack to be called")
	}
}

func TestHTTPMiddlewareUnwrapResponseController(t *testing.T) {
	fw := &fakeDeadlineWriter{ResponseWriter: httptest.NewRecorder()}
	want := time.Now().Add(15 * time.Second).Truncate(time.Second)
	var setErr error
	h := HTTPMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		setErr = http.NewResponseController(w).SetWriteDeadline(want)
	}))
	h.ServeHTTP(fw, httptest.NewRequest(http.MethodGet, "/api/stream", nil))
	if setErr != nil {
		t.Fatalf("SetWriteDeadline through HTTPMiddleware failed: %v", setErr)
	}
	if !fw.called || !fw.writeDeadline.Equal(want) {
		t.Errorf("underlying SetWriteDeadline called=%v deadline=%v, want true / %v", fw.called, fw.writeDeadline, want)
	}
}
