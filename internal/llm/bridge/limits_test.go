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

package bridge

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HugoSmits86/nativewebp"

	"amplio/internal/llm"
)

// limitedProvider is a fake whose backend has image limits, as the Claude and
// Gemini providers do.
type limitedProvider struct {
	*fakeProvider
	lim llm.ImageLimits
	err error
}

func (l *limitedProvider) ImageLimits(context.Context) (llm.ImageLimits, error) { return l.lim, l.err }

func okProvider() *fakeProvider {
	return &fakeProvider{final: &llm.Response{Content: "ok", StopReason: "end_turn"}}
}

// farSide is a bridge server for one provider that counts /limits requests and
// records the size of each /generate body. Without limits it serves no
// /limits, like a bridge or an amplio from before it.
type farSide struct {
	url string

	mu            sync.Mutex
	limitsHandles []string // the handle of each /limits request
	bodies        []int64  // the size of each /generate body
}

func serveFarSide(t *testing.T, provider llm.Provider, limits bool) *farSide {
	t.Helper()
	f := &farSide{}
	resolve := func(ctx context.Context, handle string) (llm.Provider, error) { return provider, nil }
	mux := http.NewServeMux()
	mux.HandleFunc("POST /generate", GenerateHandler(resolve))
	if limits {
		mux.HandleFunc("POST /limits", LimitsHandler(resolve))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		switch r.URL.Path {
		case "/limits":
			var req wireLimitsRequest
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &req)
			r.Body = io.NopCloser(strings.NewReader(string(b)))
			f.limitsHandles = append(f.limitsHandles, req.Model)
		case "/generate":
			f.bodies = append(f.bodies, r.ContentLength)
		}
		f.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

func (f *farSide) limitsCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.limitsHandles)
}

func (f *farSide) lastBody() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[len(f.bodies)-1]
}

func dial(t *testing.T, endpoint, handle string) *provider {
	t.Helper()
	p, err := NewBridge(handle, 4096, url.Values{"url": {endpoint}}, nil)
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}
	return p.(*provider)
}

// imageHistory is a request whose n turns each carry one distinct image of
// size base64 bytes, oldest first.
func imageHistory(n, size int) llm.Request {
	var msgs []llm.Message
	for i := range n {
		msgs = append(msgs, llm.Message{Role: llm.RoleUser, Content: fmt.Sprintf("image %d", i),
			Attachments: []llm.Attachment{{MimeType: "image/png", Base64Data: strings.Repeat(string(rune('A'+i%26)), size)}}})
	}
	return llm.Request{Messages: msgs}
}

func imageBytes(msgs []llm.Message) (count, total int) {
	for _, m := range msgs {
		for _, a := range m.Attachments {
			count, total = count+1, total+len(a.Base64Data)
		}
	}
	return count, total
}

func wireBodySize(t *testing.T, p *provider, req llm.Request) int64 {
	t.Helper()
	b, err := json.Marshal(p.toWire(req))
	if err != nil {
		t.Fatal(err)
	}
	return int64(len(b))
}

