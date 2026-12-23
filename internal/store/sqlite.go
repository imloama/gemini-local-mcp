package store

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

type InvocationRecord struct {
	ID         int64  `json:"id"`
	RequestID  string `json:"request_id"`
	AgentID    string `json:"agent_id"`
	ToolName   string `json:"tool_name"`
	Category   string `json:"category"` // fs | skill | other
	Status     string `json:"status"`   // ok | error | timeout
	DurationMs int64  `json:"duration_ms"`
	ReqBytes   int64  `json:"req_bytes"`
	RespBytes  int64  `json:"resp_bytes"`
	ErrorMsg   string `json:"error_msg,omitempty"`
	CreatedAt  int64  `json:"created_at"` // Unix 秒
}

type AgentMetric struct {
	ID         int64  `json:"id"`
	AgentID    string `json:"agent_id"`
	EventType  string `json:"event_type"` // connected | disconnected | heartbeat
	RemoteAddr string `json:"remote_addr,omitempty"`
	RTTMs      int64  `json:"rtt_ms"`
	CreatedAt  int64  `json:"created_at"`
}

type OverviewStats struct {
	TotalCalls     int64   `json:"total_calls"`
	SuccessCalls   int64   `json:"success_calls"`
	ErrorCalls     int64   `json:"error_calls"`
	TimeoutCalls   int64   `json:"timeout_calls"`
	SuccessRate    float64 `json:"success_rate"`
	AvgDurationMs  float64 `json:"avg_duration_ms"`
	TotalReqBytes  int64   `json:"total_req_bytes"`
	TotalRespBytes int64   `json:"total_resp_bytes"`
}

type TimeSeriesPoint struct {
	Timestamp int64 `json:"timestamp"`
	Calls     int64 `json:"calls"`
	Errors    int64 `json:"errors"`
	ReqBytes  int64 `json:"req_bytes"`
	RespBytes int64 `json:"resp_bytes"`
}

type ToolStats struct {
	ToolName      string  `json:"tool_name"`
	Category      string  `json:"category"`
	TotalCalls    int64   `json:"total_calls"`
	ErrorCalls    int64   `json:"error_calls"`
	AvgDurationMs float64 `json:"avg_duration_ms"`
	TotalBytes    int64   `json:"total_bytes"`
}

type Store struct {
	db            *sql.DB
	logger        *slog.Logger
	retentionDays int
	flushInterval time.Duration

	invCh    chan InvocationRecord
	metricCh chan AgentMetric
	done     chan struct{}
	wg       sync.WaitGroup
}

func New(dbPath string, retentionDays int, flushInterval time.Duration, logger *slog.Logger) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0755); err != nil {
		return nil, fmt.Errorf("创建数据库目录失败: %w", err)
	}

	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, err
	}

	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	dsn := (&url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(absPath),
		RawQuery: q.Encode(),
	}).String()

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开 SQLite 失败: %w", err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)

	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("连接 SQLite 失败: %w", err)
	}

	if err := initSchema(db); err != nil {
		_ = db.Close()
		return nil, err
	}

	if flushInterval <= 0 {
		flushInterval = 2 * time.Second
	}
	if retentionDays <= 0 {
		retentionDays = 90
	}

	s := &Store{
		db:            db,
		logger:        logger,
		retentionDays: retentionDays,
		flushInterval: flushInterval,
		invCh:         make(chan InvocationRecord, 2048),
		metricCh:      make(chan AgentMetric, 1024),
		done:          make(chan struct{}),
	}

	s.wg.Add(1)
	go s.writerLoop()

	return s, nil
}

