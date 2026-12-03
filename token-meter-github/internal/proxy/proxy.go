package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"token-meter/internal/config"
	"token-meter/internal/meter"
	"token-meter/internal/store"
)

const maxBody = 20 << 20

// Proxy 把 OpenAI 兼容请求转到供应商，并记下 token 和费用。
type Proxy struct {
	store   *store.Store
	cfg     config.Config
	client  *http.Client
	timeout time.Duration
}

// New 创建转发器。
func New(st *store.Store, cfg config.Config) *Proxy {
	timeout := time.Duration(cfg.ProxyTimeoutSeconds) * time.Second
	return &Proxy{
		store:   st,
		cfg:     cfg,
		timeout: timeout,
		client: &http.Client{
			Transport: &http.Transport{
				Proxy: http.ProxyFromEnvironment,
				DialContext: (&net.Dialer{
					Timeout: 10 * time.Second,
				}).DialContext,
				ResponseHeaderTimeout: 60 * time.Second,
				IdleConnTimeout:       90 * time.Second,
				ExpectContinueTimeout: 1 * time.Second,
			},
		},
	}
}

// Routes 注册转发接口。
func (p *Proxy) Routes(mux *http.ServeMux) {
	base := p.cfg.BasePath
	mux.HandleFunc("POST "+base+"/v1/chat/completions", p.forward)
	mux.HandleFunc("POST "+base+"/v1/embeddings", p.forward)
	mux.HandleFunc("GET "+base+"/healthz", p.health)
}

func (p *Proxy) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": "1.0.0"})
}

func (p *Proxy) forward(w http.ResponseWriter, r *http.Request) {
	rawKey := bearer(r.Header.Get("Authorization"))
	if rawKey == "" {
		writeOpenAIError(w, http.StatusUnauthorized, "缺少密钥，请在 Authorization 里带上后台发放的密钥")
		return
	}
	key, provider, err := p.store.Authenticate(rawKey)
	if errors.Is(err, store.ErrUnauthorized) {
		writeOpenAIError(w, http.StatusUnauthorized, "密钥无效或已停用")
		return
	}
	if err != nil {
		log.Printf("鉴权失败: %v", err)
		writeOpenAIError(w, http.StatusInternalServerError, "鉴权时数据库出错")
		return
	}

	now := time.Now()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	if key.MonthlyBudget > 0 {
		spent, err := p.store.MonthSpend(key.ID, monthStart)
		if err != nil {
			log.Printf("查询预算失败: %v", err)
			writeOpenAIError(w, http.StatusInternalServerError, "查询预算时出错")
			return
		}
		if spent >= key.MonthlyBudget {
			_ = p.store.InsertUsage(store.Event{
				RequestID:    newID(),
				OccurredAt:   now,
				APIKeyID:     key.ID,
				KeyName:      key.Name,
				Feature:      featureOf(r, key.Feature),
				EndUser:      cleanLabel(r.Header.Get("X-Token-Meter-User"), 32),
				Provider:     provider.Name,
				Model:        "",
				Status:       3,
				ErrorMessage: "已达到月预算",
			})
			writeOpenAIError(w, http.StatusPaymentRequired, "这把密钥已达到月预算")
			return
		}
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "读取请求失败")
		return
	}
	if len(body) > maxBody {
		writeOpenAIError(w, http.StatusRequestEntityTooLarge, "请求体超过 20MB")
		return
	}
	model, outbound, _ := prepareBody(body)

	ctx, cancel := context.WithTimeout(r.Context(), p.timeout)
	defer cancel()
	upstream, err := http.NewRequestWithContext(ctx, http.MethodPost, joinURL(provider.BaseURL, r.URL.Path, p.cfg.BasePath), bytes.NewReader(outbound))
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "上游地址无效")
		return
	}
	copyHeaders(upstream.Header, r.Header)
	upstream.Header.Set("Authorization", "Bearer "+provider.APIKey)
	upstream.Header.Set("Content-Type", "application/json")

	feature := featureOf(r, key.Feature)
	endUser := cleanLabel(r.Header.Get("X-Token-Meter-User"), 32)
	started := time.Now()
	resp, err := p.client.Do(upstream)
	if err != nil {
		p.record(key, provider.Name, model, feature, endUser, started, usage{}, 2, errText(err))
		writeOpenAIError(w, http.StatusBadGateway, "连接上游失败")
		return
	}
	defer resp.Body.Close()

	var used usage
	if isStream(resp) {
		used, err = writeStream(w, resp)
		if err != nil {
			log.Printf("转发流式响应中断: %v", err)
		}
	} else {
		used, err = writeBuffered(w, resp)
		if err != nil {
			p.record(key, provider.Name, model, feature, endUser, started, usage{}, 2, "读取上游响应失败")
			return
		}
	}
	status := 1
	msg := ""
	if resp.StatusCode >= 400 {
		status = 2
		msg = "上游返回 " + resp.Status
	}
	if used.Model != "" {
		model = used.Model
	}
	p.record(key, provider.Name, model, feature, endUser, started, used, status, msg)
}

