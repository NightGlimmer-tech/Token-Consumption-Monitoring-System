package web

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"html/template"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"token-meter/internal/config"
	"token-meter/internal/money"
	"token-meter/internal/store"
)

//go:embed assets/*
var assets embed.FS

// Server 是后台页面。
type Server struct {
	store    *store.Store
	cfg      config.Config
	tpl      *template.Template
	mu       sync.Mutex
	sessions map[string]*session
	attempts map[string][]time.Time
}

type session struct {
	csrf    string
	flash   string
	bad     bool
	newKey  string
	expires time.Time
}

type view struct {
	Symbol    string
	Page      string
	Title     string
	CSRF      string
	Flash     string
	FlashBad  bool
	NewKey    string
	TodayCost string
	TodayTok  string
	MonthCost string
	MonthCall string
	Days      []bar
	Models    []bar
	Features  []bar
	Events    []eventRow
	Providers []providerRow
	Keys      []keyRow
	Prices    []priceRow
	HasData   bool
}

type bar struct {
	Label string
	Width int
	Text  string
	Sub   string
}

type eventRow struct {
	Time       string
	Key        string
	Feature    string
	User       string
	Provider   string
	Model      string
	Prompt     string
	Completion string
	Cached     string
	Reasoning  string
	Cost       string
	Status     string
	Kind       string
	Latency    string
	Error      string
}

type providerRow struct {
	ID      int64
	Name    string
	BaseURL string
	Last4   string
	Enabled bool
}

type keyRow struct {
	ID       int64
	Name     string
	Prefix   string
	Provider string
	Feature  string
	Budget   string
	Spend    string
	Enabled  bool
	Limited  bool
}

type priceRow struct {
	Provider string
	Model    string
	Input    string
	Output   string
	Cache    string
}

// New 解析页面模板。
func New(st *store.Store, cfg config.Config) *Server {
	tpl := template.Must(template.New("page.html").Funcs(template.FuncMap{
		"path": func(p string) string {
			return cfg.BasePath + p
		},
	}).ParseFS(assets, "assets/page.html"))
	return &Server{
		store:    st,
		cfg:      cfg,
		tpl:      tpl,
		sessions: map[string]*session{},
		attempts: map[string][]time.Time{},
	}
}

// Routes 注册后台页面。
func (s *Server) Routes(mux *http.ServeMux) {
	base := s.cfg.BasePath
	sub, err := fs.Sub(assets, "assets")
	if err != nil {
		panic(err)
	}
	mux.Handle("GET "+base+"/static/", http.StripPrefix(base+"/static/", http.FileServer(http.FS(sub))))
	mux.HandleFunc("GET "+base+"/login", s.login)
	mux.HandleFunc("POST "+base+"/login", s.loginPost)
	mux.HandleFunc("POST "+base+"/logout", s.logout)
	mux.HandleFunc("GET "+base+"/", s.overview)
	mux.HandleFunc("GET "+base+"/calls", s.calls)
	mux.HandleFunc("GET "+base+"/providers", s.providers)
	mux.HandleFunc("POST "+base+"/providers", s.saveProvider)
	mux.HandleFunc("POST "+base+"/providers/toggle", s.toggleProvider)
	mux.HandleFunc("GET "+base+"/keys", s.keys)
	mux.HandleFunc("POST "+base+"/keys", s.createKey)
	mux.HandleFunc("POST "+base+"/keys/toggle", s.toggleKey)
	mux.HandleFunc("GET "+base+"/prices", s.prices)
	mux.HandleFunc("POST "+base+"/prices", s.savePrice)
	if base != "" {
		mux.HandleFunc("GET "+base, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, base+"/", http.StatusFound)
		})
	}
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.current(r); ok {
		http.Redirect(w, r, s.cfg.BasePath+"/", http.StatusFound)
		return
	}
	sess := s.ensure(w, r)
	text, bad := s.takeNotice(sess)
	s.render(w, view{Page: "login", Title: "登录", CSRF: sess.csrf, Flash: text, FlashBad: bad})
}

