package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mobile-next/mobilecli/types"
)

func makeSolidRGBA(w, h int, c color.NRGBA) flowImage {
	rgba := make([]byte, w*h*4)
	for i := 0; i < w*h; i++ {
		off := i * 4
		rgba[off] = c.R
		rgba[off+1] = c.G
		rgba[off+2] = c.B
		rgba[off+3] = c.A
	}
	return flowImage{Width: w, Height: h, RGBA: rgba}
}

func makeScrollableRGBA(w, h, yOffset int) flowImage {
	rgba := make([]byte, w*h*4)
	for y := 0; y < h; y++ {
		vy := y + yOffset
		v := byte(40 + ((vy*170)/(h+1))%170)
		// Unique non-periodic bright feature bands at fixed virtual rows
		if (vy >= 80 && vy < 96) || (vy >= 132 && vy < 142) {
			v = 245
		}
		for x := 0; x < w; x++ {
			off := (y*w + x) * 4
			rgba[off], rgba[off+1], rgba[off+2], rgba[off+3] = v, v, v, 255
		}
	}
	return flowImage{Width: w, Height: h, RGBA: rgba}
}

func encodeTestPNG(t *testing.T, img flowImage) []byte {
	t.Helper()
	dst := &image.RGBA{
		Pix:    img.RGBA,
		Stride: img.Width * 4,
		Rect:   image.Rect(0, 0, img.Width, img.Height),
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, dst); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestFlowImageCodecCropAndDiffs(t *testing.T) {
	base := makeScrollableRGBA(200, 400, 0)
	pngBytes := encodeTestPNG(t, base)
	decoded, err := decodeFlowImage(pngBytes)
	if err != nil || decoded.Width != 200 || decoded.Height != 400 {
		t.Fatalf("decodeFlowImage PNG = %dx%d, %v", decoded.Width, decoded.Height, err)
	}
	jpgBytes, err := encodeFlowJPEG(base, 85)
	if err != nil || len(jpgBytes) < 100 {
		t.Fatalf("encodeFlowJPEG failed: %v", err)
	}
	if decJ, err := decodeFlowImage(jpgBytes); err != nil || decJ.Width != 200 || decJ.Height != 400 {
		t.Fatalf("decodeFlowImage JPEG = %dx%d, %v", decJ.Width, decJ.Height, err)
	}

	small := resizeFlowImage(base, 100)
	if small.Height != 100 || small.Width != 50 {
		t.Fatalf("resizeFlowImage = %dx%d, want 50x100", small.Width, small.Height)
	}

	box := [4]float64{200, 300, 600, 700}
	crop, reg := cropFlowRegion(base, box)
	if crop.Width != 80 || crop.Height != 160 {
		t.Fatalf("crop = %dx%d, want 80x160", crop.Width, crop.Height)
	}
	mapped := mapFromCrop(normPt{X: 500, Y: 500}, reg)
	if mapped.X < 395 || mapped.X > 405 || mapped.Y < 495 || mapped.Y > 505 {
		t.Fatalf("mapFromCrop center = %+v, want ~400,500", mapped)
	}
	sx, sy := normToScreen(mapped, 393, 852)
	if sx < 150 || sx > 165 || sy < 420 || sy > 432 {
		t.Fatalf("normToScreen = %d,%d", sx, sy)
	}

	// patchChanged detects local change and ignores distant change
	a := makeSolidRGBA(120, 240, color.NRGBA{40, 40, 40, 255})
	b := makeSolidRGBA(120, 240, color.NRGBA{40, 40, 40, 255})
	if patchChanged(a, b, normPt{500, 500}, 0.08) {
		t.Fatal("identical frames reported patchChanged")
	}
	// Paint near (500, 500) -> pixel (60, 120)
	for y := 112; y < 128; y++ {
		for x := 52; x < 68; x++ {
			off := (y*120 + x) * 4
			b.RGBA[off], b.RGBA[off+1], b.RGBA[off+2] = 240, 240, 240
		}
	}
	if !patchChanged(a, b, normPt{500, 500}, 0.08) {
		t.Fatal("local patch change missed")
	}
	if patchChanged(a, b, normPt{100, 100}, 0.08) {
		t.Fatal("distant patch falsely reported changed")
	}

	// frameChanged ignores top status bar ticks, catches body change
	c := makeSolidRGBA(120, 240, color.NRGBA{40, 40, 40, 255})
	for y := 0; y < 10; y++ {
		for x := 0; x < 120; x++ {
			off := (y*120 + x) * 4
			c.RGBA[off] = 250
		}
	}
	if frameChanged(a, c) {
		t.Fatal("status-bar-only change triggered frameChanged")
	}
	if !frameChanged(a, makeSolidRGBA(120, 240, color.NRGBA{200, 200, 200, 255})) {
		t.Fatal("full-screen change missed by frameChanged")
	}

	// scrollMoved directional verification
	s0 := makeScrollableRGBA(120, 240, 0)
	sUp := makeScrollableRGBA(120, 240, 18)    // finger swiped up -> content shifted up
	sDown := makeScrollableRGBA(120, 240, -18) // finger swiped down -> content shifted down
	if !scrollMoved(s0, sUp, "up") {
		t.Fatal("scrollMoved failed to detect swipe up")
	}
	if scrollMoved(s0, s0, "up") {
		t.Fatal("scrollMoved falsely reported motion on static frame")
	}
	if scrollMoved(s0, sUp, "down") {
		t.Fatal("scrollMoved accepted wrong direction")
	}
	if !scrollMoved(s0, sDown, "down") {
		t.Fatal("scrollMoved failed to detect swipe down")
	}
}

func TestStepStreamParserIncremental1ByteChunks(t *testing.T) {
	payload := `{"steps":[{"action":"tap","ref":"@e1","label":"Say \"hello\" {ok}"},{"action":"fill","fields":[{"label":"Host","value_name":"url"}]}]}`
	var p stepStreamParser
	var got []json.RawMessage
	firstAt := -1
	for i := 0; i < len(payload); i++ {
		emitted := p.feed(payload[i : i+1])
		for _, st := range emitted {
			if firstAt < 0 {
				firstAt = i
			}
			got = append(got, st)
		}
	}
	if len(got) != 2 {
		t.Fatalf("got %d steps, want 2", len(got))
	}
	if firstAt >= strings.Index(payload, `"fill"`) {
		t.Fatalf("step 0 emitted at %d after step 1 started", firstAt)
	}
	var s0 flowStep
	if err := json.Unmarshal(got[0], &s0); err != nil || s0.Action != "tap" || s0.Ref != "@e1" {
		t.Fatalf("step 0 = %+v, err=%v", s0, err)
	}
}

func TestStreamAnthropicAndOpenAISSEAndRetry(t *testing.T) {
	// Anthropic SSE server
	anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		events := []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":500,"cache_read_input_tokens":320}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"tu_1","name":"iphone"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"steps\":[{\"action\":\"tap\","}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"ref\":\"@e2\"},{\"action\":\"done\"}]}"}}`,
			`{"type":"message_delta","usage":{"output_tokens":42}}`,
		}
		for _, e := range events {
			fmt.Fprintf(w, "data: %s\n\n", e)
		}
	}))
	defer anthSrv.Close()

	var streamed int
	res, err := streamAnthropic(context.Background(), anthSrv.Client(),
		flowProvider{Name: "anthropic", Kind: "anthropic", URL: anthSrv.URL, Model: "test-model", APIKey: "k"},
		map[string]any{"model": "test-model"}, true,
		func(raw json.RawMessage) error { streamed++; return nil })
	if err != nil {
		t.Fatalf("streamAnthropic err: %v", err)
	}
	if streamed != 2 || res.CacheReadTokens != 320 || res.ToolID != "tu_1" {
		t.Fatalf("streamAnthropic = streamed=%d cache=%d id=%q", streamed, res.CacheReadTokens, res.ToolID)
	}
	// Partial onStep error must preserve accumulated ToolArgs instead of returning empty string
	var seen int
	pres, perr := streamAnthropic(context.Background(), anthSrv.Client(),
		flowProvider{Name: "anthropic", Kind: "anthropic", URL: anthSrv.URL, Model: "test-model", APIKey: "k"},
		map[string]any{"model": "test-model"}, true,
		func(raw json.RawMessage) error {
			seen++
			if seen == 2 {
				return fmt.Errorf("step 2 failed")
			}
			return nil
		})
	if perr == nil || !strings.Contains(pres.ToolArgs, `"@e2"`) {
		t.Fatalf("partial stream error lost ToolArgs: err=%v args=%q", perr, pres.ToolArgs)
	}

	// OpenAI server: first call 429, second call non-streaming JSON fallback
	var calls atomic.Int32
	oaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(429)
			_, _ = w.Write([]byte("rate limited"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"call_1","function":{"name":"iphone","arguments":"{\"steps\":[{\"action\":\"done\"}]}"}}]}}]}`))
	}))
	defer oaiSrv.Close()

	var oaiSteps int
	ores, err := streamOpenAI(context.Background(), oaiSrv.Client(),
		flowProvider{Name: "openai", Kind: "openai", URL: oaiSrv.URL, Model: "test-model", APIKey: "k"},
		map[string]any{"model": "test-model"}, true,
		func(raw json.RawMessage) error { oaiSteps++; return nil })
	if err != nil || oaiSteps != 1 || ores.ToolID != "call_1" || calls.Load() != 2 {
		t.Fatalf("streamOpenAI = %+v, steps=%d, calls=%d, err=%v", ores, oaiSteps, calls.Load(), err)
	}
}

func clearFlowEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"IPH_FLOW_PROVIDER", "IPH_FLOW_MODEL", "IPH_FLOW_URL", "IPH_FLOW_API_KEY", "IPH_FLOW_EFFORT",
		"IPH_MODEL", "IPH_PROVIDER", "IPH_BASE_URL", "IPH_API_KEY",
		"DECISION_URL", "DECISION_MODEL", "DECISION_KEY",
		"ANTHROPIC_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY", "DEEPSEEK_API_KEY", "OPENAI_API_KEY", "OPENROUTER_API_KEY",
		"TYPESAFE_API_KEY", "TYPESAFE_URL",
	} {
		t.Setenv(k, "")
	}
}

func TestResolveFlowProviderAndEngine(t *testing.T) {
	clearFlowEnv(t)

	// Default with no LLM env -> Jev (preserves existing local decider default)
	if got := resolveFlowEngine(doOpts{goal: "x"}); got != "jev" {
		t.Fatalf("default engine = %q, want jev", got)
	}
	if got := resolveFlowEngine(doOpts{goal: "x", model: "m"}); got != "agent" {
		t.Fatalf("model flag engine = %q, want agent", got)
	}
	if got := resolveFlowEngine(doOpts{goal: "x", model: "m", engine: "jev"}); got != "jev" {
		t.Fatalf("explicit jev engine = %q, want jev", got)
	}

	// Missing model errors cleanly with help hint
	if _, err := resolveFlowProvider(doOpts{provider: "gemini"}); err == nil || !strings.Contains(err.Error(), "iph flow --help") {
		t.Fatalf("expected actionable missing-model error, got %v", err)
	}

	// Direct providers
	t.Setenv("GEMINI_API_KEY", "gk")
	p, err := resolveFlowProvider(doOpts{provider: "gemini", model: "m-fast"})
	if err != nil || p.Kind != "openai" || p.APIKey != "gk" || p.Model != "m-fast" {
		t.Fatalf("gemini provider = %+v, %v", p, err)
	}

	// Decoupled IPH_FLOW_* env + Ollama loopback without API key
	clearFlowEnv(t)
	t.Setenv("IPH_FLOW_URL", "http://127.0.0.1:11434/v1")
	t.Setenv("IPH_FLOW_MODEL", "local-vl")
	if got := resolveFlowEngine(doOpts{goal: "x"}); got != "agent" {
		t.Fatalf("IPH_FLOW_URL engine = %q, want agent", got)
	}
	p, err = resolveFlowProvider(doOpts{})
	if err != nil || p.URL != "http://127.0.0.1:11434/v1/chat/completions" || p.APIKey != "" {
		t.Fatalf("ollama provider = %+v, %v", p, err)
	}

	// Custom Anthropic gateway
	clearFlowEnv(t)
	t.Setenv("IPH_FLOW_URL", "https://gw.example/v1/messages")
	t.Setenv("IPH_FLOW_MODEL", "m-anth")
	t.Setenv("IPH_FLOW_API_KEY", "tok")
	p, err = resolveFlowProvider(doOpts{})
	if err != nil || p.Kind != "anthropic" || p.URL != "https://gw.example/v1/messages" {
		t.Fatalf("custom anthropic = %+v, %v", p, err)
	}
}

