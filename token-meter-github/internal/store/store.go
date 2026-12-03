package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"token-meter/internal/config"
	"token-meter/internal/meter"

	mysqldriver "github.com/go-sql-driver/mysql"
)

// Store 负责 MySQL 里的供应商、密钥、价目和用量。
type Store struct {
	db *sql.DB
}

// Provider 是一个 OpenAI 兼容的上游。
type Provider struct {
	ID      int64
	Name    string
	BaseURL string
	APIKey  string
	Enabled bool
}

// APIKey 是发给业务方的密钥，绑定一个供应商。
type APIKey struct {
	ID            int64
	Name          string
	Prefix        string
	ProviderID    int64
	ProviderName  string
	Feature       string
	MonthlyBudget int64
	Enabled       bool
	MonthSpend    int64
}

// PriceRow 是页面上的一条单价。
type PriceRow struct {
	ID           int64
	ProviderID   int64
	ProviderName string
	Model        string
	Input        int64
	Output       int64
	Cache        int64
}

// Event 是一次调用的计量结果。
type Event struct {
	RequestID     string
	OccurredAt    time.Time
	APIKeyID      int64
	KeyName       string
	Feature       string
	EndUser       string
	Provider      string
	Model         string
	Prompt        int
	Completion    int
	Cached        int
	Reasoning     int
	Status        int
	LatencyMS     int
	CostMicro     int64
	ErrorMessage  string
}

// NamedCost 是按模型或功能汇总的一行。
type NamedCost struct {
	Name  string
	Cost  int64
	Calls int64
	Tokens int64
}

// DayCost 是某一天的费用。
type DayCost struct {
	Day   string
	Cost  int64
	Tokens int64
}

// ErrUnauthorized 表示密钥不存在或已停用。
var ErrUnauthorized = errors.New("密钥无效")

// Open 连接 MySQL。库需要事先建好，表由 Migrate 创建。
func Open(m config.MySQL) (*Store, error) {
	cfg := mysqldriver.Config{
		User:                 m.User,
		Passwd:               m.Password,
		Net:                  "tcp",
		Addr:                 fmt.Sprintf("%s:%d", m.Host, m.Port),
		DBName:               m.Database,
		ParseTime:            true,
		Loc:                  time.Local,
		Timeout:              5 * time.Second,
		ReadTimeout:          30 * time.Second,
		WriteTimeout:         30 * time.Second,
		AllowNativePasswords: true,
		Params:               map[string]string{"charset": "utf8mb4"},
	}
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(30 * time.Minute)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("连接 MySQL: %w", err)
	}
	return &Store{db: db}, nil
}

// Close 关闭连接池。
func (s *Store) Close() error {
	return s.db.Close()
}