func (p *Proxy) record(key store.APIKey, provider, model, feature, endUser string, started time.Time, used usage, status int, msg string) {
	price, err := p.store.LookupPrice(key.ProviderID, model)
	if err != nil {
		log.Printf("读取单价失败: %v", err)
	}
	cost := meter.CostMicro(price, used.Prompt, used.Cached, used.Completion)
	latency := int(time.Since(started).Milliseconds())
	if latency < 0 {
		latency = 0
	}
	if rs := []rune(msg); len(rs) > 180 {
		msg = string(rs[:180])
	}
	ev := store.Event{
		RequestID:    newID(),
		OccurredAt:   time.Now(),
		APIKeyID:     key.ID,
		KeyName:      key.Name,
		Feature:      feature,
		EndUser:      endUser,
		Provider:     provider,
		Model:        cleanLabel(model, 48),
		Prompt:       used.Prompt,
		Completion:   used.Completion,
		Cached:       used.Cached,
		Reasoning:    used.Reasoning,
		Status:       status,
		LatencyMS:    latency,
		CostMicro:    cost,
		ErrorMessage: msg,
	}
	if err := p.store.InsertUsage(ev); err != nil {
		log.Printf("写入用量失败: %v", err)
		return
	}
	log.Printf("call key=%s provider=%s model=%s status=%d prompt=%d completion=%d cost_micro=%d", key.Name, provider, model, status, used.Prompt, used.Completion, cost)
}

type usage struct {
	Prompt     int
	Completion int
	Cached     int
	Reasoning  int
	Model      string
}

func prepareBody(body []byte) (model string, outbound []byte, stream bool) {
	outbound = body
	if len(bytes.TrimSpace(body)) == 0 {
		return "", body, false
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", body, false
	}
	if raw, ok := payload["model"]; ok {
		_ = json.Unmarshal(raw, &model)
	}
	if raw, ok := payload["stream"]; ok {
		_ = json.Unmarshal(raw, &stream)
	}
	if !stream {
		return model, body, false
	}
	opts := map[string]json.RawMessage{}
	if raw, ok := payload["stream_options"]; ok {
		_ = json.Unmarshal(raw, &opts)
	}
	var include bool
	if raw, ok := opts["include_usage"]; ok {
		_ = json.Unmarshal(raw, &include)
	}
	if include {
		return model, body, true
	}
	opts["include_usage"] = json.RawMessage("true")
	encodedOpts, err := json.Marshal(opts)
	if err != nil {
		return model, body, true
	}
	payload["stream_options"] = encodedOpts
	encoded, err := json.Marshal(payload)
	if err != nil {
		return model, body, true
	}
	return model, encoded, true
}