func TestLimitsHandler(t *testing.T) {
	const budget = 50_000_000 // a test-sized imageBudget
	claude := llm.ImageLimits{MaxImages: 600, MaxImageBytes: 10 << 20, MaxTotalBytes: 20_000_000}
	tests := []struct {
		name       string
		provider   llm.Provider
		header     string
		wantStatus int
		want       *wireImageLimits
		wantBody   string
	}{
		{name: "model_with_limits", provider: &limitedProvider{lim: claude}, wantStatus: http.StatusOK,
			want: &wireImageLimits{MaxImages: 600, MaxImageBytes: 10 << 20, MaxTotalBytes: 20_000_000}},
		{
			// This server's body limit binds a model that would take more.
			name:     "total_exceeds_budget",
			provider: &limitedProvider{lim: llm.ImageLimits{MaxImages: 3000, MaxTotalBytes: 400_000_000}}, wantStatus: http.StatusOK,
			want: &wireImageLimits{MaxImages: 3000, MaxTotalBytes: budget},
		},
		{name: "model_without_limits", provider: okProvider(), wantStatus: http.StatusOK,
			want: &wireImageLimits{MaxTotalBytes: budget}},
		{name: "refused_handle", wantStatus: http.StatusForbidden, wantBody: "not in this server's menu"},
		{
			// A bridge provider that could not reach its own far side: not an
			// answer, so not a 404 the caller would keep.
			name:     "unlearnable_limits",
			provider: &limitedProvider{err: errors.New("bridge http://c: connection refused")}, wantStatus: http.StatusBadGateway,
			wantBody: "connection refused",
		},
		{name: "unsupported_protocol", provider: okProvider(), header: "2", wantStatus: http.StatusBadRequest,
			wantBody: "unsupported bridge protocol"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := limitsHandler(func(ctx context.Context, handle string) (llm.Provider, error) {
				if tt.provider == nil {
					return nil, fmt.Errorf("model %q is not in this server's menu", handle)
				}
				return tt.provider, nil
			}, budget)
			r := httptest.NewRequest(http.MethodPost, "/limits", strings.NewReader(`{"model":"vertex-claude:opus"}`))
			if tt.header != "" {
				r.Header.Set(protocolVersionHeader, tt.header)
			}
			w := httptest.NewRecorder()
			h(w, r)
			if w.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tt.wantStatus, w.Body)
			}
			if !strings.Contains(w.Body.String(), tt.wantBody) {
				t.Errorf("body = %q, want %q", w.Body, tt.wantBody)
			}
			if tt.want == nil {
				return
			}
			var got wireLimitsResponse
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode %q: %v", w.Body, err)
			}
			if got.Model != "vertex-claude:opus" || got.ImageLimits == nil || *got.ImageLimits != *tt.want {
				t.Errorf("got %s, want model vertex-claude:opus and image_limits %+v", w.Body, *tt.want)
			}
		})
	}

	// The served handler's budget is imageBudget.
	h := LimitsHandler(func(ctx context.Context, handle string) (llm.Provider, error) { return okProvider(), nil })
	w := httptest.NewRecorder()
	h(w, httptest.NewRequest(http.MethodPost, "/limits", strings.NewReader(`{"model":"m"}`)))
	if want := fmt.Sprintf(`"max_total_bytes":%d`, imageBudget); !strings.Contains(w.Body.String(), want) {
		t.Errorf("LimitsHandler answered %s, want %s", w.Body, want)
	}
}

// The reported failure, in miniature: an image-heavy history used to cross the
// bridge whole, and past the serving side's body limit the far side answered
// 413, so the session compacted instead of the model seeing its newest images.
// The far side here is an amplio from before /limits, whose body limit
// (maxRequestBody, scaled down with the client's budget) is the only one it has.
func TestBridge_ImageHistoryOverTheBodyLimitIsServed(t *testing.T) {
	const bodyLimit = 4 << 20
	fake := okProvider()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /generate", func(w http.ResponseWriter, r *http.Request) {
		var req wireRequest // generateHandler's decode and stream, with the smaller limit
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, bodyLimit)).Decode(&req); err != nil {
			badRequest(w, err)
			return
		}
		stream(w, r, fake, req, pingInterval)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	req := imageHistory(12, 500_000) // 6 MB of images
	p := dial(t, srv.URL, "vertex-claude:opus")
	p.budget = bodyLimit - bodyLimit/4 // as imageBudget is to maxRequestBody
	if size := wireBodySize(t, p, req); size <= bodyLimit {
		t.Fatalf("the history is %d bytes on the wire, want it over the %d limit", size, bodyLimit)
	}
	if _, err := p.Call(t.Context(), req); err != nil {
		t.Fatalf("Call: %v", err)
	}
	n, total := imageBytes(fake.got.Messages)
	if total > p.budget || n == 0 {
		t.Errorf("the far side got %d images, %d bytes; want some, at most %d bytes", n, total, p.budget)
	}
	if last := fake.got.Messages[len(fake.got.Messages)-1]; len(last.Attachments) != 1 {
		t.Error("the newest image was dropped")
	}
}

