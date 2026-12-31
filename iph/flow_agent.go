package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mobile-next/mobilecli/devices/devicekit"
	"github.com/mobile-next/mobilecli/types"
)

const flowUsage = `usage: iph flow [options] "GOAL"

Runs an independent inner Vision+AX/OCR batch agent subprocess against any LLM (no hardcoded model),
or the local/cloud TypeSafe Jev decider (default when no LLM flags/env are set).
Use IPH_FLOW_* env vars to give iph flow its own fast model without changing your outer agent.

Options:
  --provider NAME        anthropic | gemini | deepseek | openai | openrouter
  --model MODEL          model id for the chosen provider or gateway
  --url BASE_URL         OpenAI-compatible (/v1) or Anthropic (/v1/messages) endpoint
  --effort LEVEL         low (default) | medium | high | none (auto-escalates if stuck/zoom)
  --vision MODE          auto (default) | always | never
  --value NAME=TEXT      supply text locally (only NAME is shown to the model)
  --secret NAME=ENVVAR   read secret from $ENVVAR locally (never sent to the model)
  --until TEXT           goal is done only when TEXT appears on screen
  --steps N              max model rounds (default 12)
  --min-conf P           Jev minimum confidence (default 0.6)
  --dry-run              print proposed batch without executing
  --allow-risky          permit actions flagged as pay/delete/send/sign-out/reset/erase
  --strict-values        forbid literal text in type/fill (only --value/--secret)
  --engine agent|jev     force multi-step LLM agent or TypeSafe Jev loop
  --tree                 force accessibility tree instead of MJPEG+OCR
  --handback             return to prior app and stop automation when done
  --no-stream            disable SSE incremental step pipelining
  --no-watch             disable parallel MJPEG live screen watcher
  -v, --verbose          print observed items each round

Environment variables (decoupled from outer agent):
  IPH_FLOW_PROVIDER      provider name (anthropic, gemini, deepseek, openai, openrouter)
  IPH_FLOW_MODEL         model id (fallback: IPH_MODEL, DECISION_MODEL)
  IPH_FLOW_URL           custom gateway or local Ollama URL (fallback: DECISION_URL)
  IPH_FLOW_API_KEY       API key (fallback: DECISION_KEY, IPH_API_KEY, provider key)
  IPH_FLOW_EFFORT        default effort level (default: low)

Examples:
  # 1. Direct provider (Anthropic / Gemini / DeepSeek / OpenAI / OpenRouter)
  export IPH_FLOW_PROVIDER=gemini IPH_FLOW_MODEL=<model-id> GEMINI_API_KEY=<key>
  iph flow "In Settings, open Display & Text Size" --until "Bold Text"

  # 2. Corporate or local gateway (OpenAI-compatible or Anthropic /v1/messages)
  export IPH_FLOW_URL="https://gateway.example/v1" IPH_FLOW_MODEL=<model-id> IPH_FLOW_API_KEY=<key>
  iph flow "Turn on Airplane Mode" --until "Airplane Mode"

  # 3. Local Ollama (no API key needed)
  iph flow --url http://127.0.0.1:11434/v1 --model <local-model> "Open About in Settings"

  # 4. One-off override + local secret
  iph flow --provider anthropic --model <model-id> --secret pw=APP_PW "Sign in"`

type flowProvider struct {
	Name   string // anthropic | gemini | deepseek | openai | openrouter | custom
	Kind   string // "anthropic" | "openai"
	URL    string
	Model  string
	APIKey string
}

type providerDef struct {
	kind   string
	url    string
	envKey string
}

var providerDefs = map[string]providerDef{
	"anthropic":  {kind: "anthropic", url: "https://api.anthropic.com/v1/messages", envKey: "ANTHROPIC_API_KEY"},
	"gemini":     {kind: "openai", url: "https://generativelanguage.googleapis.com/v1beta/openai/chat/completions", envKey: "GEMINI_API_KEY"},
	"deepseek":   {kind: "openai", url: "https://api.deepseek.com/v1/chat/completions", envKey: "DEEPSEEK_API_KEY"},
	"openai":     {kind: "openai", url: "https://api.openai.com/v1/chat/completions", envKey: "OPENAI_API_KEY"},
	"openrouter": {kind: "openai", url: "https://openrouter.ai/api/v1/chat/completions", envKey: "OPENROUTER_API_KEY"},
}

var providerAutoOrder = []string{"anthropic", "gemini", "deepseek", "openai", "openrouter"}

func firstEnv(names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v
		}
	}
	return ""
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	switch u.Hostname() {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	return false
}

func resolveFlowEngine(o doOpts) string {
	if o.engine == "jev" || o.engine == "agent" {
		return o.engine
	}
	if o.provider != "" || o.model != "" || o.url != "" {
		return "agent"
	}
	if firstEnv("IPH_FLOW_PROVIDER", "IPH_FLOW_MODEL", "IPH_FLOW_URL", "IPH_MODEL", "IPH_PROVIDER", "IPH_BASE_URL", "DECISION_URL", "DECISION_MODEL") != "" {
		return "agent"
	}
	if os.Getenv("TYPESAFE_API_KEY") != "" || os.Getenv("TYPESAFE_URL") != "" {
		return "jev"
	}
	// Preserve existing iph flow default: loopback Jev decider when no LLM config is explicitly set.
	return "jev"
}

func normalizeEndpoint(raw, kind string) string {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	if kind == "anthropic" {
		if strings.HasSuffix(u, "/v1/messages") {
			return u
		}
		if strings.HasSuffix(u, "/v1") {
			return u + "/messages"
		}
		return u + "/v1/messages"
	}
	if strings.HasSuffix(u, "/chat/completions") {
		return u
	}
	if strings.HasSuffix(u, "/v1") || strings.HasSuffix(u, "/openai") {
		return u + "/chat/completions"
	}
	return u + "/v1/chat/completions"
}

func resolveFlowProvider(o doOpts) (flowProvider, error) {
	model := o.model
	if model == "" {
		model = firstEnv("IPH_FLOW_MODEL", "IPH_MODEL", "DECISION_MODEL")
	}
	if model == "" {
		return flowProvider{}, fmt.Errorf("no model specified: pass --model MODEL or set IPH_FLOW_MODEL (no model is hardcoded).\n" +
			"  example: export IPH_FLOW_PROVIDER=gemini IPH_FLOW_MODEL=<model-id> GEMINI_API_KEY=<key>\n" +
			"  gateway: export IPH_FLOW_URL=https://gateway.example/v1 IPH_FLOW_MODEL=<model-id> IPH_FLOW_API_KEY=<key>\n" +
			"  help:    iph flow --help")
	}

	customURL := o.url
	if customURL == "" {
		customURL = firstEnv("IPH_FLOW_URL", "IPH_BASE_URL", "DECISION_URL")
	}
	provName := strings.ToLower(strings.TrimSpace(o.provider))
	if provName == "" {
		provName = strings.ToLower(firstEnv("IPH_FLOW_PROVIDER", "IPH_PROVIDER"))
	}

	if customURL != "" {
		kind := "openai"
		if provName == "anthropic" || strings.Contains(strings.ToLower(customURL), "/messages") {
			kind = "anthropic"
		}
		key := firstEnv("IPH_FLOW_API_KEY", "DECISION_KEY", "IPH_API_KEY")
		if key == "" && provName != "" {
			if d, ok := providerDefs[provName]; ok {
				key = os.Getenv(d.envKey)
			}
		}
		if key == "" && !isLoopbackURL(customURL) {
			return flowProvider{}, fmt.Errorf("no API key for %s: set IPH_FLOW_API_KEY or DECISION_KEY (run `iph flow --help`)", customURL)
		}
		name := provName
		if name == "" {
			name = "custom"
		}
		return flowProvider{
			Name:   name,
			Kind:   kind,
			URL:    normalizeEndpoint(customURL, kind),
			Model:  model,
			APIKey: key,
		}, nil
	}

	if provName == "" {
		for _, cand := range providerAutoOrder {
			if os.Getenv(providerDefs[cand].envKey) != "" {
				provName = cand
				break
			}
		}
	}
	if provName == "" {
		return flowProvider{}, fmt.Errorf("no LLM provider configured: pass --provider NAME (anthropic|gemini|deepseek|openai|openrouter) or --url BASE_URL, or set IPH_FLOW_PROVIDER.\n" +
			"  help: iph flow --help")
	}
	def, ok := providerDefs[provName]
	if !ok {
		return flowProvider{}, fmt.Errorf("unknown provider %q (want anthropic|gemini|deepseek|openai|openrouter, or use --url BASE_URL)", provName)
	}
	key := firstEnv("IPH_FLOW_API_KEY", "IPH_API_KEY", def.envKey)
	if key == "" && provName == "gemini" {
		key = os.Getenv("GOOGLE_API_KEY")
	}
	if key == "" {
		return flowProvider{}, fmt.Errorf("missing API key for %s: set %s or IPH_FLOW_API_KEY (run `iph flow --help`)", provName, def.envKey)
	}
	return flowProvider{
		Name:   provName,
		Kind:   def.kind,
		URL:    def.url,
		Model:  model,
		APIKey: key,
	}, nil
}