func TestAssessFlowEffectAsymmetric(t *testing.T) {
	benignObs := flowObs{Context: []string{"Display & Text Size"}}
	riskyObs := flowObs{Context: []string{"Erase All Content and Settings"}}

	if eff, _ := assessFlowEffect(flowStep{Action: "tap"}, &flowItem{Label: "General"}, benignObs); eff != "benign" {
		t.Fatalf("benign tap got %q", eff)
	}
	// Model cannot downgrade delete
	if eff, _ := assessFlowEffect(flowStep{Action: "tap", Effect: "benign"}, &flowItem{Label: "Delete Account"}, benignObs); eff != "irreversible" {
		t.Fatalf("delete downgraded to %q", eff)
	}
	// Chinese payment blocked
	if eff, _ := assessFlowEffect(flowStep{Action: "tap", Effect: "benign"}, &flowItem{Label: "確認付款"}, benignObs); eff != "irreversible" {
		t.Fatalf("zh pay got %q", eff)
	}
	// Generic confirm on risky screen blocked; on benign screen allowed
	if eff, _ := assessFlowEffect(flowStep{Action: "tap"}, &flowItem{Label: "OK"}, riskyObs); eff != "irreversible" {
		t.Fatalf("confirm on risky screen got %q", eff)
	}
	if eff, _ := assessFlowEffect(flowStep{Action: "tap"}, &flowItem{Label: "OK"}, benignObs); eff != "benign" {
		t.Fatalf("confirm on benign screen got %q", eff)
	}
	// Model escalation honored
	if eff, _ := assessFlowEffect(flowStep{Action: "tap", Effect: "irreversible"}, &flowItem{Label: "Continue"}, benignObs); eff != "irreversible" {
		t.Fatalf("model escalation ignored: %q", eff)
	}
}

func TestValidateFlowBatchAndDeltaAndCacheCompaction(t *testing.T) {
	obs := flowObs{
		App:  "Settings",
		Mode: "tree",
		Items: []flowItem{
			{Ref: "@e1", Type: "Button", Label: "General"},
			{Ref: "@e2", Type: "Button", Label: "Display"},
			{Ref: "@e3", Type: "Switch", Label: "Bold Text", State: "off"},
		},
		ByRef: map[string]flowItem{
			"@e1": {Ref: "@e1", Type: "Button", Label: "General"},
			"@e2": {Ref: "@e2", Type: "Button", Label: "Display"},
			"@e3": {Ref: "@e3", Type: "Switch", Label: "Bold Text", State: "off"},
		},
	}
	st := batchCheckState{visionMode: "auto", values: map[string]string{"pw": "s3cret"}}
	if _, err := validateFlowBatch(nil, obs, st); err == nil {
		t.Fatal("accepted empty batch")
	}
	if _, err := validateFlowBatch([]flowStep{{Action: "done"}, {Action: "tap", Ref: "@e1"}}, obs, st); err == nil {
		t.Fatal("accepted mixed solo done")
	}
	if _, err := validateFlowBatch([]flowStep{{Action: "tap", Ref: "@e99"}}, obs, st); err == nil {
		t.Fatal("accepted unknown ref")
	}
	if _, err := validateFlowBatch([]flowStep{{Action: "zoom", Box: []float64{10, 10, 20, 20}}}, obs, st); err == nil {
		t.Fatal("accepted tiny zoom box")
	}
	stStrict := st
	stStrict.strictValues = true
	if _, err := validateFlowBatch([]flowStep{{Action: "type", Ref: "@e1", Text: "literal"}}, obs, stStrict); err == nil {
		t.Fatal("accepted literal text under strictValues")
	}

	// Delta diff compresses unchanged refs
	obs2 := obs
	obs2.Items = []flowItem{
		{Ref: "@e1", Type: "Button", Label: "General"},
		{Ref: "@e2", Type: "Button", Label: "Display"},
		{Ref: "@e3", Type: "Switch", Label: "Bold Text", State: "on"},
	}
	delta := formatSurfaceDelta(&obs, obs2)
	if !strings.Contains(delta, "Unchanged controls (still valid): @e1..@e2") || !strings.Contains(delta, `(on)`) {
		t.Fatalf("unexpected delta:\n%s", delta)
	}
}

type fakeFlowDriver struct {
	mu           sync.Mutex
	observations []flowObs
	obsIdx       int
	shots        []flowShot
	shotIdx      int
	acts         []string
	onWatch      func(onChange func(flowWatchEvent))
}

func (f *fakeFlowDriver) Observe(beforeSig string, useTree bool) (flowObs, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	idx := f.obsIdx
	if idx >= len(f.observations) {
		idx = len(f.observations) - 1
	} else {
		f.obsIdx++
	}
	return f.observations[idx], nil
}

func (f *fakeFlowDriver) ScreenSize() (int, int) {
	return 393, 852
}

func (f *fakeFlowDriver) Thumb() (flowImage, error) {
	sh, err := f.Shot(nil)
	return sh.Thumb, err
}

func (f *fakeFlowDriver) Shot(crop *[4]float64) (flowShot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.shots) == 0 {
		sh, err := makeFlowShot(encodeTestPNG(new(testing.T), makeSolidRGBA(80, 160, color.NRGBA{50, 50, 50, 255})), 393, 852, crop)
		return sh, err
	}
	idx := f.shotIdx
	if idx >= len(f.shots) {
		idx = len(f.shots) - 1
	} else {
		f.shotIdx++
	}
	sh := f.shots[idx]
	if crop != nil {
		sh.Region = &normRegion{X: crop[0], Y: crop[1], W: crop[2] - crop[0], H: crop[3] - crop[1]}
	}
	return sh, nil
}