// With the far side's limits, the client sends what the model would see, not
// the whole history for the far side to cut down: the same cut, a smaller body.
func TestBridge_FitsImagesToTheFarSidesLimits(t *testing.T) {
	lim := llm.ImageLimits{MaxImages: 4, MaxImageBytes: 10_000, MaxTotalBytes: 50_000}
	backend := &limitedProvider{fakeProvider: okProvider(), lim: lim}
	far := serveFarSide(t, backend, true)
	p := dial(t, far.url, "vertex-claude:opus")

	req := imageHistory(10, 1000)
	req.Messages[2].Attachments[0].Base64Data = strings.Repeat("Z", 20_000) // over the per-image limit
	if _, err := p.Call(t.Context(), req); err != nil {
		t.Fatalf("Call: %v", err)
	}
	want, omitted := llm.FitImages(req.Messages, lim)
	if omitted < 6 {
		t.Fatalf("the test history needs most images cut, FitImages cut %d", omitted)
	}
	if !reflect.DeepEqual(backend.got.Messages, want) {
		t.Errorf("the far side got\n %#v\nwant FitImages's cut\n %#v", backend.got.Messages, want)
	}
	if len(backend.got.Messages[9].Attachments) != 1 {
		t.Error("the newest image was dropped")
	}
	if !strings.Contains(backend.got.Messages[0].Content, "older images are dropped") ||
		!strings.Contains(backend.got.Messages[2].Content, "over the model's limit of 10000 per image") {
		t.Errorf("dropped images were not replaced by notes: %q, %q",
			backend.got.Messages[0].Content, backend.got.Messages[2].Content)
	}
	fitted := wireBodySize(t, p, llm.Request{Messages: want})
	if got, whole := far.lastBody(), wireBodySize(t, p, req); got != fitted || got > whole-20_000 {
		t.Errorf("body = %d bytes, want the fitted request's %d, not the whole history's %d", got, fitted, whole)
	}
}

// A history within the limits crosses unchanged, and a request without images
// does not ask for them at all.
func TestBridge_SmallHistoryIsSentUnchanged(t *testing.T) {
	backend := &limitedProvider{fakeProvider: okProvider(),
		lim: llm.ImageLimits{MaxImages: 600, MaxImageBytes: 10 << 20, MaxTotalBytes: 20_000_000}}
	far := serveFarSide(t, backend, true)
	p := dial(t, far.url, "m")

	if _, err := p.Call(t.Context(), llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if n := far.limitsCalls(); n != 0 {
		t.Errorf("a request without images asked for the limits %d times", n)
	}
	req := imageHistory(3, 100)
	if _, err := p.Call(t.Context(), req); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if !reflect.DeepEqual(backend.got.Messages, req.Messages) {
		t.Errorf("messages differ:\n got %#v\nwant %#v", backend.got.Messages, req.Messages)
	}
	if got, want := far.lastBody(), wireBodySize(t, p, req); got != want {
		t.Errorf("body = %d bytes, want the unfitted %d", got, want)
	}
}

// A far side without /limits (a bridge or an amplio from before it) gets at
// most imageBudget of images, which is under every amplio's body limit.
func TestBridge_WithoutLimitsFitsToTheBudget(t *testing.T) {
	backend := okProvider()
	far := serveFarSide(t, backend, false)
	p := dial(t, far.url, "m")
	p.budget = 3000

	for range 3 {
		if _, err := p.Call(t.Context(), imageHistory(10, 1000)); err != nil {
			t.Fatalf("Call: %v", err)
		}
	}
	n, total := imageBytes(backend.got.Messages)
	if total > 3000 || n == 0 || len(backend.got.Messages[9].Attachments) != 1 {
		t.Errorf("the far side got %d images, %d bytes; want the newest, at most 3000 bytes", n, total)
	}
	if got := far.limitsCalls(); got != 1 {
		t.Errorf("asked for the limits %d times, want once: a 404 is kept", got)
	}
	if lim, err := p.ImageLimits(t.Context()); err != nil || lim != (llm.ImageLimits{MaxTotalBytes: 3000}) {
		t.Errorf("ImageLimits = %+v, %v; want the budget", lim, err)
	}
}

// The limits are asked for once per provider, with the handle /generate is
// sent, and Stream uses them as Call does.
func TestBridge_AsksForLimitsOncePerProvider(t *testing.T) {
	backend := &limitedProvider{fakeProvider: okProvider(), lim: llm.ImageLimits{MaxImages: 2}}
	far := serveFarSide(t, backend, true)
	p, err := NewBridge("vertex-claude:opus", 4096, url.Values{"url": {far.url}}, url.Values{"cache_ttl": {"1h"}})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := p.Call(t.Context(), imageHistory(5, 10)); err != nil {
			t.Fatalf("Call: %v", err)
		}
	}
	st, err := p.Stream(t.Context(), imageHistory(5, 10))
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if _, err := drain(t, st); err != nil {
		t.Fatalf("Stream: %v", err)
	}
	want, _ := llm.FitImages(imageHistory(5, 10).Messages, backend.lim)
	if !reflect.DeepEqual(backend.got.Messages, want) {
		t.Errorf("Stream sent\n %#v\nwant FitImages's cut\n %#v", backend.got.Messages, want)
	}
	if got := far.limitsHandles; !reflect.DeepEqual(got, []string{"vertex-claude:opus?cache_ttl=1h"}) {
		t.Errorf("/limits handles = %q, want one, the /generate handle", got)
	}
	// Another provider, which may name another model, asks for its own.
	if _, err := dial(t, far.url, "m").Call(t.Context(), imageHistory(5, 10)); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if got := far.limitsCalls(); got != 2 {
		t.Errorf("asked %d times by two providers, want 2", got)
	}
}