// newFlowHTTPClient returns a pooled HTTP/2-capable client shared by all
// rounds of a flow so TLS and connections are paid once, not per call.
func newFlowHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 90 * time.Second,
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			ForceAttemptHTTP2:   true,
			MaxIdleConns:        8,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     90 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
		},
	}
}

// warmFlowEndpoint opens TCP+TLS (and HTTP/2) to the provider host in the
// background. Draining and closing the body lets net/http keep the socket in
// the idle pool, so the first real request skips the handshake.
func warmFlowEndpoint(client *http.Client, rawURL string) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, u.Scheme+"://"+u.Host+"/", nil)
		if err != nil {
			return
		}
		resp, err := client.Do(req)
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}()
}

// ── Step schema, validation, and asymmetric risk gate ────────

type flowFillField struct {
	Ref          string `json:"ref,omitempty"`
	Label        string `json:"label,omitempty"`
	ValueName    string `json:"value_name,omitempty"`
	Text         string `json:"text,omitempty"`
	resolvedText string
}

type flowStep struct {
	Action       string          `json:"action"` // tap|toggle|type|fill|swipe|drag|key|button|url|zoom|look|done|blocked
	Effect       string          `json:"effect,omitempty"`
	Ref          string          `json:"ref,omitempty"`
	Label        string          `json:"label,omitempty"`
	X            *float64        `json:"x,omitempty"`
	Y            *float64        `json:"y,omitempty"`
	ToX          *float64        `json:"to_x,omitempty"`
	ToY          *float64        `json:"to_y,omitempty"`
	Style        string          `json:"style,omitempty"` // single|double|long
	MS           int             `json:"ms,omitempty"`
	Direction    string          `json:"direction,omitempty"` // up|down|left|right
	Combo        string          `json:"combo,omitempty"`
	Button       string          `json:"button,omitempty"`
	URL          string          `json:"url,omitempty"`
	ValueName    string          `json:"value_name,omitempty"`
	Text         string          `json:"text,omitempty"`
	Fields       []flowFillField `json:"fields,omitempty"`
	Submit       string          `json:"submit,omitempty"`
	Box          []float64       `json:"box,omitempty"` // [x1,y1,x2,y2] 0..1000
	Reason       string          `json:"reason,omitempty"`
	resolvedText string
}

type flowItem struct {
	Ref      string
	Type     string
	Label    string
	Value    string
	State    string
	Selected bool
	Focused  bool
	El       *types.ScreenElement
}

type flowObs struct {
	Items   []flowItem
	ByRef   map[string]flowItem
	Context []string
	App     string
	Mode    string // "tree" | "ocr"
	Sig     string
	Text    string
	Els     []types.ScreenElement
}

type flowWatchEvent struct {
	Kind string // "frame" | "modal"
	Note string
}

type flowResolved struct {
	Target *flowItem
	Pt     *normPt
	ToPt   *normPt
	Screen [2]int
	ToScr  [2]int
	Obs    flowObs
}

type flowDriver interface {
	Observe(beforeText string, useTree bool) (flowObs, error)
	Shot(crop *[4]float64) (flowShot, error)
	Thumb() (flowImage, error)
	ScreenSize() (int, int)
	Act(step flowStep, res flowResolved) (string, error)
	Watch(ctx context.Context, onChange func(flowWatchEvent)) func()
}

var (
	errBlockedIrreversible = errors.New("blocked irreversible action")
	errStaleZoom           = errors.New("stale zoom")
)

func blockedIrreversibleErr(why string) error {
	return fmt.Errorf("%w (%s): rerun with --allow-risky if intended", errBlockedIrreversible, why)
}

func targetFor(obs flowObs, ref string) *flowItem {
	if ref == "" {
		return nil
	}
	if it, ok := obs.ByRef[ref]; ok {
		cp := it
		return &cp
	}
	return nil
}

func isEffortRejectBody(body string) bool {
	lo := strings.ToLower(body)
	for _, kw := range []string{"effort", "reasoning", "output_config", "unknown field", "unsupported", "unrecognized", "extra_forbidden", "extra inputs are not permitted"} {
		if strings.Contains(lo, kw) {
			return true
		}
	}
	return false
}

func isEagerRejectBody(body string) bool {
	lo := strings.ToLower(body)
	for _, kw := range []string{"eager_input_streaming", "unknown field", "unrecognized", "extra_forbidden", "extra inputs are not permitted", "not supported"} {
		if strings.Contains(lo, kw) {
			return true
		}
	}
	return false
}

var (
	reIrreversibleEN = regexp.MustCompile(`(?i)\b(delete|remove|erase|reset|factory|sign\s*out|log\s*out|logout|buy|purchase|subscribe|pay|checkout|place\s+order|confirm\s+payment|transfer|send|post|publish|submit\s+order|uninstall|revoke|terminate|destroy|wipe|format)\b`)
	reIrreversibleZH = regexp.MustCompile(`(刪除|删除|移除|抹掉|抹除|重置|登出|退出登錄|退出登录|購買|购买|支付|付款|轉帳|转账|下單|下单|確認付款|确认付款|確認支付|确认支付|發送|发送|註銷|注销|卸載|卸载)`)
	reGenericConfirm = regexp.MustCompile(`(?i)^(ok|confirm|continue|yes|allow|agree|proceed|done|確定|确定|確認|确认|繼續|继续|好|同意)$`)
)

func isIrreversibleText(s string) bool {
	return reIrreversibleEN.MatchString(s) || reIrreversibleZH.MatchString(s)
}

func effectRank(eff string) int {
	switch eff {
	case "irreversible":
		return 2
	case "mutating":
		return 1
	default:
		return 0
	}
}

// assessFlowEffect computes the asymmetric risk level of a step: local rules can
// never be downgraded by the model, while model escalations are always honored.
func assessFlowEffect(step flowStep, target *flowItem, obs flowObs) (string, string) {
	localEff := "benign"
	reason := ""
	screenText := strings.Join(obs.Context, " ")

	checkLabel := func(lbl string) {
		if lbl == "" {
			return
		}
		if isIrreversibleText(lbl) {
			localEff = "irreversible"
			reason = fmt.Sprintf("irreversible target %q", lbl)
		} else if reGenericConfirm.MatchString(strings.TrimSpace(lbl)) && isIrreversibleText(screenText) {
			localEff = "irreversible"
			reason = fmt.Sprintf("confirm %q on risky screen", lbl)
		}
	}

	switch step.Action {
	case "tap", "toggle":
		if target != nil {
			checkLabel(target.Label)
		}
		if localEff != "irreversible" && step.Label != "" {
			checkLabel(step.Label)
		}
		if localEff == "benign" && step.Action == "toggle" {
			localEff = "mutating"
		}
	case "type":
		localEff = "mutating"
		if target != nil {
			checkLabel(target.Label)
		}
	case "fill":
		localEff = "mutating"
		for _, f := range step.Fields {
			if f.Ref != "" {
				if it, ok := obs.ByRef[f.Ref]; ok {
					checkLabel(it.Label)
				}
			}
			if f.Label != "" {
				checkLabel(f.Label)
			}
		}
		if step.Submit != "" {
			checkLabel(step.Submit)
		}
	case "button":
		if strings.EqualFold(step.Button, "LOCK") {
			localEff = "mutating"
		}
	case "key":
		c := strings.ToLower(step.Combo)
		if strings.Contains(c, "delete") || strings.Contains(c, "backspace") {
			localEff = "mutating"
		}
	}

	if effectRank(step.Effect) > effectRank(localEff) {
		localEff = step.Effect
		if reason == "" {
			reason = "model marked " + step.Effect
		}
	}
	return localEff, reason
}

type invalidBatchError struct{ msg string }

func (e invalidBatchError) Error() string { return e.msg }

type batchCheckState struct {
	zoomCount     int
	hasActiveZoom bool
	visionMode    string
	strictValues  bool
	values        map[string]string
}

var soloActions = map[string]bool{"zoom": true, "look": true, "done": true, "blocked": true}