func (f *fakeFlowDriver) Act(step flowStep, res flowResolved) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	entry := step.Action
	if step.Ref != "" {
		entry += ":" + step.Ref
	} else if step.Label != "" {
		entry += ":" + step.Label
	} else if res.Pt != nil {
		entry += fmt.Sprintf(":(%d,%d)", res.Screen[0], res.Screen[1])
	}
	if step.resolvedText != "" {
		entry += "=" + step.resolvedText
	}
	if step.Action == "fill" {
		var parts []string
		for _, fld := range step.Fields {
			parts = append(parts, fld.Label+"="+fld.resolvedText)
		}
		entry += "[" + strings.Join(parts, ",") + "]"
		if step.Submit != "" {
			entry += "->submit:" + step.Submit
		}
	}
	f.acts = append(f.acts, entry)
	return "did " + entry, nil
}

func (f *fakeFlowDriver) Watch(ctx context.Context, onChange func(flowWatchEvent)) func() {
	if f.onWatch != nil {
		f.onWatch(onChange)
	}
	return func() {}
}

func TestRunFlowAgentEndToEndBatchSecretEffortAndModal(t *testing.T) {
	// 1) Multi-step batch with local secret, dynamic label + atomic fill, effort 400 fallback, and --until proof
	var seenBodies []string
	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		b, _ := json.Marshal(body)
		seenBodies = append(seenBodies, string(b))
		n := reqCount.Add(1)
		// First request with output_config.effort -> 400 to test automatic effort fallback
		if n == 1 {
			if _, hasEff := body["output_config"]; !hasEff {
				t.Errorf("expected output_config.effort on first Anthropic call")
			}
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":"effort unsupported"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 2 {
			// Pipelined SSE batch: tap @e1, then atomic fill with local secret value_name
			fmt.Fprintf(w, "data: %s\n\n", `{"type":"message_start","message":{"usage":{"input_tokens":400,"cache_read_input_tokens":200}}}`)
			fmt.Fprintf(w, "data: %s\n\n", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t1","name":"iphone"}}`)
			fmt.Fprintf(w, "data: %s\n\n", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"steps\":[{\"action\":\"tap\",\"ref\":\"@e1\"},{\"action\":\"fill\",\"fields\":[{\"label\":\"Password\",\"value_name\":\"pw\"}],\"submit\":\"Sign In\"}]}"}}`)
			return
		}
		fmt.Fprintf(w, "data: %s\n\n", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t2","name":"iphone"}}`)
		fmt.Fprintf(w, "data: %s\n\n", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"steps\":[{\"action\":\"done\"}]}"}}`)
	}))
	defer srv.Close()

	drv := &fakeFlowDriver{
		observations: []flowObs{
			{
				App: "MyApp", Mode: "tree", Sig: "s1", Text: "Welcome",
				Items: []flowItem{{Ref: "@e1", Type: "Button", Label: "Sign In"}},
				ByRef: map[string]flowItem{"@e1": {Ref: "@e1", Type: "Button", Label: "Sign In"}},
			},
			{
				App: "MyApp", Mode: "tree", Sig: "s2", Text: "Signed in",
				Items: []flowItem{{Ref: "@e1", Type: "StaticText", Label: "Signed in"}},
				ByRef: map[string]flowItem{"@e1": {Ref: "@e1", Type: "StaticText", Label: "Signed in"}},
			},
		},
	}

	prov := flowProvider{Name: "anthropic", Kind: "anthropic", URL: srv.URL, Model: "test-m", APIKey: "k"}
	o := doOpts{
		goal:   "Sign in",
		steps:  5,
		until:  "Signed in",
		effort: "low",
		values: []jevValue{{name: "pw", text: "SUPER_SECRET_999"}},
	}
	res, err := runFlowAgent(prov, o, drv, srv.Client())
	if err != nil {
		t.Fatalf("runFlowAgent err: %v", err)
	}
	if res.Actions != 2 || len(drv.acts) != 2 {
		t.Fatalf("acts = %v, want 2 actions", drv.acts)
	}
	if drv.acts[1] != "fill[Password=SUPER_SECRET_999]->submit:Sign In" {
		t.Fatalf("fill act = %q", drv.acts[1])
	}
	for _, b := range seenBodies {
		if strings.Contains(b, "SUPER_SECRET_999") {
			t.Fatal("SECRET LEAKED TO MODEL REQUEST")
		}
	}
}

func TestRunFlowAgentRiskAbortAndMidBatchModalAndWatcher(t *testing.T) {
	// 1) Risky step aborts whole batch BEFORE step 1 runs (non-streaming)
	riskSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"c1","function":{"name":"iphone","arguments":"{\"steps\":[{\"action\":\"tap\",\"ref\":\"@e1\"},{\"action\":\"tap\",\"ref\":\"@e2\",\"effect\":\"benign\"}]}"}}]}}]}`))
	}))
	defer riskSrv.Close()

	drvRisk := &fakeFlowDriver{
		observations: []flowObs{{
			App: "Settings", Mode: "tree", Sig: "s1",
			Items: []flowItem{
				{Ref: "@e1", Type: "Button", Label: "General"},
				{Ref: "@e2", Type: "Button", Label: "Erase All Content"},
			},
			ByRef: map[string]flowItem{
				"@e1": {Ref: "@e1", Type: "Button", Label: "General"},
				"@e2": {Ref: "@e2", Type: "Button", Label: "Erase All Content"},
			},
		}},
	}
	_, err := runFlowAgent(
		flowProvider{Name: "openai", Kind: "openai", URL: riskSrv.URL, Model: "m", APIKey: "k"},
		doOpts{goal: "reset", steps: 3, noStream: true, noWatch: true},
		drvRisk, riskSrv.Client(),
	)
	if err == nil || !strings.Contains(err.Error(), "blocked irreversible") || len(drvRisk.acts) != 0 {
		t.Fatalf("expected whole-batch risk abort with 0 acts, got err=%v acts=%v", err, drvRisk.acts)
	}

	// 2) Mid-batch modal skips static @ref step while allowing dynamic label step
	var modalRound atomic.Int32
	modalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if modalRound.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"c1","function":{"name":"iphone","arguments":"{\"steps\":[{\"action\":\"tap\",\"ref\":\"@e1\"},{\"action\":\"tap\",\"ref\":\"@e2\"},{\"action\":\"tap\",\"label\":\"Allow Once\"}]}"}}]}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"c2","function":{"name":"iphone","arguments":"{\"steps\":[{\"action\":\"done\"}]}"}}]}}]}`))
	}))
	defer modalSrv.Close()

	var watchCalls atomic.Int32
	drvModal := &fakeFlowDriver{
		observations: []flowObs{
			{
				App: "Maps", Mode: "tree", Sig: "m1",
				Items: []flowItem{
					{Ref: "@e1", Type: "Button", Label: "Locate"},
					{Ref: "@e2", Type: "Button", Label: "Directions"},
				},
				ByRef: map[string]flowItem{
					"@e1": {Ref: "@e1", Type: "Button", Label: "Locate"},
					"@e2": {Ref: "@e2", Type: "Button", Label: "Directions"},
				},
			},
			{App: "Maps", Mode: "tree", Sig: "m2", Text: "Located"},
		},
		onWatch: func(onChange func(flowWatchEvent)) {
			// Watch call #2 is the mid-batch watch (call #1 is pre-inference)
			if watchCalls.Add(1) == 2 {
				onChange(flowWatchEvent{Kind: "modal", Note: "Location Permission Alert"})
			}
		},
	}
	_, err = runFlowAgent(
		flowProvider{Name: "openai", Kind: "openai", URL: modalSrv.URL, Model: "m", APIKey: "k"},
		doOpts{goal: "locate", steps: 4, noStream: true},
		drvModal, modalSrv.Client(),
	)
	if err != nil {
		t.Fatalf("modal run err: %v", err)
	}
	// Static @e1 and @e2 were skipped when modal fired before step 1; dynamic label "Allow Once" ran!
	if len(drvModal.acts) != 1 || drvModal.acts[0] != "tap:Allow Once" {
		t.Fatalf("modal acts = %v, want [tap:Allow Once]", drvModal.acts)
	}

	// 3) Parallel watcher aborts stale inference when screen drifts externally
	var driftCalls atomic.Int32
	driftStop := make(chan struct{})
	driftSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if driftCalls.Add(1) == 1 {
			select {
			case <-r.Context().Done():
			case <-driftStop:
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"c1","function":{"name":"iphone","arguments":"{\"steps\":[{\"action\":\"done\"}]}"}}]}}]}`))
	}))
	defer func() {
		close(driftStop)
		driftSrv.CloseClientConnections()
		driftSrv.Close()
	}()

	var driftWatch atomic.Int32
	drvDrift := &fakeFlowDriver{
		observations: []flowObs{
			{App: "Settings", Mode: "tree", Sig: "d1"},
			{App: "Settings", Mode: "tree", Sig: "d2", Text: "Ready"},
		},
		onWatch: func(onChange func(flowWatchEvent)) {
			if driftWatch.Add(1) == 1 {
				go func() {
					time.Sleep(25 * time.Millisecond)
					onChange(flowWatchEvent{Kind: "frame", Note: "MJPEG changed"})
				}()
			}
		},
	}
	_, err = runFlowAgent(
		flowProvider{Name: "openai", Kind: "openai", URL: driftSrv.URL, Model: "m", APIKey: "k"},
		doOpts{goal: "wait", steps: 3, noStream: true},
		drvDrift, driftSrv.Client(),
	)
	if err != nil || driftCalls.Load() != 2 {
		t.Fatalf("watcher drift test: err=%v calls=%d", err, driftCalls.Load())
	}
}