// scriptedLimits is a transport whose /limits probe gives each answer in turn
// (the last repeats) and whose /generate succeeds, recording what it was sent.
type scriptedLimits struct {
	mu        sync.Mutex
	answers   []limitsAnswer
	asked     int
	generated []wireRequest
}

// limitsAnswer is a transport error, or else a status and body.
type limitsAnswer struct {
	err    error
	status int
	body   string
}

func (s *scriptedLimits) probe(_ context.Context, path string, _ []byte, _ time.Duration) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if path != "/limits" {
		return nil, fmt.Errorf("probed %s", path)
	}
	s.asked++
	a := s.answers[min(s.asked, len(s.answers))-1]
	if a.err != nil {
		return nil, a.err
	}
	return &http.Response{StatusCode: a.status, Body: io.NopCloser(strings.NewReader(a.body))}, nil
}

func (s *scriptedLimits) post(_ context.Context, path string, body []byte) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if path != "/generate" {
		return nil, fmt.Errorf("posted %s; /limits is only probed", path)
	}
	var req wireRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	s.generated = append(s.generated, req)
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(finalOK))}, nil
}

func (s *scriptedLimits) describe() string { return "scripted" }

// A failure to learn the limits is not kept: the request goes out fitted to the
// budget, and the next one asks again.
func TestBridge_UnlearnedLimitsAreAskedAgain(t *testing.T) {
	tr := &scriptedLimits{answers: []limitsAnswer{
		{err: errors.New("dial tcp: connection refused")},
		{status: http.StatusServiceUnavailable, body: "upstream connect error"},
		{status: http.StatusOK, body: `{"model":"m","image_limits":{"max_images":1}}`},
	}}
	p := &provider{tr: tr, model: "m", budget: 5000}

	lim, err := p.ImageLimits(t.Context())
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("ImageLimits error = %v, want the transport's", err)
	}
	if lim != (llm.ImageLimits{MaxTotalBytes: 5000}) {
		t.Errorf("ImageLimits = %+v, want the budget while unlearned", lim)
	}
	req := imageHistory(10, 1000)
	fitted := func(lim llm.ImageLimits) int {
		msgs, _ := llm.FitImages(req.Messages, lim)
		n, _ := imageBytes(msgs)
		return n
	}
	budget, learned := fitted(llm.ImageLimits{MaxTotalBytes: 5000}), fitted(llm.ImageLimits{MaxImages: 1})
	if budget == learned {
		t.Fatal("the budget and the learned limits must cut differently to tell them apart")
	}
	for i, want := range []int{budget, learned, learned} { // a 503, then the answer, then kept
		if _, err := p.Call(t.Context(), req); err != nil {
			t.Fatalf("Call %d: %v", i, err)
		}
		n := 0
		for _, m := range tr.generated[i].Messages {
			n += len(m.Attachments)
		}
		if n != want {
			t.Errorf("request %d sent %d images, want %d", i, n, want)
		}
	}
	if tr.asked != 3 {
		t.Errorf("asked for the limits %d times, want 3: twice unanswered, then kept", tr.asked)
	}
}