func validateFlowBatch(steps []flowStep, obs flowObs, st batchCheckState) ([]flowStep, error) {
	if len(steps) == 0 {
		return nil, invalidBatchError{"steps must contain 1..8 actions"}
	}
	if len(steps) > 8 {
		return nil, invalidBatchError{fmt.Sprintf("too many steps (%d > 8)", len(steps))}
	}
	out := make([]flowStep, len(steps))
	for i, s := range steps {
		if soloActions[s.Action] && len(steps) > 1 {
			return nil, invalidBatchError{fmt.Sprintf("%s must be the only step in its batch", s.Action)}
		}
		if s.Ref != "" {
			if _, ok := obs.ByRef[s.Ref]; !ok {
				return nil, invalidBatchError{fmt.Sprintf("step %d: unknown ref %q", i+1, s.Ref)}
			}
		}
		switch s.Action {
		case "tap":
			if s.Ref == "" && s.Label == "" && (s.X == nil || s.Y == nil) {
				return nil, invalidBatchError{fmt.Sprintf("step %d: tap needs ref, label, or x+y", i+1)}
			}
		case "toggle":
			if s.Ref == "" && s.Label == "" {
				return nil, invalidBatchError{fmt.Sprintf("step %d: toggle needs ref or label", i+1)}
			}
		case "type":
			txt, err := resolveStepText(s.ValueName, s.Text, st)
			if err != nil {
				return nil, invalidBatchError{fmt.Sprintf("step %d: %s", i+1, err.Error())}
			}
			s.resolvedText = txt
		case "fill":
			if len(s.Fields) == 0 || len(s.Fields) > 10 {
				return nil, invalidBatchError{fmt.Sprintf("step %d: fill needs 1..10 fields", i+1)}
			}
			fields := make([]flowFillField, len(s.Fields))
			for j, f := range s.Fields {
				if f.Ref == "" && f.Label == "" {
					return nil, invalidBatchError{fmt.Sprintf("step %d field %d: needs ref or label", i+1, j+1)}
				}
				if f.Ref != "" {
					if _, ok := obs.ByRef[f.Ref]; !ok {
						return nil, invalidBatchError{fmt.Sprintf("step %d field %d: unknown ref %q", i+1, j+1, f.Ref)}
					}
				}
				txt, err := resolveStepText(f.ValueName, f.Text, st)
				if err != nil {
					return nil, invalidBatchError{fmt.Sprintf("step %d field %d: %s", i+1, j+1, err.Error())}
				}
				f.resolvedText = txt
				fields[j] = f
			}
			s.Fields = fields
		case "swipe":
			if s.Direction == "" && (s.X == nil || s.Y == nil || s.ToX == nil || s.ToY == nil) {
				return nil, invalidBatchError{fmt.Sprintf("step %d: swipe needs direction (up|down|left|right) or x,y,to_x,to_y", i+1)}
			}
			if s.Direction != "" && s.Direction != "up" && s.Direction != "down" && s.Direction != "left" && s.Direction != "right" {
				return nil, invalidBatchError{fmt.Sprintf("step %d: invalid swipe direction %q", i+1, s.Direction)}
			}
		case "drag":
			if s.X == nil || s.Y == nil || s.ToX == nil || s.ToY == nil {
				return nil, invalidBatchError{fmt.Sprintf("step %d: drag needs x, y, to_x, to_y", i+1)}
			}
		case "key":
			if strings.TrimSpace(s.Combo) == "" {
				return nil, invalidBatchError{fmt.Sprintf("step %d: key needs combo", i+1)}
			}
		case "button":
			b := strings.ToUpper(strings.TrimSpace(s.Button))
			switch b {
			case "HOME", "LOCK", "VOLUME_UP", "VOLUME_DOWN", "ENTER":
				s.Button = b
			default:
				return nil, invalidBatchError{fmt.Sprintf("step %d: invalid button %q", i+1, s.Button)}
			}
		case "url":
			if strings.TrimSpace(s.URL) == "" {
				return nil, invalidBatchError{fmt.Sprintf("step %d: url needs url", i+1)}
			}
		case "zoom":
			if st.visionMode == "never" {
				return nil, invalidBatchError{"zoom is disabled under --vision never"}
			}
			if st.hasActiveZoom {
				return nil, invalidBatchError{"nested zoom is not allowed; act on the current close-up or call look"}
			}
			if st.zoomCount >= 2 {
				return nil, invalidBatchError{"zoom budget exhausted (max 2 per flow)"}
			}
			if len(s.Box) != 4 || s.Box[0] < 0 || s.Box[1] < 0 || s.Box[2] > 1000 || s.Box[3] > 1000 || s.Box[2]-s.Box[0] < 40 || s.Box[3]-s.Box[1] < 40 {
				return nil, invalidBatchError{"zoom box must be [x1,y1,x2,y2] within 0..1000 with width/height >= 40"}
			}
		case "look":
			if st.visionMode == "never" {
				return nil, invalidBatchError{"look is disabled under --vision never"}
			}
		case "done", "blocked":
		default:
			return nil, invalidBatchError{fmt.Sprintf("step %d: unknown action %q", i+1, s.Action)}
		}
		out[i] = s
	}
	return out, nil
}

func resolveStepText(valueName, text string, st batchCheckState) (string, error) {
	if valueName != "" {
		v, ok := st.values[valueName]
		if !ok {
			return "", fmt.Errorf("unknown value_name %q", valueName)
		}
		return v, nil
	}
	if st.strictValues {
		return "", fmt.Errorf("literal text forbidden under --strict-values; pass value_name")
	}
	if text == "" {
		return "", fmt.Errorf("needs value_name or text")
	}
	return text, nil
}

// ── Surface formatting & Phase 4 AX/OCR Delta Diff ───────────

func formatItemLine(it flowItem) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s [%s] %q", it.Ref, it.Type, it.Label)
	if it.Value != "" {
		fmt.Fprintf(&b, " = %q", it.Value)
	}
	if it.State != "" {
		fmt.Fprintf(&b, " (%s)", it.State)
	}
	if it.Selected {
		b.WriteString(" (selected)")
	}
	if it.Focused {
		b.WriteString(" (focused)")
	}
	return b.String()
}

func formatSurfaceFull(obs flowObs) string {
	var b strings.Builder
	fmt.Fprintf(&b, "App: %s (%s, %d controls)\n", obs.App, obs.Mode, len(obs.Items))
	if len(obs.Items) == 0 {
		b.WriteString("Controls: (none)\n")
	} else {
		b.WriteString("Controls:\n")
		for _, it := range obs.Items {
			b.WriteString("  " + formatItemLine(it) + "\n")
		}
	}
	if len(obs.Context) > 0 {
		b.WriteString("Text: " + strings.Join(obs.Context, " | ") + "\n")
	}
	return b.String()
}

func refNum(ref string) (int, bool) {
	s := strings.TrimPrefix(strings.TrimPrefix(ref, "@"), "e")
	n, err := strconv.Atoi(s)
	return n, err == nil
}

func compactRefRanges(refs []string) string {
	if len(refs) == 0 {
		return ""
	}
	var out []string
	start := refs[0]
	prev := refs[0]
	prevN, prevOK := refNum(refs[0])
	flush := func() {
		if start == prev {
			out = append(out, start)
		} else {
			out = append(out, start+".."+prev)
		}
	}
	for _, r := range refs[1:] {
		n, ok := refNum(r)
		if prevOK && ok && n == prevN+1 {
			prev, prevN = r, n
			continue
		}
		flush()
		start, prev, prevN, prevOK = r, r, n, ok
	}
	flush()
	return strings.Join(out, ", ")
}

// formatSurfaceDelta emits a compact delta when >=40% of controls match the
// previous observation on the same app/mode, saving prompt tokens on follow-up turns.
func formatSurfaceDelta(prev *flowObs, cur flowObs) string {
	if prev == nil || prev.App != cur.App || prev.Mode != cur.Mode || len(prev.Items) == 0 || len(cur.Items) == 0 {
		return formatSurfaceFull(cur)
	}
	prevLines := make(map[string]string, len(prev.Items))
	for _, it := range prev.Items {
		prevLines[it.Ref] = formatItemLine(it)
	}
	var unchanged, changed, added []string
	curSet := make(map[string]bool, len(cur.Items))
	for _, it := range cur.Items {
		curSet[it.Ref] = true
		line := formatItemLine(it)
		if old, ok := prevLines[it.Ref]; ok {
			if old == line {
				unchanged = append(unchanged, it.Ref)
			} else {
				changed = append(changed, line)
			}
		} else {
			added = append(added, line)
		}
	}
	var removed []string
	for _, it := range prev.Items {
		if !curSet[it.Ref] {
			removed = append(removed, it.Ref)
		}
	}
	denom := max(len(prev.Items), len(cur.Items))
	if float64(len(unchanged))/float64(denom) < 0.40 {
		return formatSurfaceFull(cur)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "App: %s (%s, delta from prior round)\n", cur.App, cur.Mode)
	if len(unchanged) > 0 {
		fmt.Fprintf(&b, "Unchanged controls (still valid): %s\n", compactRefRanges(unchanged))
	}
	if len(changed) > 0 {
		b.WriteString("Changed controls:\n")
		for _, l := range changed {
			b.WriteString("  " + l + "\n")
		}
	}
	if len(added) > 0 {
		b.WriteString("Added controls:\n")
		for _, l := range added {
			b.WriteString("  " + l + "\n")
		}
	}
	if len(removed) > 0 {
		fmt.Fprintf(&b, "Removed controls: %s\n", compactRefRanges(removed))
	}
	prevCtx := strings.Join(prev.Context, " | ")
	curCtx := strings.Join(cur.Context, " | ")
	if curCtx != prevCtx && curCtx != "" {
		b.WriteString("Text: " + curCtx + "\n")
	}
	return b.String()
}

// ── Prompt-cache compaction & Effort escalation ──────────────

const (
	flowCompactHighWater = 4
	flowCompactKeep      = 1
	flowCompactKeepZoom  = 2
)

// compactMessagesForCache keeps messages append-only until length exceeds
// highWater, then trims oldest pairs while retaining the first user message
// + latest keepPairs rounds so Anthropic prompt caches stay warm.
func compactMessagesForCache(msgs []map[string]any, highWater, keepPairs int) []map[string]any {
	if highWater <= 0 {
		highWater = flowCompactHighWater
	}
	if keepPairs <= 0 {
		keepPairs = flowCompactKeep
	}
	if len(msgs) <= highWater {
		return msgs
	}
	tail := keepPairs * 2
	if len(msgs) <= 1+tail {
		return msgs
	}
	out := make([]map[string]any, 0, 1+tail)
	out = append(out, msgs[0])
	out = append(out, msgs[len(msgs)-tail:]...)
	return out
}