// Migrate 创建用量相关的表。已存在的表不会改动。
func (s *Store) Migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS tm_provider (
			id int unsigned NOT NULL AUTO_INCREMENT COMMENT '供应商编号',
			name varchar(32) NOT NULL COMMENT '供应商名称，页面上显示的名字',
			base_url varchar(255) NOT NULL COMMENT 'API 根地址，不带末尾的 /v1',
			api_key varchar(512) NOT NULL COMMENT '转发给供应商的密钥',
			enabled tinyint unsigned NOT NULL DEFAULT 1 COMMENT '1 启用，0 停用',
			created_at datetime NOT NULL COMMENT '创建时间',
			PRIMARY KEY (id),
			UNIQUE KEY uk_name (name)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='模型供应商'`,
		`CREATE TABLE IF NOT EXISTS tm_api_key (
			id int unsigned NOT NULL AUTO_INCREMENT COMMENT '密钥编号',
			name varchar(32) NOT NULL COMMENT '密钥名称，用来区分用途',
			key_hash char(64) NOT NULL COMMENT '密钥的 SHA-256，不保存明文',
			key_prefix varchar(16) NOT NULL COMMENT '密钥前缀，列表里用来辨认',
			provider_id int unsigned NOT NULL COMMENT '绑定的供应商编号',
			feature varchar(32) NOT NULL DEFAULT '' COMMENT '默认功能标识，请求没带功能头时用这个',
			monthly_budget_micro bigint unsigned NOT NULL DEFAULT 0 COMMENT '月预算，单位是货币的百万分之一；0 表示不限制',
			enabled tinyint unsigned NOT NULL DEFAULT 1 COMMENT '1 启用，0 停用',
			created_at datetime NOT NULL COMMENT '创建时间',
			PRIMARY KEY (id),
			UNIQUE KEY uk_hash (key_hash),
			KEY idx_provider (provider_id)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='调用方密钥'`,
		`CREATE TABLE IF NOT EXISTS tm_price (
			id int unsigned NOT NULL AUTO_INCREMENT COMMENT '价目编号',
			provider_id int unsigned NOT NULL COMMENT '供应商编号',
			model varchar(48) NOT NULL COMMENT '模型名；* 表示该供应商的默认单价',
			input_micro_per_mtok bigint unsigned NOT NULL DEFAULT 0 COMMENT '每百万输入 token 的价格，单位是货币的百万分之一',
			output_micro_per_mtok bigint unsigned NOT NULL DEFAULT 0 COMMENT '每百万输出 token 的价格，单位是货币的百万分之一',
			cache_micro_per_mtok bigint unsigned NOT NULL DEFAULT 0 COMMENT '每百万缓存读取 token 的价格，单位是货币的百万分之一；0 表示按输入单价计',
			created_at datetime NOT NULL COMMENT '创建时间',
			PRIMARY KEY (id),
			UNIQUE KEY uk_provider_model (provider_id, model)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='模型价目'`,
		`CREATE TABLE IF NOT EXISTS tm_usage_event (
			id bigint unsigned NOT NULL AUTO_INCREMENT COMMENT '记录编号',
			request_id varchar(40) NOT NULL COMMENT '本次调用编号',
			occurred_at datetime NOT NULL COMMENT '调用完成时间',
			api_key_id int unsigned NOT NULL DEFAULT 0 COMMENT '调用方密钥编号',
			key_name varchar(32) NOT NULL DEFAULT '' COMMENT '调用方密钥名称',
			feature varchar(32) NOT NULL DEFAULT '' COMMENT '功能标识',
			end_user varchar(32) NOT NULL DEFAULT '' COMMENT '终端用户标识，来自请求头',
			provider varchar(32) NOT NULL DEFAULT '' COMMENT '供应商名称',
			model varchar(48) NOT NULL DEFAULT '' COMMENT '模型名称',
			prompt_tokens int unsigned NOT NULL DEFAULT 0 COMMENT '输入 token 数',
			completion_tokens int unsigned NOT NULL DEFAULT 0 COMMENT '输出 token 数',
			cached_tokens int unsigned NOT NULL DEFAULT 0 COMMENT '命中缓存的输入 token 数',
			reasoning_tokens int unsigned NOT NULL DEFAULT 0 COMMENT '推理 token 数，已包含在输出 token 中',
			status tinyint unsigned NOT NULL DEFAULT 1 COMMENT '1 成功，2 上游失败，3 预算拒绝',
			latency_ms int unsigned NOT NULL DEFAULT 0 COMMENT '从发出上游请求到收完响应的毫秒数',
			cost_micro bigint unsigned NOT NULL DEFAULT 0 COMMENT '费用，单位是货币的百万分之一',
			error_message varchar(200) NOT NULL DEFAULT '' COMMENT '失败原因，成功时为空',
			PRIMARY KEY (id),
			UNIQUE KEY uk_request (request_id),
			KEY idx_time (occurred_at),
			KEY idx_key_time (api_key_id, occurred_at)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='模型调用用量明细'`,
		`CREATE TABLE IF NOT EXISTS tm_usage_hourly (
			id bigint unsigned NOT NULL AUTO_INCREMENT COMMENT '记录编号',
			bucket datetime NOT NULL COMMENT '小时起点',
			api_key_id int unsigned NOT NULL DEFAULT 0 COMMENT '调用方密钥编号',
			feature varchar(32) NOT NULL DEFAULT '' COMMENT '功能标识',
			provider varchar(32) NOT NULL DEFAULT '' COMMENT '供应商名称',
			model varchar(48) NOT NULL DEFAULT '' COMMENT '模型名称',
			calls int unsigned NOT NULL DEFAULT 0 COMMENT '调用次数',
			prompt_tokens bigint unsigned NOT NULL DEFAULT 0 COMMENT '输入 token 合计',
			completion_tokens bigint unsigned NOT NULL DEFAULT 0 COMMENT '输出 token 合计',
			cached_tokens bigint unsigned NOT NULL DEFAULT 0 COMMENT '缓存 token 合计',
			reasoning_tokens bigint unsigned NOT NULL DEFAULT 0 COMMENT '推理 token 合计',
			cost_micro bigint unsigned NOT NULL DEFAULT 0 COMMENT '费用合计，单位是货币的百万分之一',
			PRIMARY KEY (id),
			UNIQUE KEY uk_dim (bucket, api_key_id, feature, provider, model)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='模型用量小时汇总'`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("建表: %w", err)
		}
	}
	return nil
}

// Authenticate 用调用方密钥找出对应的供应商。明文密钥不会落库。
func (s *Store) Authenticate(raw string) (APIKey, Provider, error) {
	sum := sha256.Sum256([]byte(raw))
	hash := hex.EncodeToString(sum[:])
	var key APIKey
	var provider Provider
	var keyEnabled, providerEnabled int
	err := s.db.QueryRow(`
		SELECT k.id, k.name, k.key_prefix, k.provider_id, k.feature, k.monthly_budget_micro, k.enabled,
		       p.id, p.name, p.base_url, p.api_key, p.enabled
		FROM tm_api_key k
		JOIN tm_provider p ON p.id = k.provider_id
		WHERE k.key_hash = ?`, hash).Scan(
		&key.ID, &key.Name, &key.Prefix, &key.ProviderID, &key.Feature, &key.MonthlyBudget, &keyEnabled,
		&provider.ID, &provider.Name, &provider.BaseURL, &provider.APIKey, &providerEnabled,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return APIKey{}, Provider{}, ErrUnauthorized
	}
	if err != nil {
		return APIKey{}, Provider{}, err
	}
	key.Enabled = keyEnabled == 1
	provider.Enabled = providerEnabled == 1
	if !key.Enabled || !provider.Enabled {
		return APIKey{}, Provider{}, ErrUnauthorized
	}
	return key, provider, nil
}

// MonthSpend 返回这把密钥从 start 起的费用，预算拒绝的记录不计入。
func (s *Store) MonthSpend(keyID int64, start time.Time) (int64, error) {
	var spend sql.NullInt64
	err := s.db.QueryRow(`
		SELECT COALESCE(SUM(cost_micro), 0)
		FROM tm_usage_event
		WHERE api_key_id = ? AND occurred_at >= ? AND status <> 3`, keyID, start).Scan(&spend)
	if err != nil {
		return 0, err
	}
	return spend.Int64, nil
}

// LookupPrice 取模型单价。没有该模型时用模型名为 * 的默认单价。
func (s *Store) LookupPrice(providerID int64, model string) (meter.Price, error) {
	var p meter.Price
	err := s.db.QueryRow(`
		SELECT input_micro_per_mtok, output_micro_per_mtok, cache_micro_per_mtok
		FROM tm_price
		WHERE provider_id = ? AND (model = ? OR model = '*')
		ORDER BY CASE WHEN model = '*' THEN 1 ELSE 0 END
		LIMIT 1`, providerID, model).Scan(&p.Input, &p.Output, &p.Cache)
	if errors.Is(err, sql.ErrNoRows) {
		return meter.Price{}, nil
	}
	if err != nil {
		return meter.Price{}, err
	}
	return p, nil
}

// InsertUsage 写入明细，并累加到对应小时。
func (s *Store) InsertUsage(ev Event) error {
	bucket := ev.OccurredAt.Truncate(time.Hour)
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`
		INSERT INTO tm_usage_event (
			request_id, occurred_at, api_key_id, key_name, feature, end_user, provider, model,
			prompt_tokens, completion_tokens, cached_tokens, reasoning_tokens,
			status, latency_ms, cost_micro, error_message
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		ev.RequestID, ev.OccurredAt, ev.APIKeyID, ev.KeyName, ev.Feature, ev.EndUser, ev.Provider, ev.Model,
		ev.Prompt, ev.Completion, ev.Cached, ev.Reasoning,
		ev.Status, ev.LatencyMS, ev.CostMicro, ev.ErrorMessage,
	)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`
		INSERT INTO tm_usage_hourly (
			bucket, api_key_id, feature, provider, model, calls,
			prompt_tokens, completion_tokens, cached_tokens, reasoning_tokens, cost_micro
		) VALUES (?,?,?,?,?,1,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE
			calls = calls + 1,
			prompt_tokens = prompt_tokens + VALUES(prompt_tokens),
			completion_tokens = completion_tokens + VALUES(completion_tokens),
			cached_tokens = cached_tokens + VALUES(cached_tokens),
			reasoning_tokens = reasoning_tokens + VALUES(reasoning_tokens),
			cost_micro = cost_micro + VALUES(cost_micro)`,
		bucket, ev.APIKeyID, ev.Feature, ev.Provider, ev.Model,
		ev.Prompt, ev.Completion, ev.Cached, ev.Reasoning, ev.CostMicro,
	)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// SumSince 汇总某个时间点之后的费用、token 和调用次数。
func (s *Store) SumSince(start time.Time) (cost int64, tokens int64, calls int64, err error) {
	err = s.db.QueryRow(`
		SELECT COALESCE(SUM(cost_micro),0),
		       COALESCE(SUM(prompt_tokens + completion_tokens),0),
		       COUNT(*)
		FROM tm_usage_event
		WHERE occurred_at >= ? AND status <> 3`, start).Scan(&cost, &tokens, &calls)
	return
}

// DailyCosts 返回从 start 起按天的费用。日期格式是 2006-01-02。
func (s *Store) DailyCosts(start time.Time) ([]DayCost, error) {
	rows, err := s.db.Query(`
		SELECT DATE_FORMAT(occurred_at, '%Y-%m-%d'),
		       COALESCE(SUM(cost_micro),0),
		       COALESCE(SUM(prompt_tokens + completion_tokens),0)
		FROM tm_usage_event
		WHERE occurred_at >= ? AND status <> 3
		GROUP BY DATE_FORMAT(occurred_at, '%Y-%m-%d')
		ORDER BY DATE_FORMAT(occurred_at, '%Y-%m-%d')`, start)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DayCost
	for rows.Next() {
		var row DayCost
		if err := rows.Scan(&row.Day, &row.Cost, &row.Tokens); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// GroupCosts 按 column 汇总。column 只接受模型或功能这两个固定列。
func (s *Store) GroupCosts(column string, start time.Time, limit int) ([]NamedCost, error) {
	if column != "model" && column != "feature" {
		return nil, fmt.Errorf("不支持的汇总列")
	}
	query := fmt.Sprintf(`
		SELECT %s, COALESCE(SUM(cost_micro),0), COUNT(*),
		       COALESCE(SUM(prompt_tokens + completion_tokens),0)
		FROM tm_usage_event
		WHERE occurred_at >= ? AND status <> 3
		GROUP BY %s
		ORDER BY SUM(cost_micro) DESC
		LIMIT %d`, column, column, limit)
	rows, err := s.db.Query(query, start)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NamedCost
	for rows.Next() {
		var row NamedCost
		if err := rows.Scan(&row.Name, &row.Cost, &row.Calls, &row.Tokens); err != nil {
			return nil, err
		}
		if row.Name == "" {
			row.Name = "（未填）"
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// RecentEvents 返回最近的调用明细。
func (s *Store) RecentEvents(limit int) ([]Event, error) {
	rows, err := s.db.Query(`
		SELECT occurred_at, key_name, feature, end_user, provider, model,
		       prompt_tokens, completion_tokens, cached_tokens, reasoning_tokens,
		       status, latency_ms, cost_micro, error_message
		FROM tm_usage_event
		ORDER BY id DESC
		LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var ev Event
		if err := rows.Scan(
			&ev.OccurredAt, &ev.KeyName, &ev.Feature, &ev.EndUser, &ev.Provider, &ev.Model,
			&ev.Prompt, &ev.Completion, &ev.Cached, &ev.Reasoning,
			&ev.Status, &ev.LatencyMS, &ev.CostMicro, &ev.ErrorMessage,
		); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// ListProviders 返回全部供应商，密钥只留在结构体里供保存逻辑使用。
func (s *Store) ListProviders() ([]Provider, error) {
	rows, err := s.db.Query(`SELECT id, name, base_url, api_key, enabled FROM tm_provider ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Provider
	for rows.Next() {
		var p Provider
		var enabled int
		if err := rows.Scan(&p.ID, &p.Name, &p.BaseURL, &p.APIKey, &enabled); err != nil {
			return nil, err
		}
		p.Enabled = enabled == 1
		out = append(out, p)
	}
	return out, rows.Err()
}

// SaveProvider 按名称新增或更新供应商。apiKey 为空表示更新时保留原密钥。
func (s *Store) SaveProvider(name, baseURL, apiKey string) error {
	var id int64
	err := s.db.QueryRow(`SELECT id FROM tm_provider WHERE name = ?`, name).Scan(&id)
	now := time.Now()
	if errors.Is(err, sql.ErrNoRows) {
		if apiKey == "" {
			return fmt.Errorf("新增供应商时要填写密钥")
		}
		_, err = s.db.Exec(
			`INSERT INTO tm_provider (name, base_url, api_key, enabled, created_at) VALUES (?,?,?,1,?)`,
			name, baseURL, apiKey, now,
		)
		return err
	}
	if err != nil {
		return err
	}
	if apiKey == "" {
		_, err = s.db.Exec(`UPDATE tm_provider SET base_url = ? WHERE id = ?`, baseURL, id)
		return err
	}
	_, err = s.db.Exec(`UPDATE tm_provider SET base_url = ?, api_key = ? WHERE id = ?`, baseURL, apiKey, id)
	return err
}

// ToggleProvider 在启用和停用之间切换。
func (s *Store) ToggleProvider(id int64) error {
	_, err := s.db.Exec(`UPDATE tm_provider SET enabled = 1 - enabled WHERE id = ?`, id)
	return err
}

// ListKeys 返回密钥和本月已用费用。monthStart 用来计算月预算进度。
func (s *Store) ListKeys(monthStart time.Time) ([]APIKey, error) {
	rows, err := s.db.Query(`
		SELECT k.id, k.name, k.key_prefix, k.provider_id, p.name, k.feature,
		       k.monthly_budget_micro, k.enabled,
		       COALESCE((
		           SELECT SUM(cost_micro) FROM tm_usage_event e
		           WHERE e.api_key_id = k.id AND e.occurred_at >= ? AND e.status <> 3
		       ), 0)
		FROM tm_api_key k
		JOIN tm_provider p ON p.id = k.provider_id
		ORDER BY k.id DESC`, monthStart)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIKey
	for rows.Next() {
		var k APIKey
		var enabled int
		if err := rows.Scan(&k.ID, &k.Name, &k.Prefix, &k.ProviderID, &k.ProviderName, &k.Feature, &k.MonthlyBudget, &enabled, &k.MonthSpend); err != nil {
			return nil, err
		}
		k.Enabled = enabled == 1
		out = append(out, k)
	}
	return out, rows.Err()
}

// CreateKey 保存密钥哈希并返回明文。明文只在这一次返回。
func (s *Store) CreateKey(name string, providerID int64, feature string, budget int64, raw string) error {
	sum := sha256.Sum256([]byte(raw))
	prefix := raw
	if len(prefix) > 10 {
		prefix = prefix[:10]
	}
	_, err := s.db.Exec(`
		INSERT INTO tm_api_key (name, key_hash, key_prefix, provider_id, feature, monthly_budget_micro, enabled, created_at)
		VALUES (?,?,?,?,?,?,1,?)`,
		name, hex.EncodeToString(sum[:]), prefix, providerID, feature, budget, time.Now(),
	)
	return err
}

// ToggleKey 在启用和停用之间切换。
func (s *Store) ToggleKey(id int64) error {
	_, err := s.db.Exec(`UPDATE tm_api_key SET enabled = 1 - enabled WHERE id = ?`, id)
	return err
}

// ListPrices 返回全部单价。
func (s *Store) ListPrices() ([]PriceRow, error) {
	rows, err := s.db.Query(`
		SELECT r.id, r.provider_id, p.name, r.model, r.input_micro_per_mtok, r.output_micro_per_mtok, r.cache_micro_per_mtok
		FROM tm_price r
		JOIN tm_provider p ON p.id = r.provider_id
		ORDER BY p.name, r.model`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PriceRow
	for rows.Next() {
		var row PriceRow
		if err := rows.Scan(&row.ID, &row.ProviderID, &row.ProviderName, &row.Model, &row.Input, &row.Output, &row.Cache); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// SavePrice 按供应商和模型新增或更新单价。
func (s *Store) SavePrice(providerID int64, model string, input, output, cache int64) error {
	res, err := s.db.Exec(`
		UPDATE tm_price
		SET input_micro_per_mtok = ?, output_micro_per_mtok = ?, cache_micro_per_mtok = ?
		WHERE provider_id = ? AND model = ?`, input, output, cache, providerID, model)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		return nil
	}
	_, err = s.db.Exec(`
		INSERT INTO tm_price (provider_id, model, input_micro_per_mtok, output_micro_per_mtok, cache_micro_per_mtok, created_at)
		VALUES (?,?,?,?,?,?)`, providerID, model, input, output, cache, time.Now())
	return err
}