func flowTestStr(s string) *string { return &s }

func flowTestItem(ref, typ, label string, x, y, w, h int) flowItem {
	return flowItem{
		Ref: ref, Type: typ, Label: label,
		El: &types.ScreenElement{
			Ref: ref, Type: typ, Label: flowTestStr(label),
			Rect: types.ScreenElementRect{X: x, Y: y, Width: w, Height: h},
		},
	}
}

func TestMakeFlowShotResolutionAndPassthrough(t *testing.T) {
	full := makeSolidRGBA(900, 1900, color.NRGBA{60, 90, 120, 255})
	pngBytes := encodeTestPNG(t, full)

	shot, err := makeFlowShot(pngBytes, 393, 852, nil)
	if err != nil {
		t.Fatalf("full-screen makeFlowShot err: %v", err)
	}
	if shot.Region != nil {
		t.Fatalf("full-screen shot has region: %+v", shot.Region)
	}
	rawJPG, err := base64.StdEncoding.DecodeString(shot.Base64)
	if err != nil {
		t.Fatalf("decode base64: %v", err)
	}
	dec, err := decodeFlowImage(rawJPG)
	if err != nil {
		t.Fatalf("decode full-screen jpeg: %v", err)
	}
	if max(dec.Width, dec.Height) > 768 {
		t.Fatalf("full-screen maxEdge = %d, want <= 768 (%dx%d)", max(dec.Width, dec.Height), dec.Width, dec.Height)
	}

	box := [4]float64{100, 100, 700, 700}
	zshot, err := makeFlowShot(pngBytes, 393, 852, &box)
	if err != nil {
		t.Fatalf("zoom makeFlowShot err: %v", err)
	}
	if zshot.Region == nil {
		t.Fatal("zoom shot missing Region")
	}
	zJPG, err := base64.StdEncoding.DecodeString(zshot.Base64)
	if err != nil {
		t.Fatalf("decode zoom base64: %v", err)
	}
	zdec, err := decodeFlowImage(zJPG)
	if err != nil {
		t.Fatalf("decode zoom jpeg: %v", err)
	}
	if max(zdec.Width, zdec.Height) != 1000 {
		t.Fatalf("zoom maxEdge = %d, want 1000 (%dx%d)", max(zdec.Width, zdec.Height), zdec.Width, zdec.Height)
	}

	// Compact raw JPEG at full-screen size passes through byte-for-byte.
	small := makeSolidRGBA(80, 160, color.NRGBA{50, 60, 70, 255})
	pngSmall := encodeTestPNG(t, small)
	if smallShot, err := makeFlowShot(pngSmall, 393, 852, nil); err != nil {
		t.Fatalf("small makeFlowShot err: %v", err)
	} else if smallShot.Base64 == base64.StdEncoding.EncodeToString(pngSmall) {
		t.Fatal("non-JPEG input passed through without re-encoding")
	}
	smallJPG, err := encodeFlowJPEG(small, 80)
	if err != nil {
		t.Fatalf("encode small jpeg: %v", err)
	}
	if len(smallJPG) > flowRawCompactMax {
		t.Fatalf("small jpeg unexpectedly large: %d", len(smallJPG))
	}
	passShot, err := makeFlowShot(smallJPG, 393, 852, nil)
	if err != nil {
		t.Fatalf("passthrough makeFlowShot err: %v", err)
	}
	if passShot.Base64 != base64.StdEncoding.EncodeToString(smallJPG) {
		t.Fatal("compact raw JPEG did not pass through unchanged")
	}

	// Bloated raw JPEG within maxEdge still gets re-encoded at quality 65.
	noisy := flowImage{Width: 600, Height: 600, RGBA: make([]byte, 600*600*4)}
	state := uint32(0x12345678)
	for i := 0; i < 600*600; i++ {
		state ^= state << 13
		state ^= state >> 17
		state ^= state << 5
		b := byte(state)
		off := i * 4
		noisy.RGBA[off], noisy.RGBA[off+1], noisy.RGBA[off+2], noisy.RGBA[off+3] = b, b^0x5a, byte(state>>8), 255
	}
	bloated, err := encodeFlowJPEG(noisy, 100)
	if err != nil {
		t.Fatalf("encode bloated jpeg: %v", err)
	}
	if len(bloated) <= flowRawCompactMax {
		t.Fatalf("test fixture not bloated: %d <= %d", len(bloated), flowRawCompactMax)
	}
	reShot, err := makeFlowShot(bloated, 393, 852, nil)
	if err != nil {
		t.Fatalf("bloated makeFlowShot err: %v", err)
	}
	if reShot.Base64 == base64.StdEncoding.EncodeToString(bloated) {
		t.Fatal("bloated raw JPEG passed through without re-encoding")
	}
	reJPG, err := base64.StdEncoding.DecodeString(reShot.Base64)
	if err != nil {
		t.Fatalf("decode re-encoded base64: %v", err)
	}
	if len(reJPG) >= len(bloated) {
		t.Fatalf("re-encoded jpeg not smaller: %d >= %d", len(reJPG), len(bloated))
	}
}