func (s *Server) loginPost(w http.ResponseWriter, r *http.Request) {
	sess := s.ensure(w, r)
	if !s.checkCSRF(r, sess) {
		http.Error(w, "页面已过期，请刷新后重试", http.StatusBadRequest)
		return
	}
	if s.blocked(r.RemoteAddr) {
		s.flash(sess, "尝试次数过多，请稍后再试", true)
		http.Redirect(w, r, s.cfg.BasePath+"/login", http.StatusFound)
		return
	}
	_ = r.ParseForm()
	if !passwordOK(r.FormValue("password"), s.cfg.AdminPassword) {
		s.noteFailure(r.RemoteAddr)
		s.flash(sess, "口令不正确", true)
		http.Redirect(w, r, s.cfg.BasePath+"/login", http.StatusFound)
		return
	}
	s.clearFailures(r.RemoteAddr)
	http.Redirect(w, r, s.cfg.BasePath+"/", http.StatusFound)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if sess, ok := s.current(r); ok {
		_ = r.ParseForm()
		if !s.checkCSRF(r, sess) {
			http.Error(w, "页面已过期，请刷新后重试", http.StatusBadRequest)
			return
		}
		if c, err := r.Cookie("tm_session"); err == nil {
			s.mu.Lock()
			delete(s.sessions, c.Value)
			s.mu.Unlock()
		}
	}
	http.SetCookie(w, &http.Cookie{Name: "tm_session", Value: "", Path: s.cookiePath(), MaxAge: -1, HttpOnly: true})
	http.Redirect(w, r, s.cfg.BasePath+"/login", http.StatusFound)
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.must(w, r)
	if !ok {
		return
	}
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	v := view{Page: "overview", Title: "用量概览"}
	tc, tt, _, err1 := s.store.SumSince(today)
	mc, _, calls, err2 := s.store.SumSince(month)
	days, err3 := s.store.DailyCosts(today.AddDate(0, 0, -13))
	models, err4 := s.store.GroupCosts("model", month, 8)
	features, err5 := s.store.GroupCosts("feature", month, 8)
	events, err6 := s.store.RecentEvents(8)
	if err := firstErr(err1, err2, err3, err4, err5, err6); err != nil {
		log.Printf("概览查询失败: %v", err)
		s.flash(sess, "读取用量失败", true)
	}
	sym := s.cfg.Symbol()
	v.TodayCost = sym + money.Format(tc)
	v.TodayTok = formatInt(tt)
	v.MonthCost = sym + money.Format(mc)
	v.MonthCall = formatInt(calls)
	v.Days = dayBars(days, sym, now)
	v.Models = namedBars(models, sym)
	v.Features = namedBars(features, sym)
	v.Events = s.eventRows(events)
	v.HasData = calls > 0 || tc > 0
	s.finish(sess, &v)
	s.render(w, v)
}

func (s *Server) calls(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.must(w, r)
	if !ok {
		return
	}
	events, err := s.store.RecentEvents(100)
	if err != nil {
		log.Printf("明细查询失败: %v", err)
		s.flash(sess, "读取明细失败", true)
	}
	v := view{Page: "calls", Title: "调用明细", Events: s.eventRows(events)}
	s.finish(sess, &v)
	s.render(w, v)
}

func (s *Server) providers(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.must(w, r)
	if !ok {
		return
	}
	list, err := s.store.ListProviders()
	if err != nil {
		log.Printf("供应商查询失败: %v", err)
		s.flash(sess, "读取供应商失败", true)
	}
	v := view{Page: "providers", Title: "供应商", Providers: providerRows(list)}
	s.finish(sess, &v)
	s.render(w, v)
}