func joinURL(baseURL, requestPath, basePath string) string {
	path := requestPath
	if basePath != "" && strings.HasPrefix(path, basePath) {
		path = strings.TrimPrefix(path, basePath)
	}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	base = strings.TrimSuffix(base, "/v1")
	return base + path
}

func copyHeaders(dst, src http.Header) {
	skip := map[string]bool{
		"Authorization": true, "Content-Length": true, "Accept-Encoding": true,
		"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true,
		"Proxy-Authorization": true, "Te": true, "Trailer": true,
		"Transfer-Encoding": true, "Upgrade": true, "Host": true,
	}
	for k, vs := range src {
		if skip[http.CanonicalHeaderKey(k)] || strings.HasPrefix(http.CanonicalHeaderKey(k), "X-Token-Meter-") {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

func writeBuffered(w http.ResponseWriter, resp *http.Response) (usage, error) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return usage{}, err
	}
	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
	return parseUsage(body), nil
}

func writeStream(w http.ResponseWriter, resp *http.Response) (usage, error) {
	flusher, _ := w.(http.Flusher)
	resp.Header.Del("Content-Length")
	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	reader := bufio.NewReaderSize(resp.Body, 64*1024)
	var last usage
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			_, _ = w.Write(line)
			if flusher != nil {
				flusher.Flush()
			}
			if used, ok := parseSSELine(line); ok {
				last = used
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return last, nil
			}
			return last, err
		}
	}
}

func parseSSELine(line []byte) (usage, bool) {
	text := strings.TrimSpace(string(line))
	if !strings.HasPrefix(text, "data:") {
		return usage{}, false
	}
	data := strings.TrimSpace(strings.TrimPrefix(text, "data:"))
	if data == "" || data == "[DONE]" {
		return usage{}, false
	}
	used := parseUsage([]byte(data))
	if used.Prompt == 0 && used.Completion == 0 && used.Model == "" {
		return usage{}, false
	}
	return used, true
}

func parseUsage(body []byte) usage {
	var payload struct {
		Model string `json:"model"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
			PromptDetails    struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
			CompletionDetails struct {
				ReasoningTokens int `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return usage{}
	}
	u := usage{
		Prompt:     payload.Usage.PromptTokens,
		Completion: payload.Usage.CompletionTokens,
		Cached:     payload.Usage.PromptDetails.CachedTokens,
		Reasoning:  payload.Usage.CompletionDetails.ReasoningTokens,
		Model:      payload.Model,
	}
	if u.Prompt == 0 && u.Completion == 0 && payload.Usage.TotalTokens > 0 {
		u.Prompt = payload.Usage.TotalTokens
	}
	return u
}

func isStream(resp *http.Response) bool {
	return strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
}

func copyResponseHeaders(dst, src http.Header) {
	skip := map[string]bool{
		"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true,
		"Proxy-Authorization": true, "Te": true, "Trailer": true,
		"Transfer-Encoding": true, "Upgrade": true,
	}
	for k, vs := range src {
		if skip[http.CanonicalHeaderKey(k)] {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

func bearer(header string) string {
	parts := strings.SplitN(header, " ", 2)
	if len(parts) == 2 && strings.EqualFold(parts[0], "bearer") {
		return strings.TrimSpace(parts[1])
	}
	return strings.TrimSpace(header)
}

func featureOf(r *http.Request, fallback string) string {
	value := r.Header.Get("X-Token-Meter-Feature")
	if value == "" {
		value = r.Header.Get("X-Feature")
	}
	if value == "" {
		value = fallback
	}
	return cleanLabel(value, 32)
}

func cleanLabel(s string, max int) string {
	s = strings.TrimSpace(s)
	s = strings.Map(func(r rune) rune {
		if r < 32 {
			return -1
		}
		return r
	}, s)
	rs := []rune(s)
	if len(rs) > max {
		s = string(rs[:max])
	}
	return s
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func errText(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "上游超时"
	}
	return "连接上游失败"
}

func writeOpenAIError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{"message": message, "type": "token_meter_error"},
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