func TestDedupeFlowItems(t *testing.T) {
	// iOS emits both Cell and Button for the same row -> keep Button only.
	items := []flowItem{
		flowTestItem("@e1", "Cell", "Display & Text Size", 16, 100, 361, 44),
		flowTestItem("@e2", "Button", "Display & Text Size", 16, 100, 361, 44),
	}
	got := dedupeFlowItems(items)
	if len(got) != 1 || got[0].Ref != "@e2" || got[0].Type != "Button" {
		t.Fatalf("dedupe Cell+Button = %+v, want single Button @e2", got)
	}

	// Case-insensitive and whitespace-trimmed label match; Switch beats Button.
	items = []flowItem{
		flowTestItem("@e1", "Button", "Bold Text", 16, 200, 361, 44),
		flowTestItem("@e2", "Switch", "  bold text ", 16, 200, 361, 44),
		flowTestItem("@e3", "StaticText", "Unrelated", 16, 260, 361, 20),
	}
	got = dedupeFlowItems(items)
	if len(got) != 2 || got[0].Ref != "@e2" || got[1].Ref != "@e3" {
		t.Fatalf("dedupe Switch preference/order = %+v", got)
	}

	// Two buttons with the same label on different rows (>16pt apart) both survive.
	items = []flowItem{
		flowTestItem("@e1", "Button", "Delete", 16, 200, 120, 44),
		flowTestItem("@e2", "Button", "Delete", 16, 260, 120, 44),
		flowTestItem("@e3", "Button", "Cancel", 16, 320, 120, 44),
	}
	got = dedupeFlowItems(items)
	if len(got) != 3 || got[0].Ref != "@e1" || got[1].Ref != "@e2" || got[2].Ref != "@e3" {
		t.Fatalf("dedupe distinct same-label buttons = %+v", got)
	}

	// Reading order of surviving items is preserved even when a later duplicate wins.
	items = []flowItem{
		flowTestItem("@e1", "Button", "Alpha", 16, 100, 361, 44),
		flowTestItem("@e2", "Cell", "Alpha", 16, 100, 361, 44),
		flowTestItem("@e3", "Button", "Beta", 16, 160, 361, 44),
		flowTestItem("@e4", "Switch", "Gamma", 16, 220, 361, 44),
		flowTestItem("@e5", "Cell", "Gamma", 16, 220, 361, 44),
	}
	got = dedupeFlowItems(items)
	if len(got) != 3 || got[0].Ref != "@e1" || got[1].Ref != "@e3" || got[2].Ref != "@e4" {
		t.Fatalf("dedupe order = %+v", got)
	}

	// buildObs deduplicates and rebuilds ByRef so stale refs are gone.
	cellLabel := "Display & Text Size"
	els := []types.ScreenElement{{
		Ref: "@e1", Type: "Cell", Label: flowTestStr(cellLabel),
		Rect: types.ScreenElementRect{X: 16, Y: 120, Width: 361, Height: 44},
		Children: []types.ScreenElement{{
			Ref: "@e2", Type: "Button", Label: flowTestStr(cellLabel),
			Rect: types.ScreenElementRect{X: 16, Y: 120, Width: 361, Height: 44},
		}},
	}}
	d := &livePhoneDriver{w: 393, h: 852}
	obs := d.buildObs(els, "", "tree", "Settings")
	if len(obs.Items) != 1 || obs.Items[0].Ref != "@e2" || obs.Items[0].Type != "Button" {
		t.Fatalf("buildObs items = %+v, want single Button @e2", obs.Items)
	}
	if _, ok := obs.ByRef["@e1"]; ok {
		t.Fatal("buildObs kept stale duplicate ref @e1 in ByRef")
	}
	if _, ok := obs.ByRef["@e2"]; !ok {
		t.Fatal("buildObs missing surviving ref @e2 in ByRef")
	}
}