func (s *Server) saveProvider(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.must(w, r)
	if !ok || !s.postOK(w, r, sess) {
		return
	}
	name, err := clean(r.FormValue("name"), 32)
	if err != nil {
		s.flash(sess, "请填写供应商名称", true)
		http.Redirect(w, r, s.cfg.BasePath+"/providers", http.StatusFound)
		return
	}
	base := strings.TrimSpace(r.FormValue("base_url"))
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		s.flash(sess, "根地址要以 http:// 或 https:// 开头", true)
		http.Redirect(w, r, s.cfg.BasePath+"/providers", http.StatusFound)
		return
	}
	apiKey := strings.TrimSpace(r.FormValue("api_key"))
	if len(apiKey) > 512 {
		s.flash(sess, "供应商密钥过长", true)
		http.Redirect(w, r, s.cfg.BasePath+"/providers", http.StatusFound)
		return
	}
	if err := s.store.SaveProvider(name, base, apiKey); err != nil {
		log.Printf("保存供应商失败: %v", err)
		s.flash(sess, "保存供应商失败", true)
	} else {
		s.flash(sess, "供应商已保存", false)
	}
	http.Redirect(w, r, s.cfg.BasePath+"/providers", http.StatusFound)
}

func (s *Server) toggleProvider(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.must(w, r)
	if !ok || !s.postOK(w, r, sess) {
		return
	}
	id, _ := strconv.ParseInt(r.FormValue("id"), 10, 64)
	if err := s.store.ToggleProvider(id); err != nil {
		log.Printf("切换供应商失败: %v", err)
		s.flash(sess, "操作失败", true)
	}
	http.Redirect(w, r, s.cfg.BasePath+"/providers", http.StatusFound)
}

func (s *Server) keys(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.must(w, r)
	if !ok {
		return
	}
	now := time.Now()
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	providers, err1 := s.store.ListProviders()
	keys, err2 := s.store.ListKeys(month)
	if err := firstErr(err1, err2); err != nil {
		log.Printf("密钥查询失败: %v", err)
		s.flash(sess, "读取密钥失败", true)
	}
	sym := s.cfg.Symbol()
	v := view{Page: "keys", Title: "调用密钥", Providers: providerRows(providers), Keys: keyRows(keys, sym)}
	s.finish(sess, &v)
	s.render(w, v)
}

func (s *Server) createKey(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.must(w, r)
	if !ok || !s.postOK(w, r, sess) {
		return
	}
	name, err := clean(r.FormValue("name"), 32)
	if err != nil {
		s.flash(sess, "请填写密钥名称", true)
		http.Redirect(w, r, s.cfg.BasePath+"/keys", http.StatusFound)
		return
	}
	providerID, _ := strconv.ParseInt(r.FormValue("provider_id"), 10, 64)
	feature := ""
	if strings.TrimSpace(r.FormValue("feature")) != "" {
		feature, err = clean(r.FormValue("feature"), 32)
		if err != nil {
			s.flash(sess, "功能标识最长 32 个字符", true)
			http.Redirect(w, r, s.cfg.BasePath+"/keys", http.StatusFound)
			return
		}
	}
	budget, err := money.Parse(r.FormValue("budget"))
	if err != nil || providerID <= 0 {
		s.flash(sess, "请选择供应商，月预算填 0 表示不限制", true)
		http.Redirect(w, r, s.cfg.BasePath+"/keys", http.StatusFound)
		return
	}
	raw, err := newToken()
	if err != nil {
		s.flash(sess, "生成密钥失败", true)
		http.Redirect(w, r, s.cfg.BasePath+"/keys", http.StatusFound)
		return
	}
	if err := s.store.CreateKey(name, providerID, feature, budget, raw); err != nil {
		log.Printf("创建密钥失败: %v", err)
		s.flash(sess, "创建密钥失败，请确认供应商还在", true)
	} else {
		s.mu.Lock()
		sess.newKey = raw
		s.mu.Unlock()
		s.flash(sess, "密钥已创建。明文只显示这一次，请立刻复制。", false)
	}
	http.Redirect(w, r, s.cfg.BasePath+"/keys", http.StatusFound)
}

