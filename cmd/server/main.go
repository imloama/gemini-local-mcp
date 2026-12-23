package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/imloama/gemini-local-mcp/internal/config"
	"github.com/imloama/gemini-local-mcp/internal/logger"
	"github.com/imloama/gemini-local-mcp/internal/middleware"
	"github.com/imloama/gemini-local-mcp/internal/oauth"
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
		Version: "1.1.0",
	}, &mcp.ServerOptions{
		HasTools: true,
	})
	hub.BindMCPServer(mcpServer)

	mcpHandler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return mcpServer
	}, &mcp.StreamableHTTPOptions{
		Stateless:                  true,
		JSONResponse:               true,
		DisableLocalhostProtection: true,
	})
	oauthSrv := oauth.NewServer(
		cfg.Server.PublicURL,
		cfg.Auth.MCPMode,
		cfg.Auth.MCPAPIKey,
		cfg.Auth.OAuth,
		st,
		log,
	)

	r := chi.NewRouter()
	r.Use(chimw.RequestID)
	r.Use(chimw.RealIP)
	r.Use(chimw.Recoverer)

	// 1. 内嵌 Web 监控页（纯静态壳，数据接口受 AdminAPIKey 保护）
	r.Get("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/dashboard/", http.StatusFound)
	})
	r.Handle("/dashboard", http.RedirectHandler("/dashboard/", http.StatusMovedPermanently))
	r.Handle("/dashboard/*", http.StripPrefix("/dashboard/", web.Handler()))

	// 2. 公开健康探针
	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	// 3. OAuth 2.1 发现与授权端点（RFC 9728 / RFC 8414 / RFC 7591 / RFC 7009）
	if cfg.Auth.OAuth.Enabled && (cfg.Auth.MCPMode == "oauth" || cfg.Auth.MCPMode == "hybrid") {
		r.MethodFunc(http.MethodGet, "/.well-known/oauth-protected-resource", oauthSrv.HandleProtectedResourceMetadata)
		r.MethodFunc(http.MethodOptions, "/.well-known/oauth-protected-resource", oauthSrv.HandleProtectedResourceMetadata)
		r.MethodFunc(http.MethodGet, "/.well-known/oauth-protected-resource/mcp", oauthSrv.HandleProtectedResourceMetadata)
		r.MethodFunc(http.MethodOptions, "/.well-known/oauth-protected-resource/mcp", oauthSrv.HandleProtectedResourceMetadata)

		r.MethodFunc(http.MethodGet, "/.well-known/oauth-authorization-server", oauthSrv.HandleAuthorizationServerMetadata)
		r.MethodFunc(http.MethodOptions, "/.well-known/oauth-authorization-server", oauthSrv.HandleAuthorizationServerMetadata)
		r.MethodFunc(http.MethodGet, "/.well-known/openid-configuration", oauthSrv.HandleAuthorizationServerMetadata)

		r.MethodFunc(http.MethodPost, "/oauth/register", oauthSrv.HandleRegister)
		r.MethodFunc(http.MethodOptions, "/oauth/register", oauthSrv.HandleRegister)
		r.MethodFunc(http.MethodGet, "/oauth/authorize", oauthSrv.HandleAuthorize)
		r.MethodFunc(http.MethodPost, "/oauth/authorize", oauthSrv.HandleAuthorize)
		r.MethodFunc(http.MethodPost, "/oauth/token", oauthSrv.HandleToken)
		r.MethodFunc(http.MethodOptions, "/oauth/token", oauthSrv.HandleToken)
		r.MethodFunc(http.MethodPost, "/oauth/revoke", oauthSrv.HandleRevoke)
		r.MethodFunc(http.MethodOptions, "/oauth/revoke", oauthSrv.HandleRevoke)
	}

	// 4. 本地 Agent WebSocket 接入端点（受 AgentAPIKey 保护）
	r.Group(func(r chi.Router) {
		r.Use(middleware.APIKeyAuth(cfg.Auth.AgentAPIKey))
		r.Get("/ws", hub.HandleWS)
	})

	// 5. 远程 MCP Streamable HTTP 端点（支持 OAuth 2.1 / 静态 API Key / Hybrid）
	if cfg.Auth.MCPMode != "secret_url" {
		r.Group(func(r chi.Router) {
			r.Use(oauthSrv.RequireMCPAuth)
			r.Use(mcpCompatAndLogMiddleware(log))
			r.Handle("/mcp", mcpHandler)
		})
	}

	// 6. 可选：随机高熵路径免 Header 鉴权端点 (/mcp/{secret})
	var secretPath string
	if cfg.Auth.SecretURL.Enabled {
		secretPath = strings.TrimSpace(cfg.Auth.SecretURL.Path)
		if secretPath == "" {
			secretPath = oauth.RandomHex(24) // 48 位随机十六进制串
		}
		r.Group(func(r chi.Router) {
			r.Use(oauth.SecretURLMiddleware(secretPath, cfg.Auth.SecretURL.Scopes))
			r.Handle("/mcp/{secret}", mcpHandler)
		})
	}

	// 7. 监控与 OAuth 管理接口（受 AdminAPIKey 保护）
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

		// OAuth 客户端与令牌管理接口
		r.Get("/oauth/clients", oauthSrv.HandleAdminListClients)
		r.Delete("/oauth/clients/{id}", oauthSrv.HandleAdminDeleteClient)
		r.Get("/oauth/tokens", oauthSrv.HandleAdminListTokens)
		r.Delete("/oauth/tokens/{id}", oauthSrv.HandleAdminRevokeToken)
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
			slog.String("public_url", cfg.Server.PublicURL),
			slog.String("mcp_mode", cfg.Auth.MCPMode),
			slog.Bool("oauth_enabled", cfg.Auth.OAuth.Enabled),
			slog.String("dashboard", "/dashboard/"),
			slog.String("db", cfg.Storage.DBPath),
		)
		if secretPath != "" {
			prefix := cfg.Server.PublicURL
			if prefix == "" {
				prefix = "http://" + cfg.Server.Addr
			}
			log.Warn("已启用随机 URL 免鉴权 MCP 端点（请妥善保管，泄露等同于开放本地权限）",
				slog.String("secret_mcp_url", prefix+"/mcp/"+secretPath),
				slog.Any("scopes", cfg.Auth.SecretURL.Scopes),
			)
		}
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