func escalateEffort(cur string) string {
	switch cur {
	case "none", "low":
		return "medium"
	case "medium":
		return "high"
	default:
		return cur
	}
}

// ── Tool schema & System prompt ──────────────────────────────

const flowSystemPrompt = `Operate a real iPhone via "iphone".
1. Batch 1..8 confident ordered steps: current "@eN" refs or dynamic "label" for sheet/alert controls opened by an earlier step.
2. Use "fill" for multi-field forms (atomic on-device, optional "submit"); "value_name" for caller values or secret; never invent credentials.
3. Use 0..1000 (x,y) only with no ref/label (icons, canvases, images); zoom small/crowded targets first with "zoom" [x1,y1,x2,y2], then coords are 0..1000 in the crop.
4. Set "effect" on every step: "benign", "mutating", "irreversible" (buy/pay/delete/send/sign-out/reset/erase); never irreversible unless required by the goal.
5. "done" only when the screen visibly meets the goal; "blocked" on permission, CAPTCHA, error, or missing credential. When a batch finishes the goal, set "expect" to distinctive post-action screen text to verify locally and finish without an extra round.`

const iphoneToolDescription = "Execute 1..8 iPhone UI actions."

func iphoneToolSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"steps": map[string]any{
				"type":     "array",
				"minItems": 1,
				"maxItems": 8,
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"action":     map[string]any{"type": "string", "enum": []string{"tap", "toggle", "type", "fill", "swipe", "drag", "key", "button", "url", "zoom", "look", "done", "blocked"}},
						"effect":     map[string]any{"type": "string", "enum": []string{"benign", "mutating", "irreversible"}},
						"ref":        map[string]any{"type": "string"},
						"label":      map[string]any{"type": "string"},
						"x":          map[string]any{"type": "number"},
						"y":          map[string]any{"type": "number"},
						"to_x":       map[string]any{"type": "number"},
						"to_y":       map[string]any{"type": "number"},
						"style":      map[string]any{"type": "string", "enum": []string{"single", "double", "long"}},
						"ms":         map[string]any{"type": "integer"},
						"direction":  map[string]any{"type": "string", "enum": []string{"up", "down", "left", "right"}},
						"combo":      map[string]any{"type": "string"},
						"button":     map[string]any{"type": "string", "enum": []string{"HOME", "LOCK", "VOLUME_UP", "VOLUME_DOWN", "ENTER"}},
						"url":        map[string]any{"type": "string"},
						"value_name": map[string]any{"type": "string"},
						"text":       map[string]any{"type": "string"},
						"submit":     map[string]any{"type": "string"},
						"fields": map[string]any{
							"type": "array",
							"items": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"ref":        map[string]any{"type": "string"},
									"label":      map[string]any{"type": "string"},
									"value_name": map[string]any{"type": "string"},
									"text":       map[string]any{"type": "string"},
								},
							},
						},
						"box":    map[string]any{"type": "array", "items": map[string]any{"type": "number"}},
						"reason": map[string]any{"type": "string"},
					},
					"required": []string{"action"},
				},
			},
			"expect": map[string]any{"type": "string"},
		},
		"required": []string{"steps"},
	}
}

func extractFallbackJSON(text string) string {
	s := strings.TrimSpace(text)
	if idx := strings.Index(s, "```"); idx >= 0 {
		rest := s[idx+3:]
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			rest = rest[nl+1:]
		}
		if end := strings.Index(rest, "```"); end >= 0 {
			s = strings.TrimSpace(rest[:end])
		}
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return ""
}

// ── Main Vision+AX/OCR Streaming Batch Agent Loop ────────────

type flowAgentResult struct {
	Actions int
	Rounds  int
	Elapsed time.Duration
	Replay  []string
	CanSave bool
	LastObs flowObs
}

var errSurfaceDrifted = errors.New("screen changed externally during inference")