func (s *Server) toggleKey(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.must(w, r)
	if !ok || !s.postOK(w, r, sess) {
		return
	}
	id, _ := strconv.ParseInt(r.FormValue("id"), 10, 64)
	if err := s.store.ToggleKey(id); err != nil {
		log.Printf("切换密钥失败: %v", err)
		s.flash(sess, "操作失败", true)
	}
	http.Redirect(w, r, s.cfg.BasePath+"/keys", http.StatusFound)
}

func (s *Server) prices(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.must(w, r)
	if !ok {
		return
	}
	providers, err1 := s.store.ListProviders()
	prices, err2 := s.store.ListPrices()
	if err := firstErr(err1, err2); err != nil {
		log.Printf("价目查询失败: %v", err)
		s.flash(sess, "读取价目失败", true)
	}
	sym := s.cfg.Symbol()
	v := view{Page: "prices", Title: "单价", Providers: providerRows(providers), Prices: priceRows(prices, sym)}
	s.finish(sess, &v)
	s.render(w, v)
}

func (s *Server) savePrice(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.must(w, r)
	if !ok || !s.postOK(w, r, sess) {
		return
	}
	providerID, _ := strconv.ParseInt(r.FormValue("provider_id"), 10, 64)
	model, err := clean(r.FormValue("model"), 48)
	if err != nil || providerID <= 0 {
		s.flash(sess, "请选择供应商并填写模型名，默认单价填 *", true)
		http.Redirect(w, r, s.cfg.BasePath+"/prices", http.StatusFound)
		return
	}
	input, err1 := money.Parse(r.FormValue("input"))
	output, err2 := money.Parse(r.FormValue("output"))
	cache, err3 := money.Parse(r.FormValue("cache"))
	if err := firstErr(err1, err2, err3); err != nil {
		s.flash(sess, "单价格式不正确", true)
		http.Redirect(w, r, s.cfg.BasePath+"/prices", http.StatusFound)
		return
	}
	if err := s.store.SavePrice(providerID, model, input, output, cache); err != nil {
		log.Printf("保存单价失败: %v", err)
		s.flash(sess, "保存单价失败", true)
	} else {
		s.flash(sess, "单价已保存", false)
	}
	http.Redirect(w, r, s.cfg.BasePath+"/prices", http.StatusFound)
}

func (s *Server) must(w http.ResponseWriter, r *http.Request) (*session, bool) {
	sess, ok := s.current(r)
	if !ok {
		http.Redirect(w, r, s.cfg.BasePath+"/login", http.StatusFound)
		return nil, false
	}
	return sess, true
}

func (s *Server) postOK(w http.ResponseWriter, r *http.Request, sess *session) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "表单无法读取", http.StatusBadRequest)
		return false
	}
	if !s.checkCSRF(r, sess) {
		http.Error(w, "页面已过期，请刷新后重试", http.StatusBadRequest)
		return false
	}
	return true
}

func (s *Server) current(r *http.Request) (*session, bool) {
	c, err := r.Cookie("tm_session")
	if err != nil || c.Value == "" {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[c.Value]
	if sess == nil || time.Now().After(sess.expires) {
		return nil, false
	}
	return sess, true
}

func (s *Server) ensure(w http.ResponseWriter, r *http.Request) *session {
	if sess, ok := s.current(r); ok {
		return sess
	}
	id := randomHex(32)
	sess := &session{csrf: randomHex(16), expires: time.Now().Add(7 * 24 * time.Hour)}
	s.mu.Lock()
	s.sessions[id] = sess
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name:     "tm_session",
		Value:    id,
		Path:     s.cookiePath(),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   7 * 24 * 3600,
	})
	return sess
}