// A bridge provider is an ImageLimiter too, so an amplio lending a bridged
// model passes on the limits of the model at the end of the chain.
func TestBridge_ChainForwardsLimits(t *testing.T) {
	lim := llm.ImageLimits{MaxImages: 3, MaxImageBytes: 5000, MaxTotalBytes: 20_000}
	backend := &limitedProvider{fakeProvider: okProvider(), lim: lim}
	far := serveFarSide(t, backend, true)
	mid := serveFarSide(t, dial(t, far.url, "vertex-claude:opus"), true)
	p := dial(t, mid.url, "opus")

	if got, err := p.ImageLimits(t.Context()); err != nil || got != lim {
		t.Errorf("ImageLimits = %+v, %v; want the far model's %+v", got, err, lim)
	}
	req := imageHistory(8, 1000)
	if _, err := p.Call(t.Context(), req); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if want, _ := llm.FitImages(req.Messages, lim); !reflect.DeepEqual(backend.got.Messages, want) {
		t.Errorf("the far model got\n %#v\nwant FitImages's cut\n %#v", backend.got.Messages, want)
	}
	if got, whole := mid.lastBody(), wireBodySize(t, p, req); got > whole-5000 {
		t.Errorf("the middle bridge got %d bytes, want the 5 dropped images less than the whole history's %d", got, whole)
	}

	// A middle bridge that cannot reach its far side has no answer to give, so
	// the caller fits to the budget and asks again next time.
	broken := serveFarSide(t, dial(t, "http://127.0.0.1:1", "vertex-claude:opus"), true)
	p = dial(t, broken.url, "opus")
	for range 2 {
		got, err := p.ImageLimits(t.Context())
		if err == nil || !strings.Contains(err.Error(), "HTTP 502") || got != (llm.ImageLimits{MaxTotalBytes: imageBudget}) {
			t.Errorf("ImageLimits = %+v, %v; want the budget and the 502", got, err)
		}
	}
	if n := broken.limitsCalls(); n != 2 {
		t.Errorf("asked a failing bridge %d times, want 2: a 502 is not kept", n)
	}
}

// With webp=false the far side gets PNG, which is larger than the WebP it
// replaces, so the images are fitted once, as they are sent: fitting the WebP
// sizes first could keep an image the PNG then breaks, losing the one before it.
func TestBridge_FitsConvertedImagesAsSent(t *testing.T) {
	stripes := image.NewNRGBA(image.Rect(0, 0, 256, 256))
	for y := range 256 {
		for x := range 256 {
			if (x/3+y/5)%4 == 0 {
				stripes.Set(x, y, color.NRGBA{20, 30, 40, 255})
			}
		}
	}
	var buf bytes.Buffer
	if err := nativewebp.Encode(&buf, stripes, nil); err != nil {
		t.Fatalf("encode webp: %v", err)
	}
	webp := llm.Attachment{MimeType: "image/webp", Base64Data: base64.StdEncoding.EncodeToString(buf.Bytes())}
	buf.Reset()
	if err := png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	small := llm.Attachment{MimeType: "image/png", Base64Data: base64.StdEncoding.EncodeToString(buf.Bytes())}
	asPNG := len(llm.WithoutWebP([]llm.Message{{Attachments: []llm.Attachment{webp}}})[0].Attachments[0].Base64Data)
	if asPNG <= len(webp.Base64Data) || len(small.Base64Data) >= len(webp.Base64Data) {
		t.Fatalf("the test needs small PNG < WebP < its PNG: %d, %d, %d bytes", len(small.Base64Data), len(webp.Base64Data), asPNG)
	}
	history := func(atts ...llm.Attachment) []llm.Message {
		var msgs []llm.Message
		for i, a := range atts {
			msgs = append(msgs, llm.Message{Role: llm.RoleUser, Content: fmt.Sprintf("image %d", i), Attachments: []llm.Attachment{a}})
		}
		return msgs
	}

	for _, tc := range []struct {
		name string
		msgs []llm.Message
		lim  llm.ImageLimits
		kept []int // the messages whose image is sent
	}{
		{
			// As WebP all 8 fit but the last; as PNG 2 fit at a time.
			name: "total_bytes", msgs: history(webp, webp, webp, webp, webp, webp, webp, webp),
			lim: llm.ImageLimits{MaxTotalBytes: 2 * asPNG}, kept: []int{6, 7},
		},
		{
			// The newer image fits as WebP but not as PNG, so the older one stays.
			name: "max_images_1", msgs: history(small, webp),
			lim: llm.ImageLimits{MaxImages: 1, MaxImageBytes: (len(webp.Base64Data) + asPNG) / 2}, kept: []int{0},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &limitedProvider{fakeProvider: okProvider(), lim: tc.lim}
			far := serveFarSide(t, backend, true)
			p, err := NewBridge("m", 4096, url.Values{"url": {far.url}, "webp": {"false"}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := p.Call(t.Context(), llm.Request{Messages: tc.msgs}); err != nil {
				t.Fatalf("Call: %v", err)
			}
			var kept []int
			for i, m := range backend.got.Messages {
				for _, a := range m.Attachments {
					kept = append(kept, i)
					if a.MimeType != "image/png" {
						t.Errorf("message %d sent %s, want image/png", i, a.MimeType)
					}
				}
			}
			if !reflect.DeepEqual(kept, tc.kept) {
				t.Errorf("images sent from messages %v, want %v", kept, tc.kept)
			}
		})
	}
}

// The /limits probe is optional, so its failure must not cost anything else.
// The subprocess transport restarts its bridge when a request cannot reach it,
// which is right for /generate and wrong for a probe: the restart would kill
// the bridge other sessions are streaming from.
func TestSubprocess_FailedLimitsProbeLeavesOtherStreamsAlone(t *testing.T) {
	p, err := NewSubprocess("limits-drop", 1000, mustArgs("bin="+bridgeBin), url.Values{"limits": {"drop"}})
	if err != nil {
		t.Fatal(err)
	}
	gate := filepath.Join(t.TempDir(), "gate")
	st, err := p.Stream(t.Context(), userReq("__HOLD__:"+gate))
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer st.Close()
	if !st.Next() {
		t.Fatalf("no first delta: %v", st.Err())
	}
	text := st.Event().DeltaText

	img := llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "look",
		Attachments: []llm.Attachment{{MimeType: "image/png", Base64Data: "iVBOR"}}}}}
	if resp, err := p.Call(t.Context(), img); err != nil || resp.Content != "echo: look" {
		t.Fatalf("image request = %v, %v; want it served under the fallback budget", resp, err)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for st.Next() {
		text += st.Event().DeltaText
	}
	if err := st.Err(); err != nil || text != "echo: __HOLD__:"+gate {
		t.Errorf("the open stream ended with %q, %v; want it whole", text, err)
	}
}