func TestCompactMessagesForCacheEarlyCompaction(t *testing.T) {
	mk := func(n int) []map[string]any {
		msgs := make([]map[string]any, n)
		for i := range msgs {
			msgs[i] = map[string]any{"role": "user", "id": i}
		}
		return msgs
	}

	// Append-only at or below highWater 4.
	if got := compactMessagesForCache(mk(4), 4, 1); len(got) != 4 {
		t.Fatalf("len 4 compacted to %d, want append-only 4", len(got))
	}

	// Normal (4,1): keep first message + latest 1 round (2 messages).
	got := compactMessagesForCache(mk(5), 4, 1)
	if len(got) != 3 || got[0]["id"] != 0 || got[1]["id"] != 3 || got[2]["id"] != 4 {
		t.Fatalf("(4,1) compacted = %v, want ids [0 3 4]", idsOf(got))
	}

	// Zoom (4,2): keep first message + latest 2 rounds (4 messages).
	got = compactMessagesForCache(mk(6), 4, 2)
	if len(got) != 5 || got[0]["id"] != 0 || got[1]["id"] != 2 || got[4]["id"] != 5 {
		t.Fatalf("(4,2) compacted = %v, want ids [0 2 3 4 5]", idsOf(got))
	}
	// At len 5, (4,2) keeps everything because 1+tail == 5.
	if got := compactMessagesForCache(mk(5), 4, 2); len(got) != 5 {
		t.Fatalf("(4,2) len 5 compacted to %d, want 5", len(got))
	}
	// (4,1) on len 6 keeps first + latest pair.
	got = compactMessagesForCache(mk(6), 4, 1)
	if len(got) != 3 || got[0]["id"] != 0 || got[1]["id"] != 4 || got[2]["id"] != 5 {
		t.Fatalf("(4,1) len 6 compacted = %v, want ids [0 4 5]", idsOf(got))
	}
}

func idsOf(msgs []map[string]any) []int {
	out := make([]int, len(msgs))
	for i, m := range msgs {
		out[i] = m["id"].(int)
	}
	return out
}

func expectTestDriver(observations []flowObs) *fakeFlowDriver {
	return &fakeFlowDriver{observations: observations}
}

func expectFirstObs() flowObs {
	return flowObs{
		App: "MyApp", Mode: "tree", Sig: "s1", Text: "Before",
		Items: []flowItem{{Ref: "@e1", Type: "Button", Label: "Continue"}},
		ByRef: map[string]flowItem{"@e1": {Ref: "@e1", Type: "Button", Label: "Continue"}},
	}
}

func TestRunFlowAgentExpectSkipsNextRound(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"c1","function":{"name":"iphone","arguments":"{\"steps\":[{\"action\":\"tap\",\"ref\":\"@e1\"}],\"expect\":\"All Done\"}"}}]}}]}`))
	}))
	defer srv.Close()

	drv := expectTestDriver([]flowObs{
		expectFirstObs(),
		{App: "MyApp", Mode: "tree", Sig: "s2", Text: "Welcome\nAll Done\n"},
	})
	res, err := runFlowAgent(
		flowProvider{Name: "openai", Kind: "openai", URL: srv.URL, Model: "m", APIKey: "k"},
		doOpts{goal: "finish", steps: 4, noStream: true, noWatch: true},
		drv, srv.Client(),
	)
	if err != nil {
		t.Fatalf("runFlowAgent err: %v", err)
	}
	if calls.Load() != 1 || res.Actions != 1 || res.Rounds != 2 || len(drv.acts) != 1 {
		t.Fatalf("expect did not skip round 2: calls=%d actions=%d rounds=%d acts=%v", calls.Load(), res.Actions, res.Rounds, drv.acts)
	}
}

func TestRunFlowAgentExpectNotFiredWhenUnmatchedOrUnchanged(t *testing.T) {
	cases := []struct {
		name   string
		second flowObs
	}{
		{
			name:   "screen does not match expect",
			second: flowObs{App: "MyApp", Mode: "tree", Sig: "s2", Text: "Something else"},
		},
		{
			name:   "screen sig did not change",
			second: flowObs{App: "MyApp", Mode: "tree", Sig: "s1", Text: "Welcome\nAll Done\n"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if calls.Add(1) == 1 {
					_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"c1","function":{"name":"iphone","arguments":"{\"steps\":[{\"action\":\"tap\",\"ref\":\"@e1\"}],\"expect\":\"All Done\"}"}}]}}]}`))
					return
				}
				_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"c2","function":{"name":"iphone","arguments":"{\"steps\":[{\"action\":\"done\"}]}"}}]}}]}`))
			}))
			defer srv.Close()

			drv := expectTestDriver([]flowObs{expectFirstObs(), tc.second})
			res, err := runFlowAgent(
				flowProvider{Name: "openai", Kind: "openai", URL: srv.URL, Model: "m", APIKey: "k"},
				doOpts{goal: "finish", steps: 4, noStream: true, noWatch: true},
				drv, srv.Client(),
			)
			if err != nil {
				t.Fatalf("runFlowAgent err: %v", err)
			}
			if calls.Load() != 2 || res.Actions != 1 {
				t.Fatalf("expect fired wrongly: calls=%d actions=%d", calls.Load(), res.Actions)
			}
		})
	}
}

func TestRunFlowAgentExpectAlreadyVisibleDoesNotFalseFire(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"c1","function":{"name":"iphone","arguments":"{\"steps\":[{\"action\":\"tap\",\"ref\":\"@e1\"}],\"expect\":\"All Done\"}"}}]}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"c2","function":{"name":"iphone","arguments":"{\"steps\":[{\"action\":\"done\"}]}"}}]}}]}`))
	}))
	defer srv.Close()

	first := expectFirstObs()
	first.Text = "Welcome\nAll Done\n" // expect text already on screen before the action
	drv := expectTestDriver([]flowObs{
		first,
		{App: "MyApp", Mode: "tree", Sig: "s2", Text: "Welcome\nAll Done\n"}, // OCR jitter changes sig only
	})
	res, err := runFlowAgent(
		flowProvider{Name: "openai", Kind: "openai", URL: srv.URL, Model: "m", APIKey: "k"},
		doOpts{goal: "finish", steps: 4, noStream: true, noWatch: true},
		drv, srv.Client(),
	)
	if err != nil {
		t.Fatalf("runFlowAgent err: %v", err)
	}
	if calls.Load() != 2 || res.Actions != 1 {
		t.Fatalf("expect false-fired on pre-existing text: calls=%d actions=%d", calls.Load(), res.Actions)
	}
}