func (s *Server) cookiePath() string {
	if s.cfg.BasePath == "" {
		return "/"
	}
	return s.cfg.BasePath
}

func (s *Server) checkCSRF(r *http.Request, sess *session) bool {
	return subtle.ConstantTimeCompare([]byte(r.FormValue("csrf")), []byte(sess.csrf)) == 1
}

func (s *Server) flash(sess *session, text string, bad bool) {
	s.mu.Lock()
	sess.flash = text
	sess.bad = bad
	s.mu.Unlock()
}

func (s *Server) takeNotice(sess *session) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	text, bad := sess.flash, sess.bad
	sess.flash = ""
	return text, bad
}

func (s *Server) finish(sess *session, v *view) {
	s.mu.Lock()
	v.Flash = sess.flash
	v.FlashBad = sess.bad
	v.NewKey = sess.newKey
	v.CSRF = sess.csrf
	sess.flash = ""
	sess.newKey = ""
	s.mu.Unlock()
	v.Symbol = s.cfg.Symbol()
}

func (s *Server) render(w http.ResponseWriter, v view) {
	if v.Symbol == "" {
		v.Symbol = s.cfg.Symbol()
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Robots-Tag", "noindex")
	if err := s.tpl.ExecuteTemplate(w, "page.html", v); err != nil {
		log.Printf("渲染页面失败: %v", err)
	}
}

func (s *Server) eventRows(events []store.Event) []eventRow {
	sym := s.cfg.Symbol()
	rows := make([]eventRow, 0, len(events))
	for _, ev := range events {
		row := eventRow{
			Time:       ev.OccurredAt.In(time.Local).Format("01-02 15:04:05"),
			Key:        dash(ev.KeyName),
			Feature:    dash(ev.Feature),
			User:       dash(ev.EndUser),
			Provider:   dash(ev.Provider),
			Model:      dash(ev.Model),
			Prompt:     formatInt(int64(ev.Prompt)),
			Completion: formatInt(int64(ev.Completion)),
			Cached:     formatInt(int64(ev.Cached)),
			Reasoning:  formatInt(int64(ev.Reasoning)),
			Cost:       sym + money.Format(ev.CostMicro),
			Latency:    formatInt(int64(ev.LatencyMS)) + " ms",
			Error:      ev.ErrorMessage,
		}
		switch ev.Status {
		case 2:
			row.Status = "上游失败"
			row.Kind = "bad"
		case 3:
			row.Status = "预算拒绝"
			row.Kind = "warn"
		default:
			row.Status = "成功"
			row.Kind = "ok"
		}
		rows = append(rows, row)
	}
	return rows
}

func (s *Server) blocked(remote string) bool {
	ip := remoteAddr(remote)
	s.mu.Lock()
	defer s.mu.Unlock()
	cut := time.Now().Add(-10 * time.Minute)
	var fresh []time.Time
	for _, t := range s.attempts[ip] {
		if t.After(cut) {
			fresh = append(fresh, t)
		}
	}
	s.attempts[ip] = fresh
	return len(fresh) >= 8
}

func (s *Server) noteFailure(remote string) {
	ip := remoteAddr(remote)
	s.mu.Lock()
	s.attempts[ip] = append(s.attempts[ip], time.Now())
	s.mu.Unlock()
}

func (s *Server) clearFailures(remote string) {
	ip := remoteAddr(remote)
	s.mu.Lock()
	delete(s.attempts, ip)
	s.mu.Unlock()
}

func providerRows(list []store.Provider) []providerRow {
	rows := make([]providerRow, 0, len(list))
	for _, p := range list {
		rows = append(rows, providerRow{
			ID: p.ID, Name: p.Name, BaseURL: p.BaseURL, Last4: last4(p.APIKey), Enabled: p.Enabled,
		})
	}
	return rows
}

func keyRows(list []store.APIKey, symbol string) []keyRow {
	rows := make([]keyRow, 0, len(list))
	for _, k := range list {
		budget := "不限制"
		if k.MonthlyBudget > 0 {
			budget = symbol + money.Format(k.MonthlyBudget)
		}
		feature := k.Feature
		if feature == "" {
			feature = "—"
		}
		rows = append(rows, keyRow{
			ID: k.ID, Name: k.Name, Prefix: k.Prefix, Provider: k.ProviderName,
			Feature: feature, Budget: budget, Spend: symbol + money.Format(k.MonthSpend),
			Enabled: k.Enabled, Limited: k.MonthlyBudget > 0,
		})
	}
	return rows
}

func priceRows(list []store.PriceRow, symbol string) []priceRow {
	rows := make([]priceRow, 0, len(list))
	for _, p := range list {
		cache := "按输入价"
		if p.Cache > 0 {
			cache = symbol + money.Format(p.Cache)
		}
		rows = append(rows, priceRow{
			Provider: p.ProviderName,
			Model:    p.Model,
			Input:    symbol + money.Format(p.Input),
			Output:   symbol + money.Format(p.Output),
			Cache:    cache,
		})
	}
	return rows
}

func dayBars(rows []store.DayCost, symbol string, now time.Time) []bar {
	found := map[string]int64{}
	var max int64
	for _, row := range rows {
		found[row.Day] = row.Cost
		if row.Cost > max {
			max = row.Cost
		}
	}
	out := make([]bar, 0, 14)
	for i := 13; i >= 0; i-- {
		day := now.AddDate(0, 0, -i)
		cost := found[day.Format("2006-01-02")]
		out = append(out, bar{Label: day.Format("01-02"), Width: widthOf(cost, max), Text: symbol + money.Format(cost)})
	}
	return out
}

func namedBars(rows []store.NamedCost, symbol string) []bar {
	var max int64
	for _, row := range rows {
		if row.Cost > max {
			max = row.Cost
		}
	}
	out := make([]bar, 0, len(rows))
	for _, row := range rows {
		out = append(out, bar{
			Label: row.Name,
			Width: widthOf(row.Cost, max),
			Text:  symbol + money.Format(row.Cost),
			Sub:   formatInt(row.Calls) + " 次 · " + formatInt(row.Tokens) + " token",
		})
	}
	return out
}

func widthOf(value, max int64) int {
	if max <= 0 || value <= 0 {
		return 0
	}
	w := int(value * 100 / max)
	if w == 0 {
		return 1
	}
	return w
}

func passwordOK(got, want string) bool {
	a := sha256.Sum256([]byte(got))
	b := sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

func clean(raw string, max int) (string, error) {
	s := strings.TrimSpace(raw)
	s = strings.Map(func(r rune) rune {
		if r < 32 {
			return -1
		}
		return r
	}, s)
	if s == "" {
		return "", io.EOF
	}
	rs := []rune(s)
	if len(rs) > max {
		return "", io.EOF
	}
	return s, nil
}

func last4(s string) string {
	rs := []rune(s)
	if len(rs) == 0 {
		return "—"
	}
	if len(rs) <= 4 {
		return "••••"
	}
	return "••••" + string(rs[len(rs)-4:])
}

func dash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}

func formatInt(n int64) string {
	sign := ""
	if n < 0 {
		sign = "-"
		n = -n
	}
	s := strconv.FormatInt(n, 10)
	if len(s) <= 3 {
		return sign + s
	}
	var b strings.Builder
	pre := len(s) % 3
	if pre == 0 {
		pre = 3
	}
	b.WriteString(s[:pre])
	for i := pre; i < len(s); i += 3 {
		b.WriteByte(',')
		b.WriteString(s[i : i+3])
	}
	return sign + b.String()
}

func newToken() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "tm-" + hex.EncodeToString(buf), nil
}

func randomHex(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

func remoteAddr(remote string) string {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		return remote
	}
	return host
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
