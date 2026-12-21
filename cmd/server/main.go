package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/imloama/gemini-local-mcp/internal/config"
	"github.com/imloama/gemini-local-mcp/internal/logger"
	"github.com/imloama/gemini-local-mcp/internal/middleware"
	"github.com/imloama/gemini-local-mcp/internal/relay"
	"github.com/imloama/gemini-local-mcp/internal/store"
	"github.com/imloama/gemini-local-mcp/web"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func parseTimeRange(r *http.Request) (since int64, bucketSec int64) {
	now := time.Now()
	switch r.URL.Query().Get("range") {
	case "1h":
		return now.Add(-1 * time.Hour).Unix(), 300
	case "7d":
		return now.AddDate(0, 0, -7).Unix(), 21600
	case "30d":
		return now.AddDate(0, 0, -30).Unix(), 86400
	default:
		return now.Add(-24 * time.Hour).Unix(), 3600
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func main() {
	cfgPath := flag.String("config", "./configs/server.yaml", "服务端 YAML 配置文件路径")
	flag.Parse()

	cfg, err := config.LoadServerConfig(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "配置初始化失败: %v\n", err)
		os.Exit(1)
	}

	log, logCloser, err := logger.Init(cfg.Log)
	if err != nil {
		fmt.Fprintf(os.Stderr, "日志初始化失败: %v\n", err)
		os.Exit(1)
	}
	defer logCloser.Close()

	st, err := store.New(cfg.Storage.DBPath, cfg.Storage.RetentionDays, cfg.Storage.FlushInterval, log)
	if err != nil {
		log.Error("SQLite 存储初始化失败", "err", err)
		os.Exit(1)
	}
	defer func() {
		if err := st.Close(); err != nil {
			log.Error("关闭 SQLite 失败", "err", err)
		}
	}()

	hub := relay.NewHub(
		cfg.Server.MaxMessageBytes,
		cfg.Server.RequestTimeout,
		cfg.WebSocket.PingInterval,
		cfg.WebSocket.PingTimeout,
		log,
		st,
	)

	// 云端作为纯动态协议网关，本地 Agent 接入后自动注册全部工具
	mcpServer := mcp.NewServer(&mcp.Implementation{
		Name:    "gemini-local-mcp",
		Version: "1.0.0",
	}, nil)
	hub.BindMCPServer(mcpServer)

	mcpHandler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return mcpServer
	}, nil)

	r := chi.NewRouter()
	r.Use(chimw.RequestID)
	r.Use(chimw.RealIP)
	r.Use(chimw.Recoverer)

	// 1. 内嵌 Web 监控页（纯静态壳，数据接口全部受 AdminAPIKey 保护）
	r.Get("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/dashboard/", http.StatusFound)
	})
	r.Handle("/dashboard", http.RedirectHandler("/dashboard/", http.StatusMovedPermanently))
	r.Handle("/dashboard/*", http.StripPrefix("/dashboard/", web.Handler()))

	// 2. 公开健康探针
	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	// 3. 本地 Agent WebSocket 接入端点（受 AgentAPIKey 保护）
	r.Group(func(r chi.Router) {
		r.Use(middleware.APIKeyAuth(cfg.Auth.AgentAPIKey))
		r.Get("/ws", hub.HandleWS)
	})

	// 4. 远程 MCP Streamable HTTP 端点（受 MCPAPIKey 保护）
	r.Group(func(r chi.Router) {
		r.Use(middleware.APIKeyAuth(cfg.Auth.MCPAPIKey))
		r.Handle("/mcp", mcpHandler)
	})

	// 5. 监控与统计查询接口（受 AdminAPIKey 保护）
	r.Route("/api/v1", func(r chi.Router) {
		r.Use(chimw.Timeout(10 * time.Second))
		r.Use(middleware.APIKeyAuth(cfg.Auth.AdminAPIKey))

		r.Get("/status", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, hub.Stats())
		})

		r.Get("/stats/overview", func(w http.ResponseWriter, r *http.Request) {
			since, _ := parseTimeRange(r)
			ov, err := st.GetOverview(r.Context(), since)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"realtime": hub.Stats(),
				"overview": ov,
			})
		})

		r.Get("/stats/timeseries", func(w http.ResponseWriter, r *http.Request) {
			since, bucketSec := parseTimeRange(r)
			pts, err := st.GetTimeSeries(r.Context(), since, bucketSec)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, pts)
		})

		r.Get("/stats/tools", func(w http.ResponseWriter, r *http.Request) {
			since, _ := parseTimeRange(r)
			items, err := st.GetToolStats(r.Context(), since)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, items)
		})

		r.Get("/stats/invocations", func(w http.ResponseWriter, r *http.Request) {
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			items, err := st.GetRecentInvocations(r.Context(), limit, r.URL.Query().Get("tool"), r.URL.Query().Get("status"))
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, items)
		})

		r.Get("/stats/agents", func(w http.ResponseWriter, r *http.Request) {
			since, _ := parseTimeRange(r)
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			metrics, err := st.GetAgentMetrics(r.Context(), since, limit)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"current": hub.Stats(),
				"metrics": metrics,
			})
		})
	})

	srv := &http.Server{
		Addr:              cfg.Server.Addr,
		Handler:           r,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Info("gemini-local-mcp 服务端已启动",
			slog.String("addr", cfg.Server.Addr),
			slog.String("dashboard", "/dashboard/"),
			slog.String("db", cfg.Storage.DBPath),
		)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error("服务启动失败", "err", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	log.Info("收到退出信号，正在优雅关闭并刷新 SQLite 队列...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}