func initSchema(db *sql.DB) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS tool_invocations (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	request_id  TEXT    NOT NULL,
	agent_id    TEXT    NOT NULL,
	tool_name   TEXT    NOT NULL,
	category    TEXT    NOT NULL,
	status      TEXT    NOT NULL,
	duration_ms INTEGER NOT NULL,
	req_bytes   INTEGER NOT NULL,
	resp_bytes  INTEGER NOT NULL,
	error_msg   TEXT    NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_invocations_time ON tool_invocations(created_at);
CREATE INDEX IF NOT EXISTS idx_invocations_tool ON tool_invocations(tool_name, created_at);

CREATE TABLE IF NOT EXISTS agent_metrics (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	agent_id    TEXT    NOT NULL,
	event_type  TEXT    NOT NULL,
	remote_addr TEXT    NOT NULL DEFAULT '',
	rtt_ms      INTEGER NOT NULL DEFAULT 0,
	created_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_agent_metrics_time ON agent_metrics(created_at);
`
	if _, err := db.Exec(ddl); err != nil {
		return fmt.Errorf("初始化 SQLite 表结构失败: %w", err)
	}
	return initOAuthSchema(db)
}

func (s *Store) RecordInvocation(rec InvocationRecord) {
	if rec.CreatedAt == 0 {
		rec.CreatedAt = time.Now().Unix()
	}
	select {
	case s.invCh <- rec:
	default:
		s.logger.Warn("统计写入队列已满，丢弃调用记录", "request_id", rec.RequestID)
	}
}

func (s *Store) RecordAgentMetric(m AgentMetric) {
	if m.CreatedAt == 0 {
		m.CreatedAt = time.Now().Unix()
	}
	select {
	case s.metricCh <- m:
	default:
		s.logger.Warn("Agent 指标队列已满，丢弃事件", "event", m.EventType)
	}
}

func (s *Store) writerLoop() {
	defer s.wg.Done()

	flushTicker := time.NewTicker(s.flushInterval)
	pruneTicker := time.NewTicker(6 * time.Hour)
	defer flushTicker.Stop()
	defer pruneTicker.Stop()

	const maxBatch = 64
	invBuf := make([]InvocationRecord, 0, maxBatch)
	metricBuf := make([]AgentMetric, 0, maxBatch)

	flush := func() {
		if len(invBuf) > 0 {
			s.batchInsertInvocations(invBuf)
			invBuf = invBuf[:0]
		}
		if len(metricBuf) > 0 {
			s.batchInsertMetrics(metricBuf)
			metricBuf = metricBuf[:0]
		}
	}

	s.pruneOldData()

	for {
		select {
		case rec := <-s.invCh:
			invBuf = append(invBuf, rec)
			if len(invBuf) >= maxBatch {
				flush()
			}
		case m := <-s.metricCh:
			metricBuf = append(metricBuf, m)
			if len(metricBuf) >= maxBatch {
				flush()
			}
		case <-flushTicker.C:
			flush()
		case <-pruneTicker.C:
			s.pruneOldData()
		case <-s.done:
			for {
				select {
				case rec := <-s.invCh:
					invBuf = append(invBuf, rec)
				case m := <-s.metricCh:
					metricBuf = append(metricBuf, m)
				default:
					flush()
					return
				}
			}
		}
	}
}

func (s *Store) batchInsertInvocations(rows []InvocationRecord) {
	tx, err := s.db.Begin()
	if err != nil {
		s.logger.Error("开启统计事务失败", "err", err)
		return
	}
	stmt, err := tx.Prepare(`
		INSERT INTO tool_invocations
		(request_id, agent_id, tool_name, category, status, duration_ms, req_bytes, resp_bytes, error_msg, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		_ = tx.Rollback()
		s.logger.Error("预编译插入语句失败", "err", err)
		return
	}
	defer stmt.Close()

	for _, r := range rows {
		if _, err := stmt.Exec(
			r.RequestID, r.AgentID, r.ToolName, r.Category, r.Status,
			r.DurationMs, r.ReqBytes, r.RespBytes, r.ErrorMsg, r.CreatedAt,
		); err != nil {
			s.logger.Error("写入调用记录失败", "err", err, "request_id", r.RequestID)
		}
	}
	if err := tx.Commit(); err != nil {
		s.logger.Error("提交调用统计事务失败", "err", err)
	}
}

func (s *Store) batchInsertMetrics(rows []AgentMetric) {
	tx, err := s.db.Begin()
	if err != nil {
		s.logger.Error("开启指标事务失败", "err", err)
		return
	}
	stmt, err := tx.Prepare(`
		INSERT INTO agent_metrics (agent_id, event_type, remote_addr, rtt_ms, created_at)
		VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		_ = tx.Rollback()
		return
	}
	defer stmt.Close()

	for _, m := range rows {
		if _, err := stmt.Exec(m.AgentID, m.EventType, m.RemoteAddr, m.RTTMs, m.CreatedAt); err != nil {
			s.logger.Error("写入 Agent 指标失败", "err", err)
		}
	}
	if err := tx.Commit(); err != nil {
		s.logger.Error("提交 Agent 指标事务失败", "err", err)
	}
}

func (s *Store) pruneOldData() {
	cutoff := time.Now().AddDate(0, 0, -s.retentionDays).Unix()
	if _, err := s.db.Exec(`DELETE FROM tool_invocations WHERE created_at < ?`, cutoff); err != nil {
		s.logger.Warn("清理过期调用记录失败", "err", err)
	}
	if _, err := s.db.Exec(`DELETE FROM agent_metrics WHERE created_at < ?`, cutoff); err != nil {
		s.logger.Warn("清理过期指标记录失败", "err", err)
	}
	s.pruneExpiredOAuth()
}

func (s *Store) Close() error {
	close(s.done)
	s.wg.Wait()
	return s.db.Close()
}

func (s *Store) GetOverview(ctx context.Context, since int64) (OverviewStats, error) {
	var out OverviewStats
	err := s.db.QueryRowContext(ctx, `
		SELECT
			COUNT(*),
			COALESCE(SUM(CASE WHEN status = 'ok' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status = 'timeout' THEN 1 ELSE 0 END), 0),
			COALESCE(AVG(duration_ms), 0),
			COALESCE(SUM(req_bytes), 0),
			COALESCE(SUM(resp_bytes), 0)
		FROM tool_invocations
		WHERE created_at >= ?`, since).Scan(
		&out.TotalCalls, &out.SuccessCalls, &out.ErrorCalls, &out.TimeoutCalls,
		&out.AvgDurationMs, &out.TotalReqBytes, &out.TotalRespBytes,
	)
	if err != nil {
		return out, err
	}
	if out.TotalCalls > 0 {
		out.SuccessRate = float64(out.SuccessCalls) * 100 / float64(out.TotalCalls)
	}
	return out, nil
}

func (s *Store) GetTimeSeries(ctx context.Context, since, bucketSec int64) ([]TimeSeriesPoint, error) {
	if bucketSec <= 0 {
		bucketSec = 3600
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			(created_at / ?) * ? AS bucket,
			COUNT(*),
			COALESCE(SUM(CASE WHEN status != 'ok' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(req_bytes), 0),
			COALESCE(SUM(resp_bytes), 0)
		FROM tool_invocations
		WHERE created_at >= ?
		GROUP BY bucket
		ORDER BY bucket ASC`, bucketSec, bucketSec, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	points := make([]TimeSeriesPoint, 0)
	for rows.Next() {
		var p TimeSeriesPoint
		if err := rows.Scan(&p.Timestamp, &p.Calls, &p.Errors, &p.ReqBytes, &p.RespBytes); err != nil {
			return nil, err
		}
		points = append(points, p)
	}
	return points, rows.Err()
}

func (s *Store) GetToolStats(ctx context.Context, since int64) ([]ToolStats, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT
			tool_name,
			category,
			COUNT(*) AS total_calls,
			COALESCE(SUM(CASE WHEN status != 'ok' THEN 1 ELSE 0 END), 0) AS error_calls,
			COALESCE(AVG(duration_ms), 0) AS avg_duration_ms,
			COALESCE(SUM(req_bytes + resp_bytes), 0) AS total_bytes
		FROM tool_invocations
		WHERE created_at >= ?
		GROUP BY tool_name, category
		ORDER BY total_calls DESC`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	list := make([]ToolStats, 0)
	for rows.Next() {
		var t ToolStats
		if err := rows.Scan(&t.ToolName, &t.Category, &t.TotalCalls, &t.ErrorCalls, &t.AvgDurationMs, &t.TotalBytes); err != nil {
			return nil, err
		}
		list = append(list, t)
	}
	return list, rows.Err()
}

func (s *Store) GetRecentInvocations(ctx context.Context, limit int, toolFilter, statusFilter string) ([]InvocationRecord, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	var conds []string
	var args []any
	if strings.TrimSpace(toolFilter) != "" {
		conds = append(conds, "tool_name = ?")
		args = append(args, strings.TrimSpace(toolFilter))
	}
	if strings.TrimSpace(statusFilter) != "" {
		conds = append(conds, "status = ?")
		args = append(args, strings.TrimSpace(statusFilter))
	}

	query := `
		SELECT id, request_id, agent_id, tool_name, category, status, duration_ms, req_bytes, resp_bytes, error_msg, created_at
		FROM tool_invocations`
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]InvocationRecord, 0, limit)
	for rows.Next() {
		var r InvocationRecord
		if err := rows.Scan(
			&r.ID, &r.RequestID, &r.AgentID, &r.ToolName, &r.Category, &r.Status,
			&r.DurationMs, &r.ReqBytes, &r.RespBytes, &r.ErrorMsg, &r.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) GetAgentMetrics(ctx context.Context, since int64, limit int) ([]AgentMetric, error) {
	if limit <= 0 || limit > 500 {
		limit = 120
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, agent_id, event_type, remote_addr, rtt_ms, created_at
		FROM agent_metrics
		WHERE created_at >= ?
		ORDER BY id DESC
		LIMIT ?`, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]AgentMetric, 0)
	for rows.Next() {
		var m AgentMetric
		if err := rows.Scan(&m.ID, &m.AgentID, &m.EventType, &m.RemoteAddr, &m.RTTMs, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