// The probe's deadline is for the request, not for a subprocess's cold start,
// which the transport allows far longer.
func TestSubprocess_LimitsProbeDeadlineExcludesColdStart(t *testing.T) {
	p, err := NewSubprocess("limits-cold", 1000, mustArgs("bin="+bridgeBin),
		url.Values{"limits": {"serve"}, "startup_delay": {"600ms"}})
	if err != nil {
		t.Fatal(err)
	}
	p.(*provider).probeTimeout = 200 * time.Millisecond
	if lim, err := p.(*provider).ImageLimits(t.Context()); err != nil || lim != (llm.ImageLimits{MaxImages: 1}) {
		t.Errorf("ImageLimits after a cold start = %+v, %v; want the bridge's max_images=1", lim, err)
	}
}

// A far side that never answers /limits holds a request up for the probe's
// timeout at most, and no longer than the caller allows.
func TestBridge_LimitsProbeIsBounded(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select { // a far side that answers nothing for seconds
		case <-release:
		case <-time.After(3 * time.Second):
		}
	}))
	defer srv.Close()
	defer close(release)

	for _, tc := range []struct {
		name         string
		probeTimeout time.Duration
		callerWait   time.Duration
	}{
		{name: "probe_timeout", probeTimeout: 100 * time.Millisecond},
		{name: "caller_deadline", callerWait: 100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := dial(t, srv.URL, "m")
			p.probeTimeout = tc.probeTimeout
			ctx := t.Context()
			if tc.callerWait > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.callerWait)
				defer cancel()
			}
			start := time.Now()
			lim, err := p.ImageLimits(ctx)
			if err == nil || lim != (llm.ImageLimits{MaxTotalBytes: imageBudget}) {
				t.Errorf("ImageLimits = %+v, %v; want the budget and an error", lim, err)
			}
			if d := time.Since(start); d > 2*time.Second {
				t.Errorf("the probe took %s, want about 100ms", d)
			}
		})
	}
}
