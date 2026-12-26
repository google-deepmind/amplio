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
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"amplio/internal/llm"
)

// The far side fits a request's images to its model's limits only once it has
// decoded the whole body, and the history resends every image it ever viewed,
// so a client sending them all ships many times what the model sees and, past
// maxRequestBody, gets a 413. So the client asks for the limits (POST /limits)
// and fits the images itself, as a local provider does.

// limitsTimeout bounds asking for the limits, which the request waits on, once
// the bridge is ready. The far side answers from memory, or by asking its own
// far side.
const limitsTimeout = 15 * time.Second

var _ llm.ImageLimiter = (*provider)(nil)

// ImageLimits are the limits each request's images are fitted to: what the far
// side reported, or the budget (imageBudget) if it serves no /limits. The far
// side is asked once, on the first request with an image, and its answer (a 404
// included) is kept for the provider's life. A failure is not kept, so the next
// request asks again; meanwhile the limits are the budget, which is always safe
// to send. Concurrent first requests may each ask; the answers are the same.
func (p *provider) ImageLimits(ctx context.Context) (llm.ImageLimits, error) {
	if lim := p.limits.Load(); lim != nil {
		return *lim, nil
	}
	lim, keep, err := p.fetchLimits(ctx)
	if keep {
		p.limits.Store(&lim)
	}
	return lim, err
}

// fetchLimits asks the far side for its image limits. keep is set for an
// answer that holds for the provider's life: a 200 that decodes, or a status
// saying /limits is not served. Anything else, a transport failure included,
// may be passing.
func (p *provider) fetchLimits(ctx context.Context) (lim llm.ImageLimits, keep bool, err error) {
	fallback := llm.ImageLimits{MaxTotalBytes: cmp.Or(p.budget, imageBudget)}
	body, err := json.Marshal(wireLimitsRequest{Model: p.model})
	if err != nil {
		return fallback, false, err
	}
	resp, err := p.tr.probe(ctx, "/limits", body, cmp.Or(p.probeTimeout, limitsTimeout))
	if err != nil {
		return fallback, false, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return fallback, true, nil // a bridge from before /limits, or one that knows none
	default:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fallback, false, fmt.Errorf("bridge %s: /limits: HTTP %d: %s",
			p.tr.describe(), resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var w wireLimitsResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxLine)).Decode(&w); err != nil {
		return fallback, false, fmt.Errorf("bridge %s: /limits: %w", p.tr.describe(), err)
	}
	if w.ImageLimits == nil {
		return fallback, true, nil
	}
	return w.ImageLimits.toLLM(), true, nil
}

// fitImages returns req with the images that would break the far side's
// limits replaced by notes (llm.FitImages). The cut depends only on the
// history, as on the far side, so prompt caching is unaffected.
func (p *provider) fitImages(ctx context.Context, req llm.Request) llm.Request {
	if !slices.ContainsFunc(req.Messages, func(m llm.Message) bool { return len(m.Attachments) > 0 }) {
		return req
	}
	lim, err := p.ImageLimits(ctx)
	if err != nil {
		slog.Warn("bridge: could not learn the far side's image limits; fitting images to the default budget",
			"bridge", p.tr.describe(), "model", p.model, "budget", lim.MaxTotalBytes, "error", err)
	}
	msgs := req.Messages
	if p.noWebP {
		// Fit what is sent: the PNG that replaces a WebP is larger.
		msgs = llm.WithoutWebP(msgs)
	}
	msgs, omitted := llm.FitImages(msgs, lim)
	if omitted > 0 {
		slog.Info("bridge: omitted images to fit the far side's limits",
			"bridge", p.tr.describe(), "model", p.model, "session", req.SessionID, "omitted", omitted)
	}
	req.Messages = msgs
	return req
}