type statusBodyRecorder struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (r *statusBodyRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusBodyRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if r.status >= 400 && r.body.Len() < 2048 {
		r.body.Write(p)
	}
	return r.ResponseWriter.Write(p)
}

func (r *statusBodyRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func mcpCompatAndLogMiddleware(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origAccept := r.Header.Get("Accept")
			// 兼容仅发送 Accept: application/json 或省略 Accept 的客户端，避免 go-sdk 误报 400
			if r.Method == http.MethodPost {
				lower := strings.ToLower(strings.Join(r.Header.Values("Accept"), ","))
				if !strings.Contains(lower, "application/json") || !strings.Contains(lower, "text/event-stream") {
					r.Header.Set("Accept", "application/json, text/event-stream")
				}
			}

			rec := &statusBodyRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(rec, r)

			if rec.status >= 400 {
				log.Warn("MCP 请求返回错误",
					"method", r.Method,
					"status", rec.status,
					"orig_accept", origAccept,
					"content_type", r.Header.Get("Content-Type"),
					"mcp_protocol_version", r.Header.Get("MCP-Protocol-Version"),
					"mcp_method", r.Header.Get("Mcp-Method"),
					"mcp_session_id", r.Header.Get("Mcp-Session-Id"),
					"response_body", strings.TrimSpace(rec.body.String()),
				)
			}
		})
	}
}