func TestRunFlowAgentExpectArmedOnFinalRoundSucceedsAfterLoop(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"c1","function":{"name":"iphone","arguments":"{\"steps\":[{\"action\":\"tap\",\"ref\":\"@e1\"}],\"expect\":\"All Done\"}"}}]}}]}`))
	}))
	defer srv.Close()

	drv := expectTestDriver([]flowObs{
		expectFirstObs(),
		{App: "MyApp", Mode: "tree", Sig: "s2", Text: "Welcome\nAll Done\n"},
	})
	res, err := runFlowAgent(
		flowProvider{Name: "openai", Kind: "openai", URL: srv.URL, Model: "m", APIKey: "k"},
		doOpts{goal: "finish", steps: 1, noStream: true, noWatch: true},
		drv, srv.Client(),
	)
	if err != nil {
		t.Fatalf("runFlowAgent err: %v", err)
	}
	if calls.Load() != 1 || res.Actions != 1 || res.Rounds != 1 {
		t.Fatalf("expect after loop: calls=%d actions=%d rounds=%d", calls.Load(), res.Actions, res.Rounds)
	}
}

func TestAnthropicEagerInputStreamingAndFallback(t *testing.T) {
	type seenReq struct {
		eager  bool
		effort bool
	}
	writeDoneSSE := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t1","name":"iphone"}}`)
		fmt.Fprintf(w, "data: %s\n\n", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"steps\":[{\"action\":\"done\"}]}"}}`)
	}

	t.Run("direct eager rejection falls back", func(t *testing.T) {
		var mu sync.Mutex
		var seen []seenReq
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Tools []struct {
					Eager *bool `json:"eager_input_streaming"`
				} `json:"tools"`
				OutputConfig *struct {
					Effort string `json:"effort"`
				} `json:"output_config"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			rec := seenReq{effort: body.OutputConfig != nil}
			if len(body.Tools) > 0 && body.Tools[0].Eager != nil && *body.Tools[0].Eager {
				rec.eager = true
			}
			mu.Lock()
			seen = append(seen, rec)
			n := len(seen)
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"unknown field: eager_input_streaming"}`))
				return
			}
			writeDoneSSE(w)
		}))
		defer srv.Close()

		drv := expectTestDriver([]flowObs{{App: "MyApp", Mode: "tree", Sig: "s1", Text: "Home"}})
		_, err := runFlowAgent(
			flowProvider{Name: "anthropic", Kind: "anthropic", URL: srv.URL, Model: "m", APIKey: "k"},
			doOpts{goal: "finish", steps: 2, noWatch: true},
			drv, srv.Client(),
		)
		if err != nil {
			t.Fatalf("runFlowAgent err: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seen) != 2 || !seen[0].eager || seen[1].eager {
			t.Fatalf("eager sequence = %+v, want [{true} {false}]", seen)
		}
	})

	t.Run("generic 400 after effort fallback disables eager", func(t *testing.T) {
		var mu sync.Mutex
		var seen []seenReq
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Tools []struct {
					Eager *bool `json:"eager_input_streaming"`
				} `json:"tools"`
				OutputConfig *struct {
					Effort string `json:"effort"`
				} `json:"output_config"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			rec := seenReq{effort: body.OutputConfig != nil}
			if len(body.Tools) > 0 && body.Tools[0].Eager != nil && *body.Tools[0].Eager {
				rec.eager = true
			}
			mu.Lock()
			seen = append(seen, rec)
			n := len(seen)
			mu.Unlock()
			if n < 3 {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"extra_forbidden"}`))
				return
			}
			writeDoneSSE(w)
		}))
		defer srv.Close()

		drv := expectTestDriver([]flowObs{{App: "MyApp", Mode: "tree", Sig: "s1", Text: "Home"}})
		_, err := runFlowAgent(
			flowProvider{Name: "anthropic", Kind: "anthropic", URL: srv.URL, Model: "m", APIKey: "k"},
			doOpts{goal: "finish", steps: 2, effort: "low", noWatch: true},
			drv, srv.Client(),
		)
		if err != nil {
			t.Fatalf("runFlowAgent err: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seen) != 3 {
			t.Fatalf("request count = %d, want 3", len(seen))
		}
		want := []seenReq{{eager: true, effort: true}, {eager: true, effort: false}, {eager: false, effort: false}}
		for i := range want {
			if seen[i] != want[i] {
				t.Fatalf("request %d = %+v, want %+v (all=%+v)", i, seen[i], want[i], seen)
			}
		}
	})

	t.Run("effort none falls back on generic eager rejection", func(t *testing.T) {
		var mu sync.Mutex
		var seen []seenReq
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Tools []struct {
					Eager *bool `json:"eager_input_streaming"`
				} `json:"tools"`
				OutputConfig *struct {
					Effort string `json:"effort"`
				} `json:"output_config"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			rec := seenReq{effort: body.OutputConfig != nil}
			if len(body.Tools) > 0 && body.Tools[0].Eager != nil && *body.Tools[0].Eager {
				rec.eager = true
			}
			mu.Lock()
			seen = append(seen, rec)
			n := len(seen)
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"extra_forbidden"}`))
				return
			}
			writeDoneSSE(w)
		}))
		defer srv.Close()

		drv := expectTestDriver([]flowObs{{App: "MyApp", Mode: "tree", Sig: "s1", Text: "Home"}})
		_, err := runFlowAgent(
			flowProvider{Name: "anthropic", Kind: "anthropic", URL: srv.URL, Model: "m", APIKey: "k"},
			doOpts{goal: "finish", steps: 2, effort: "none", noWatch: true},
			drv, srv.Client(),
		)
		if err != nil {
			t.Fatalf("runFlowAgent err: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seen) != 2 || seen[0] != (seenReq{eager: true, effort: false}) || seen[1] != (seenReq{eager: false, effort: false}) {
			t.Fatalf("request sequence = %+v, want [{eager:true effort:false} {eager:false effort:false}]", seen)
		}
	})
}