func runFlowAgent(prov flowProvider, o doOpts, drv flowDriver, httpClient *http.Client) (flowAgentResult, error) {
	if httpClient == nil {
		httpClient = newFlowHTTPClient()
		warmFlowEndpoint(httpClient, prov.URL)
	}
	values := make(map[string]string, len(o.values))
	var valNames []string
	for _, v := range o.values {
		values[v.name] = v.text
		valNames = append(valNames, v.name)
	}
	visionMode := o.vision
	if visionMode == "" {
		visionMode = "auto"
	}
	baseEffort := o.effort
	if baseEffort == "" {
		baseEffort = strings.ToLower(firstEnv("IPH_FLOW_EFFORT"))
	}
	if baseEffort == "" {
		baseEffort = "low"
	}
	effortSupported := baseEffort != "none"
	eagerSupported := true

	start := time.Now()
	var prevObs *flowObs
	var lastSig string
	var lastText string
	pendingExpect := ""
	pendingExpectPrevSig := ""
	var activeShot *flowShot
	var activeZoom *normRegion
	var zoomBaseThumb *flowImage
	zoomCount := 0
	noChangeRounds := 0
	escalateNext := false
	forceVisionNext := false
	useTree := o.tree || len(o.values) > 0
	var msgs []map[string]any
	var res flowAgentResult
	res.CanSave = true

	var roundNotes []string

	for round := 1; round <= o.steps; round++ {
		res.Rounds = round
		obs, err := drv.Observe(lastText, useTree)
		if err != nil {
			return res, err
		}
		res.LastObs = obs
		if pendingExpect != "" && obs.Sig != pendingExpectPrevSig && untilSeen(pendingExpect, obs.Text) {
			res.Elapsed = time.Since(start)
			fmt.Printf("done: verified %q on screen after %d action(s) in %.1fs\n", pendingExpect, res.Actions, res.Elapsed.Seconds())
			return res, nil
		}
		pendingExpect = ""
		if lastSig != "" {
			if obs.Sig == lastSig {
				noChangeRounds++
			} else {
				noChangeRounds = 0
			}
		}
		lastSig = obs.Sig

		if untilSeen(o.until, obs.Text) {
			res.Elapsed = time.Since(start)
			fmt.Printf("done: %q on screen after %d action(s) in %.1fs\n", o.until, res.Actions, res.Elapsed.Seconds())
			return res, nil
		}
		if noChangeRounds >= 3 {
			return res, fmt.Errorf("screen unchanged for 3 consecutive rounds; stopping to avoid loop")
		}
		if noChangeRounds >= 1 {
			escalateNext = true
		}

		needVision := visionMode == "always" || forceVisionNext || (visionMode == "auto" && len(obs.Items) == 0)
		forceVisionNext = false
		var roundShot *flowShot
		if activeZoom != nil && activeShot != nil {
			roundShot = activeShot
		} else if needVision && visionMode != "never" {
			if sh, err := drv.Shot(nil); err == nil {
				activeShot = &sh
				roundShot = &sh
			}
		}

		// Build prompt text (delta diff on steady-state follow-up rounds)
		var prompt strings.Builder
		if round == 1 {
			fmt.Fprintf(&prompt, "Goal: %s\n", o.goal)
			if len(valNames) > 0 {
				fmt.Fprintf(&prompt, "Supplied value_names (text kept local): %s\n", strings.Join(valNames, ", "))
			}
			if o.until != "" {
				fmt.Fprintf(&prompt, "Completion criterion (--until): %q must appear on screen.\n", o.until)
			}
		}
		if len(roundNotes) > 0 {
			prompt.WriteString("Prior round results:\n")
			for _, n := range roundNotes {
				prompt.WriteString("  - " + n + "\n")
			}
			roundNotes = nil
		}
		if activeZoom != nil {
			fmt.Fprintf(&prompt, "Close-up zoom view (coordinates 0..1000 map inside this crop).\n")
		}
		prompt.WriteString(formatSurfaceDelta(prevObs, obs))
		obsCopy := obs
		prevObs = &obsCopy

		userMsg := buildUserMessage(prov.Kind, prompt.String(), roundShot)
		msgs = append(msgs, userMsg)
		keepPairs := flowCompactKeep
		if activeZoom != nil {
			keepPairs = flowCompactKeepZoom
		}
		msgs = compactMessagesForCache(msgs, flowCompactHighWater, keepPairs)

		curEffort := baseEffort
		if escalateNext && curEffort != "none" {
			curEffort = escalateEffort(curEffort)
		}
		escalateNext = false

		// Parallel live MJPEG watcher while LLM thinks
		callCtx, cancelCall := context.WithCancel(context.Background())
		var driftMu sync.Mutex
		drifted := false
		var stopWatch func()
		if !o.noWatch {
			stopWatch = drv.Watch(callCtx, func(ev flowWatchEvent) {
				driftMu.Lock()
				if !drifted {
					drifted = true
					cancelCall()
				}
				driftMu.Unlock()
			})
		}

		// Pipelining state (Phase 2): execute safe steps as they close in the SSE stream
		// unless dry-run, --no-stream, or first step might need whole-batch risk check.
		// To preserve whole-batch risk abort BEFORE step 1 runs, we execute safe steps
		// incrementally only when they pass validation + risk check; if ANY step in the
		// stream is risky we cancel the stream immediately before executing it!
		var (
			pipeEnabled    = !o.noStream && !o.dryRun
			pipeExecuted   int
			pipeNotes      []string
			pipeErr        error
			modalMu        sync.Mutex
			modalEvent     string
			batchStopWatch func()
		)
		checkState := batchCheckState{
			zoomCount:     zoomCount,
			hasActiveZoom: activeZoom != nil,
			visionMode:    visionMode,
			strictValues:  o.strictValues,
			values:        values,
		}

		startMidBatchWatch := func() {
			if batchStopWatch != nil || o.noWatch {
				return
			}
			batchStopWatch = drv.Watch(context.Background(), func(ev flowWatchEvent) {
				if ev.Kind == "modal" {
					modalMu.Lock()
					if modalEvent == "" {
						modalEvent = ev.Note
					}
					modalMu.Unlock()
				}
			})
		}

		modalSkip := func(st flowStep) string {
			modalMu.Lock()
			mod := modalEvent
			modalMu.Unlock()
			if mod != "" && st.Label == "" {
				return fmt.Sprintf("skipped %s (unexpected modal: %s)", st.Action, mod)
			}
			return ""
		}

		execOne := func(st flowStep, curZoom *normRegion) (string, error) {
			target := targetFor(obs, st.Ref)
			eff, why := assessFlowEffect(st, target, obs)
			if eff == "irreversible" && !o.allowRisky {
				return "", blockedIrreversibleErr(why)
			}
			resolved := flowResolved{Target: target, Obs: obs}
			sw, sh := drv.ScreenSize()
			if activeShot != nil && activeShot.ScreenW > 0 {
				sw, sh = activeShot.ScreenW, activeShot.ScreenH
			}
			if st.X != nil && st.Y != nil {
				pt := normPt{X: *st.X, Y: *st.Y}
				if curZoom != nil {
					pt = mapFromCrop(pt, *curZoom)
				}
				resolved.Pt = &pt
				sx, sy := normToScreen(pt, sw, sh)
				resolved.Screen = [2]int{sx, sy}
			}
			if st.ToX != nil && st.ToY != nil {
				pt := normPt{X: *st.ToX, Y: *st.ToY}
				if curZoom != nil {
					pt = mapFromCrop(pt, *curZoom)
				}
				resolved.ToPt = &pt
				sx, sy := normToScreen(pt, sw, sh)
				resolved.ToScr = [2]int{sx, sy}
			}
			// Stale zoom guard before acting on zoomed coordinates (thumb-only, no JPEG re-encode)
			if curZoom != nil && zoomBaseThumb != nil && resolved.Pt != nil {
				if freshThumb, err := drv.Thumb(); err == nil {
					if patchChanged(*zoomBaseThumb, freshThumb, *resolved.Pt, 0.12) {
						activeZoom = nil
						zoomBaseThumb = nil
						return "", fmt.Errorf("%w: target area changed before tap; re-observing full screen", errStaleZoom)
					}
				}
			}
			beforeThumb := (*flowImage)(nil)
			if activeShot != nil && activeShot.Thumb.Width > 0 {
				cp := activeShot.Thumb
				beforeThumb = &cp
			}
			note, err := drv.Act(st, resolved)
			if err != nil {
				return "", err
			}
			res.Actions++
			if st.Action == "type" || st.Action == "fill" {
				res.CanSave = false
			} else if rep := replayTokenFor(st, target, resolved); rep != "" {
				res.Replay = append(res.Replay, rep)
			}
			// Local pixel-diff verification for directional swipes when a shot exists
			if beforeThumb != nil && st.Action == "swipe" && st.Direction != "" {
				if afterThumb, err := drv.Thumb(); err == nil {
					if !scrollMoved(*beforeThumb, afterThumb, st.Direction) {
						note += " (no visible scroll motion)"
					}
				}
			}
			return note, nil
		}

		onStreamStep := func(raw json.RawMessage) error {
			if !pipeEnabled {
				return nil
			}
			var st flowStep
			if err := json.Unmarshal(raw, &st); err != nil {
				return nil
			}
			if soloActions[st.Action] {
				return nil // handled after full batch arrives
			}
			valid, err := validateFlowBatch([]flowStep{st}, obs, checkState)
			if err != nil {
				return nil
			}
			st = valid[0]
			if skip := modalSkip(st); skip != "" {
				pipeNotes = append(pipeNotes, skip)
				return nil
			}
			// Stop pre-inference drift watcher once we start mutating the screen
			if stopWatch != nil {
				stopWatch()
				stopWatch = nil
			}
			startMidBatchWatch()
			note, err := execOne(st, activeZoom)
			if err != nil {
				pipeErr = err
				if errors.Is(err, errBlockedIrreversible) {
					cancelCall()
				}
				return err
			}
			pipeExecuted++
			pipeNotes = append(pipeNotes, note)
			return nil
		}

		tLLM := time.Now()
		includeEager := !o.noStream && eagerSupported
		sr, callErr := callFlowLLM(callCtx, httpClient, prov, msgs, curEffort, effortSupported, includeEager, !o.noStream, onStreamStep)
		// HTTP 400 fallback: named eager_input_streaming rejection first, then
		// effort/reasoning parameters, then a generic eager rejection.
		var httpErr *httpStatusError
		if errors.As(callErr, &httpErr) && httpErr.Status == 400 && pipeExecuted == 0 {
			if eagerSupported && !o.noStream && strings.Contains(strings.ToLower(httpErr.Body), "eager_input_streaming") {
				eagerSupported = false
				sr, callErr = callFlowLLM(callCtx, httpClient, prov, msgs, curEffort, effortSupported, false, !o.noStream, onStreamStep)
			}
			if errors.As(callErr, &httpErr) && httpErr.Status == 400 && effortSupported && curEffort != "none" && pipeExecuted == 0 && isEffortRejectBody(httpErr.Body) {
				effortSupported = false
				sr, callErr = callFlowLLM(callCtx, httpClient, prov, msgs, "none", false, !o.noStream && eagerSupported, !o.noStream, onStreamStep)
				if errors.As(callErr, &httpErr) && httpErr.Status == 400 && pipeExecuted == 0 && eagerSupported && !o.noStream && isEagerRejectBody(httpErr.Body) {
					eagerSupported = false
					sr, callErr = callFlowLLM(callCtx, httpClient, prov, msgs, "none", false, false, !o.noStream, onStreamStep)
				}
			}
			if errors.As(callErr, &httpErr) && httpErr.Status == 400 && pipeExecuted == 0 && eagerSupported && !o.noStream && isEagerRejectBody(httpErr.Body) {
				eagerSupported = false
				sr, callErr = callFlowLLM(callCtx, httpClient, prov, msgs, curEffort, effortSupported, false, !o.noStream, onStreamStep)
			}
		}
		if stopWatch != nil {
			stopWatch()
			stopWatch = nil
		}
		if batchStopWatch != nil {
			batchStopWatch()
			batchStopWatch = nil
		}
		cancelCall()
		llmMs := time.Since(tLLM).Milliseconds()

		driftMu.Lock()
		wasDrifted := drifted
		driftMu.Unlock()
		if wasDrifted && pipeExecuted == 0 {
			fmt.Printf("%2d %-9s %4dms  re-observing (screen changed externally)\n", round, prov.Name, llmMs)
			msgs = msgs[:len(msgs)-1] // discard stale user turn
			round--
			continue
		}
		printRound := func(notes []string, streamed bool) {
			streamTag := ""
			if streamed {
				streamTag = " (streamed)"
			}
			fmt.Printf("%2d %-9s %4dms  %s%s%s\n", round, prov.Name, llmMs, strings.Join(notes, "; "), streamTag, cacheTag(sr))
		}
		finishPartialStream := func(extraErr error) {
			notes := append([]string(nil), pipeNotes...)
			if extraErr != nil {
				notes = append(notes, "error: "+extraErr.Error())
			}
			printRound(notes, sr.Streamed)
			lastText = obs.Text
			roundNotes = append(roundNotes, notes...)
			escalateNext = true
		}

		if pipeErr != nil {
			if errors.Is(pipeErr, errBlockedIrreversible) {
				return res, pipeErr
			}
			if errors.Is(pipeErr, errStaleZoom) {
				roundNotes = append(roundNotes, pipeErr.Error())
				escalateNext = true
				continue
			}
			if pipeExecuted > 0 {
				finishPartialStream(pipeErr)
				continue
			}
		}
		if callErr != nil && pipeExecuted == 0 {
			return res, fmt.Errorf("LLM request failed: %w", callErr)
		}

		// Parse full step batch
		argsJSON := sr.ToolArgs
		if argsJSON == "" && sr.Text != "" {
			argsJSON = extractFallbackJSON(sr.Text)
		}
		var batch struct {
			Steps  []flowStep `json:"steps"`
			Expect string     `json:"expect"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &batch); err != nil {
			if pipeExecuted > 0 {
				finishPartialStream(nil)
				continue
			}
			roundNotes = append(roundNotes, "invalid tool JSON; call tool `iphone` with {\"steps\":[...]}")
			escalateNext = true
			continue
		}

		validSteps, valErr := validateFlowBatch(batch.Steps, obs, checkState)
		if valErr != nil {
			if pipeExecuted > 0 {
				finishPartialStream(nil)
				continue
			}
			roundNotes = append(roundNotes, "invalid batch: "+valErr.Error())
			escalateNext = true
			continue
		}

		// Pre-validate whole-batch risk BEFORE executing step 1 (when not already pipelined)
		if pipeExecuted == 0 && !o.allowRisky {
			for _, st := range validSteps {
				if eff, why := assessFlowEffect(st, targetFor(obs, st.Ref), obs); eff == "irreversible" {
					return res, blockedIrreversibleErr(why)
				}
			}
		}

		// Record assistant turn for multi-turn history
		msgs = append(msgs, buildAssistantMessage(prov.Kind, sr, argsJSON))

		// Handle solo actions
		first := validSteps[0]
		switch first.Action {
		case "done":
			fmt.Printf("%2d %-9s %4dms  done%s\n", round, prov.Name, llmMs, cacheTag(sr))
			if o.until != "" && !untilSeen(o.until, obs.Text) {
				roundNotes = append(roundNotes, fmt.Sprintf("done rejected: %q is not yet visible on screen", o.until))
				escalateNext = true
				continue
			}
			res.Elapsed = time.Since(start)
			fmt.Printf("done: %d action(s) in %.1fs (verify the outcome independently)\n", res.Actions, res.Elapsed.Seconds())
			return res, nil
		case "blocked":
			why := first.Reason
			if why == "" {
				why = "blocked"
			}
			fmt.Printf("%2d %-9s %4dms  blocked: %s\n", round, prov.Name, llmMs, why)
			return res, fmt.Errorf("blocked: %s", why)
		case "look":
			fmt.Printf("%2d %-9s %4dms  look\n", round, prov.Name, llmMs)
			activeZoom = nil
			zoomBaseThumb = nil
			forceVisionNext = true
			useTree = true // look also refreshes accessibility tree if OCR missed controls
			appendToolResult(prov.Kind, sr.ToolID, "attached fresh screenshot and UI tree", &msgs)
			continue
		case "zoom":
			box := [4]float64{first.Box[0], first.Box[1], first.Box[2], first.Box[3]}
			fmt.Printf("%2d %-9s %4dms  zoom [%.0f,%.0f,%.0f,%.0f]\n", round, prov.Name, llmMs, box[0], box[1], box[2], box[3])
			sh, err := drv.Shot(&box)
			if err != nil {
				roundNotes = append(roundNotes, "zoom failed: "+err.Error())
				continue
			}
			zoomCount++
			activeShot = &sh
			activeZoom = sh.Region
			thumbCopy := sh.Thumb
			zoomBaseThumb = &thumbCopy
			escalateNext = true
			appendToolResult(prov.Kind, sr.ToolID, "attached close-up zoom image", &msgs)
			continue
		}

		if o.dryRun {
			var labels []string
			for _, st := range validSteps {
				labels = append(labels, describeFlowStep(st))
			}
			fmt.Printf("%2d %-9s %4dms  dry-run: %s\n", round, prov.Name, llmMs, strings.Join(labels, " -> "))
			return res, nil
		}

		// Execute any remaining steps not already pipelined
		notes := append([]string(nil), pipeNotes...)
		var stepErr error
		if pipeExecuted < len(validSteps) {
			startMidBatchWatch()
			for idx := pipeExecuted; idx < len(validSteps); idx++ {
				st := validSteps[idx]
				if skip := modalSkip(st); skip != "" {
					notes = append(notes, skip)
					continue
				}
				n, err := execOne(st, activeZoom)
				if err != nil {
					stepErr = err
					notes = append(notes, "error: "+err.Error())
					break
				}
				notes = append(notes, n)
			}
			if batchStopWatch != nil {
				batchStopWatch()
				batchStopWatch = nil
			}
		}

		activeZoom = nil
		zoomBaseThumb = nil
		lastText = obs.Text
		printRound(notes, sr.Streamed && pipeExecuted > 0)
		appendToolResult(prov.Kind, sr.ToolID, strings.Join(notes, "\n"), &msgs)
		roundNotes = append(roundNotes, notes...)
		if stepErr != nil {
			escalateNext = true
		}
		if exp := strings.TrimSpace(batch.Expect); stepErr == nil && pipeErr == nil && !o.dryRun && o.until == "" && exp != "" && !untilSeen(exp, obs.Text) {
			pendingExpect = exp
			pendingExpectPrevSig = lastSig
		} else {
			pendingExpect = ""
		}
		useTree = o.tree || len(o.values) > 0
	}
	if pendingExpect != "" {
		if obs, err := drv.Observe(lastText, useTree); err == nil {
			res.LastObs = obs
			if obs.Sig != pendingExpectPrevSig && untilSeen(pendingExpect, obs.Text) {
				res.Elapsed = time.Since(start)
				fmt.Printf("done: verified %q on screen after %d action(s) in %.1fs\n", pendingExpect, res.Actions, res.Elapsed.Seconds())
				return res, nil
			}
		}
	}
	res.Elapsed = time.Since(start)
	return res, fmt.Errorf("step budget (%d) used up without done after %.1fs; run 'iph dump'", o.steps, res.Elapsed.Seconds())
}

func cacheTag(sr streamResult) string {
	if sr.CacheReadTokens > 0 {
		return fmt.Sprintf(" [cache:%d]", sr.CacheReadTokens)
	}
	return ""
}

func describeFlowStep(st flowStep) string {
	if st.Ref != "" {
		return fmt.Sprintf("%s %s", st.Action, st.Ref)
	}
	if st.Label != "" {
		return fmt.Sprintf("%s %q", st.Action, st.Label)
	}
	if st.Direction != "" {
		return fmt.Sprintf("%s %s", st.Action, st.Direction)
	}
	if st.X != nil && st.Y != nil {
		return fmt.Sprintf("%s (%.0f,%.0f)", st.Action, *st.X, *st.Y)
	}
	return st.Action
}

func replayTokenFor(st flowStep, target *flowItem, res flowResolved) string {
	switch st.Action {
	case "tap":
		if target != nil && target.Label != "" {
			return "tap:" + target.Label
		}
		if st.Label != "" {
			return "tap:" + st.Label
		}
		if res.Pt != nil {
			return fmt.Sprintf("tap:%d,%d", res.Screen[0], res.Screen[1])
		}
	case "toggle":
		if target != nil && target.Label != "" {
			return "togg:" + target.Label
		}
		if st.Label != "" {
			return "togg:" + st.Label
		}
	case "swipe":
		if st.Direction != "" {
			return "swipe:" + st.Direction + ":900"
		}
	case "url":
		if st.URL != "" {
			return "url:" + st.URL
		}
	}
	return ""
}

// ── Provider request builders (with Anthropic prompt caching) ─

func buildUserMessage(kind, text string, sh *flowShot) map[string]any {
	if sh == nil {
		if kind == "anthropic" {
			return map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": text}}}
		}
		return map[string]any{"role": "user", "content": text}
	}
	if kind == "anthropic" {
		return map[string]any{
			"role": "user",
			"content": []map[string]any{
				{
					"type": "image",
					"source": map[string]any{
						"type":       "base64",
						"media_type": sh.MediaType,
						"data":       sh.Base64,
					},
				},
				{"type": "text", "text": text},
			},
		}
	}
	return map[string]any{
		"role": "user",
		"content": []map[string]any{
			{"type": "image_url", "image_url": map[string]any{"url": fmt.Sprintf("data:%s;base64,%s", sh.MediaType, sh.Base64)}},
			{"type": "text", "text": text},
		},
	}
}

func buildAssistantMessage(kind string, sr streamResult, argsJSON string) map[string]any {
	if kind == "anthropic" {
		if len(sr.AssistantBlocks) > 0 {
			return map[string]any{"role": "assistant", "content": sr.AssistantBlocks}
		}
		return map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": sr.Text}}}
	}
	if sr.ToolID != "" {
		return map[string]any{
			"role": "assistant",
			"tool_calls": []map[string]any{{
				"id":   sr.ToolID,
				"type": "function",
				"function": map[string]any{
					"name":      "iphone",
					"arguments": argsJSON,
				},
			}},
		}
	}
	return map[string]any{"role": "assistant", "content": sr.Text}
}

func appendToolResult(kind, toolID, content string, msgs *[]map[string]any) {
	if toolID == "" {
		return
	}
	if kind == "anthropic" {
		*msgs = append(*msgs, map[string]any{
			"role": "user",
			"content": []map[string]any{{
				"type":        "tool_result",
				"tool_use_id": toolID,
				"content":     content,
			}},
		})
		return
	}
	*msgs = append(*msgs, map[string]any{
		"role":         "tool",
		"tool_call_id": toolID,
		"content":      content,
	})
}

func applyAnthropicCacheControl(msgs []map[string]any) []map[string]any {
	// Clone shallowly and attach ephemeral cache_control to the second-to-last
	// user message so the shared history prefix caches cleanly across rounds.
	out := make([]map[string]any, len(msgs))
	copy(out, msgs)
	lastUser := -1
	for i := len(out) - 1; i >= 0; i-- {
		if out[i]["role"] == "user" {
			lastUser = i
			break
		}
	}
	if lastUser < 0 {
		return out
	}
	m := make(map[string]any, len(out[lastUser]))
	for k, v := range out[lastUser] {
		m[k] = v
	}
	if blocks, ok := m["content"].([]map[string]any); ok && len(blocks) > 0 {
		cloned := make([]map[string]any, len(blocks))
		for i, b := range blocks {
			cp := make(map[string]any, len(b)+1)
			for k, v := range b {
				cp[k] = v
			}
			if i == len(blocks)-1 {
				cp["cache_control"] = map[string]any{"type": "ephemeral"}
			}
			cloned[i] = cp
		}
		m["content"] = cloned
	}
	out[lastUser] = m
	return out
}

func callFlowLLM(ctx context.Context, client *http.Client, prov flowProvider, msgs []map[string]any, effort string, includeEffort bool, includeEager bool, stream bool, onStep func(json.RawMessage) error) (streamResult, error) {
	if prov.Kind == "anthropic" {
		tool := map[string]any{
			"name":          "iphone",
			"description":   iphoneToolDescription,
			"input_schema":  iphoneToolSchema(),
			"cache_control": map[string]any{"type": "ephemeral"},
		}
		if includeEager {
			tool["eager_input_streaming"] = true
		}
		body := map[string]any{
			"model":      prov.Model,
			"max_tokens": 2048,
			"system": []map[string]any{
				{
					"type":          "text",
					"text":          flowSystemPrompt,
					"cache_control": map[string]any{"type": "ephemeral"},
				}},
			"tools":       []map[string]any{tool},
			"tool_choice": map[string]any{"type": "auto"},
			"messages":    applyAnthropicCacheControl(msgs),
		}
		if includeEffort && effort != "" && effort != "none" {
			body["output_config"] = map[string]any{"effort": effort}
		}
		return streamAnthropic(ctx, client, prov, body, stream, onStep)
	}

	oaiMsgs := make([]map[string]any, 0, len(msgs)+1)
	oaiMsgs = append(oaiMsgs, map[string]any{"role": "system", "content": flowSystemPrompt})
	oaiMsgs = append(oaiMsgs, msgs...)
	body := map[string]any{
		"model":      prov.Model,
		"max_tokens": 2048,
		"tools": []map[string]any{{
			"type": "function",
			"function": map[string]any{
				"name":        "iphone",
				"description": iphoneToolDescription,
				"parameters":  iphoneToolSchema(),
			},
		}},
		"tool_choice": "auto",
		"messages":    oaiMsgs,
	}
	if includeEffort && effort != "" && effort != "none" {
		body["reasoning_effort"] = effort
	}
	return streamOpenAI(ctx, client, prov, body, stream, onStep)
}

// ── Live devicekit + MJPEG + OCR driver adapter ──────────────

type livePhoneDriver struct {
	c          *devicekit.DeviceKitClient
	w, h       int
	pxPerPoint float64
	ocr        *ocrProc
	fr         *frames
	forceTree  bool
	rawMu      sync.Mutex
	lastRaw    []byte
	lastRawAt  time.Time
}

func (d *livePhoneDriver) ScreenSize() (int, int) {
	if d.w > 0 && d.h > 0 {
		return d.w, d.h
	}
	return 393, 852
}

func (d *livePhoneDriver) activeApp() (string, string) {
	if info, err := d.c.GetActiveAppInfo(); err == nil && info != nil {
		name := info.Name
		if name == "" {
			name = info.BundleID
		}
		if name == "" {
			name = "iPhone"
		}
		return name, info.BundleID
	}
	return "iPhone", ""
}

// flowTypeRank orders interactive control types by specificity so co-located
// duplicates (e.g. iOS Cell + Button for one row) keep the more specific one.
func flowTypeRank(t string) int {
	switch t {
	case "Switch":
		return 6
	case "TextField", "SecureTextField", "SearchField", "TextView":
		return 5
	case "Button":
		return 4
	case "Link", "Tab", "MenuItem", "SegmentedControl":
		return 3
	case "Cell", "Icon":
		return 2
	default:
		return 1
	}
}

func flowItemsCoLocated(a, b flowItem) bool {
	if a.El == nil || b.El == nil {
		return false
	}
	ra, rb := a.El.Rect, b.El.Rect
	if ra.Width <= 0 || ra.Height <= 0 || rb.Width <= 0 || rb.Height <= 0 {
		return false
	}
	ax, ay := center(a.El)
	bx, by := center(b.El)
	dx, dy := ax-bx, ay-by
	if dx*dx+dy*dy <= 16*16 {
		return true
	}
	ix1, iy1 := max(ra.X, rb.X), max(ra.Y, rb.Y)
	ix2, iy2 := min(ra.X+ra.Width, rb.X+rb.Width), min(ra.Y+ra.Height, rb.Y+rb.Height)
	if ix2 <= ix1 || iy2 <= iy1 {
		return false
	}
	inter := (ix2 - ix1) * (iy2 - iy1)
	minArea := min(ra.Width*ra.Height, rb.Width*rb.Height)
	return inter*100 >= minArea*60
}

// dedupeFlowItems collapses co-located controls sharing the same normalized
// label (iOS emits both Cell and Button for a row), keeping the more specific
// interactive type and the original reading order of surviving items.
func dedupeFlowItems(items []flowItem) []flowItem {
	out := make([]flowItem, 0, len(items))
	byLabel := make(map[string][]int, len(items))
	for _, it := range items {
		lbl := strings.ToLower(strings.TrimSpace(it.Label))
		dupIdx := -1
		if lbl != "" {
			for _, idx := range byLabel[lbl] {
				if flowItemsCoLocated(out[idx], it) {
					dupIdx = idx
					break
				}
			}
		}
		if dupIdx < 0 {
			idx := len(out)
			out = append(out, it)
			if lbl != "" {
				byLabel[lbl] = append(byLabel[lbl], idx)
			}
			continue
		}
		if flowTypeRank(it.Type) > flowTypeRank(out[dupIdx].Type) {
			out[dupIdx] = it
		}
	}
	return out
}

func (d *livePhoneDriver) buildObs(els []types.ScreenElement, text, mode, appName string) flowObs {
	items, ctx := table(els, d.h)
	out := make([]flowItem, 0, len(items))
	for _, it := range items {
		ref := it.el.Ref
		if ref == "" {
			ref = "@e" + it.idx
		}
		fi := flowItem{
			Ref:      ref,
			Type:     it.el.Type,
			Label:    elLabel(it.el),
			Selected: it.el.Selected != nil && *it.el.Selected,
			Focused:  it.el.Focused != nil && *it.el.Focused,
			El:       it.el,
		}
		if it.kind == "TOGGLE" {
			fi.State = onOff(it.el)
		} else if v := deref(it.el.Value); v != "" {
			fi.Value = v
		}
		out = append(out, fi)
	}
	out = dedupeFlowItems(out)
	byRef := make(map[string]flowItem, len(out))
	sigParts := make([]string, 0, len(out))
	for _, fi := range out {
		byRef[fi.Ref] = fi
		sigParts = append(sigParts, fi.Ref+":"+fi.Type+":"+fi.Label+":"+fi.State+":"+fi.Value)
	}
	return flowObs{
		Items:   out,
		ByRef:   byRef,
		Context: ctx,
		App:     appName,
		Mode:    mode,
		Sig:     appName + "|" + strings.Join(sigParts, "|") + "|" + strings.Join(ctx, "|"),
		Text:    text,
		Els:     els,
	}
}

func (d *livePhoneDriver) cacheRawFrame(img []byte) {
	d.rawMu.Lock()
	d.lastRaw = img
	d.lastRawAt = time.Now()
	d.rawMu.Unlock()
}

// takeCachedRaw returns the frame just OCR'd, once, within 300 ms so Shot
// does not wait for another MJPEG frame after Observe.
func (d *livePhoneDriver) takeCachedRaw() ([]byte, bool) {
	d.rawMu.Lock()
	defer d.rawMu.Unlock()
	if len(d.lastRaw) > 0 && time.Since(d.lastRawAt) < 300*time.Millisecond {
		raw := d.lastRaw
		d.lastRaw = nil
		d.lastRawAt = time.Time{}
		return raw, true
	}
	return nil, false
}

func (d *livePhoneDriver) Observe(beforeText string, useTree bool) (flowObs, error) {
	tree := d.forceTree || useTree || d.ocr == nil || d.fr == nil
	readOnce := func() ([]types.ScreenElement, string, error) {
		return readScreenFrame(d.c, d.ocr, d.fr, d.pxPerPoint, tree, d.cacheRawFrame)
	}
	appCh := make(chan string, 1)
	go func() {
		name, _ := d.activeApp()
		appCh <- name
	}()
	els, text, err := settled(readOnce, beforeText, !tree)
	if err != nil {
		return flowObs{}, err
	}
	appName := <-appCh
	mode := "ocr"
	if tree {
		mode = "tree"
	}
	return d.buildObs(els, text, mode, appName), nil
}

func (d *livePhoneDriver) Shot(crop *[4]float64) (flowShot, error) {
	// Full-screen vision reuses the already-streaming 30fps MJPEG frame (~34ms, zero RPC);
	// close-up zoom uses full-resolution TakeScreenshot() for crisp small-text crops.
	var raw []byte
	var err error
	if crop == nil {
		if cached, ok := d.takeCachedRaw(); ok {
			raw = cached
		} else if d.fr != nil {
			raw, err = d.fr.next()
		}
	}
	if len(raw) == 0 || err != nil {
		raw, err = d.c.TakeScreenshot()
		if err != nil {
			return flowShot{}, err
		}
	}
	return makeFlowShot(raw, d.w, d.h, crop)
}

func (d *livePhoneDriver) Thumb() (flowImage, error) {
	var raw []byte
	var err error
	if d.fr != nil {
		raw, err = d.fr.next()
	}
	if len(raw) == 0 || err != nil {
		raw, err = d.c.TakeScreenshot()
		if err != nil {
			return flowImage{}, err
		}
	}
	return decodeFlowThumb(raw, 240)
}

func (d *livePhoneDriver) resolveLabelPoll(label string, needTree bool) ([]types.ScreenElement, *types.ScreenElement, error) {
	var (
		els      []types.ScreenElement
		el       *types.ScreenElement
		readErr  error
		lastErr  error
		prevText string
	)
	tree := needTree || d.forceTree || d.ocr == nil || d.fr == nil
	stableSince := time.Now()
	until(2500*time.Millisecond, 100*time.Millisecond, func() bool {
		var text string
		els, text, readErr = readScreen(d.c, d.ocr, d.fr, d.pxPerPoint, tree)
		if readErr != nil {
			lastErr = readErr
			return true
		}
		el, lastErr = resolveLabel(els, label)
		if lastErr == nil {
			return true
		}
		if prevText == "" || similar(text, prevText) < 0.95 {
			prevText = text
			stableSince = time.Now()
			return false
		}
		// Screen stopped changing and label still isn't present — stop polling early.
		return time.Since(stableSince) >= 800*time.Millisecond
	})
	if lastErr != nil && readErr == nil && !tree {
		// One AX-tree fallback for icons or accessibility-only labels invisible to OCR.
		if treeEls, err := dump(d.c); err == nil {
			if found, err := resolveLabel(treeEls, label); err == nil {
				return treeEls, found, nil
			}
		}
	}
	return els, el, lastErr
}

func (d *livePhoneDriver) Act(st flowStep, res flowResolved) (string, error) {
	switch st.Action {
	case "tap":
		var x, y int
		desc := ""
		if res.Target != nil && res.Target.El != nil {
			x, y = center(res.Target.El)
			desc = fmt.Sprintf("%s %q", res.Target.Type, res.Target.Label)
		} else if st.Label != "" {
			_, el, err := d.resolveLabelPoll(st.Label, false)
			if err != nil {
				return "", err
			}
			x, y = center(el)
			desc = fmt.Sprintf("%s %q", el.Type, elLabel(el))
		} else if res.Pt != nil {
			x, y = res.Screen[0], res.Screen[1]
			desc = fmt.Sprintf("(%d,%d)", x, y)
		} else {
			return "", fmt.Errorf("tap missing target")
		}
		switch st.Style {
		case "double":
			for i := 0; i < 2; i++ {
				if err := d.c.Gesture(taps(x, y)); err != nil {
					return "", err
				}
			}
			return "double-tapped " + desc, nil
		case "long":
			ms := st.MS
			if ms <= 0 {
				ms = 1000
			}
			if err := d.c.LongPress(x, y, ms); err != nil {
				return "", err
			}
			return "long-pressed " + desc, nil
		default:
			if err := d.c.Tap(x, y); err != nil {
				return "", err
			}
			return "tapped " + desc, nil
		}

	case "toggle":
		var el *types.ScreenElement
		if res.Target != nil && res.Target.El != nil {
			el = res.Target.El
		} else if st.Label != "" {
			var err error
			_, el, err = d.resolveLabelPoll(st.Label, false)
			if err != nil {
				return "", err
			}
		} else {
			return "", fmt.Errorf("toggle missing target")
		}
		tx, ty := togglePoint(el)
		if err := d.c.Tap(tx, ty); err != nil {
			return "", err
		}
		return fmt.Sprintf("toggled %q (was %s)", elLabel(el), onOff(el)), nil

	case "type":
		display := fmt.Sprintf("%q", st.resolvedText)
		if st.ValueName != "" {
			display = "value=" + st.ValueName
		}
		if res.Target != nil && res.Target.El != nil {
			if err := typeInto(d.c, res.Obs.Els, res.Target.El, st.resolvedText); err != nil {
				return "", err
			}
			return fmt.Sprintf("typed %s into %q", display, res.Target.Label), nil
		}
		if st.Label != "" {
			els, el, err := d.resolveLabelPoll(st.Label, true)
			if err != nil {
				return "", err
			}
			if err := typeInto(d.c, els, el, st.resolvedText); err != nil {
				return "", err
			}
			return fmt.Sprintf("typed %s into %q", display, elLabel(el)), nil
		}
		if res.Pt != nil {
			if err := d.c.Tap(res.Screen[0], res.Screen[1]); err != nil {
				return "", err
			}
		}
		if err := d.c.SendKeys(st.resolvedText); err != nil {
			return "", err
		}
		return fmt.Sprintf("typed %s", display), nil

	case "fill":
		var pairs [][2]string
		secrets := map[string]bool{}
		for _, f := range st.Fields {
			lbl := f.Label
			if lbl == "" && f.Ref != "" {
				if it, ok := res.Obs.ByRef[f.Ref]; ok {
					lbl = it.Label
				}
			}
			pairs = append(pairs, [2]string{lbl, f.resolvedText})
			if f.ValueName != "" {
				secrets[lbl] = true
			}
		}
		if done, err := fillOnDevice(d.c, pairs, secrets, st.Submit); done || err != nil {
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("filled %d field(s) on-device", len(pairs)), nil
		}
		els, err := dump(d.c)
		if err != nil {
			return "", err
		}
		for _, p := range pairs {
			fEl, err := field(els, p[0])
			if err != nil {
				return "", err
			}
			if err := typeInto(d.c, els, fEl, p[1]); err != nil {
				return "", err
			}
		}
		if st.Submit != "" {
			dismissKeyboard(d.c)
			els, err = dump(d.c)
			if err != nil {
				return "", err
			}
			btn, err := resolveLabel(els, st.Submit)
			if err != nil {
				return "", err
			}
			x, y := center(btn)
			if err := d.c.Tap(x, y); err != nil {
				return "", err
			}
		}
		return fmt.Sprintf("filled %d field(s)", len(pairs)), nil

	case "swipe":
		ms := st.MS
		if ms <= 0 {
			ms = 700
		}
		if st.Direction != "" {
			x1, y1, x2, y2, err := swipeDirCoords(st.Direction, d.w, d.h)
			if err != nil {
				return "", err
			}
			if err := d.c.Swipe(x1, y1, x2, y2, ms); err != nil {
				return "", err
			}
			return "swiped " + st.Direction, nil
		}
		if err := d.c.Swipe(res.Screen[0], res.Screen[1], res.ToScr[0], res.ToScr[1], ms); err != nil {
			return "", err
		}
		return fmt.Sprintf("swiped (%d,%d)->(%d,%d)", res.Screen[0], res.Screen[1], res.ToScr[0], res.ToScr[1]), nil

	case "drag":
		ms := st.MS
		if ms <= 0 {
			ms = 600
		}
		if err := d.c.Gesture(drag(res.Screen[0], res.Screen[1], res.ToScr[0], res.ToScr[1], ms)); err != nil {
			return "", err
		}
		return fmt.Sprintf("dragged (%d,%d)->(%d,%d)", res.Screen[0], res.Screen[1], res.ToScr[0], res.ToScr[1]), nil

	case "key":
		ks, err := combos(strings.Fields(st.Combo))
		if err != nil {
			return "", err
		}
		if err := d.c.PressKeys(ks); err != nil {
			return "", err
		}
		return "key " + st.Combo, nil

	case "button":
		if err := d.c.PressButton(st.Button); err != nil {
			return "", err
		}
		return "button " + st.Button, nil

	case "url":
		if err := openURL(d.c, st.URL); err != nil {
			return "", err
		}
		return "url " + st.URL, nil
	}
	return "", fmt.Errorf("unsupported action %q", st.Action)
}

func (d *livePhoneDriver) Watch(ctx context.Context, onChange func(flowWatchEvent)) func() {
	if d.fr == nil {
		return func() {}
	}
	wCtx, cancel := context.WithCancel(ctx)
	go func() {
		_, startBundle := d.activeApp()
		raw0, err := d.fr.next()
		if err != nil {
			return
		}
		base, err := decodeFlowThumb(raw0, 160)
		if err != nil {
			return
		}
		ticker := time.NewTicker(120 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-wCtx.Done():
				return
			case <-ticker.C:
				raw, err := d.fr.next()
				if err != nil {
					return
				}
				cur, err := decodeFlowThumb(raw, 160)
				if err != nil {
					continue
				}
				if frameChanged(base, cur) {
					// Distinguish an iOS system permission/alert modal (SpringBoard taking foreground)
					// from ordinary in-app frame changes without polling RPCs on idle ticks.
					if name, bundle := d.activeApp(); bundle == "com.apple.springboard" && startBundle != "com.apple.springboard" {
						onChange(flowWatchEvent{Kind: "modal", Note: name + " system alert"})
						return
					}
					onChange(flowWatchEvent{Kind: "frame", Note: "MJPEG frame changed"})
					return
				}
			}
		}
	}()
	return cancel
}
