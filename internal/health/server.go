package health

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"
)

// Server 提供轻量级 HTTP /healthz 健康检查端点，便于 Docker / Kubernetes 探活。
type Server struct {
	httpServer *http.Server
	logger     *slog.Logger
	startedAt  time.Time
}

// NewServer 创建健康检查服务器。
func NewServer(addr string, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		logger:    logger,
		startedAt: time.Now(),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	s.httpServer = &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	return s
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":         "ok",
		"uptime_seconds": int64(time.Since(s.startedAt).Seconds()),
	})
}

// Start 后台启动健康检查 HTTP 服务。
func (s *Server) Start() {
	go func() {
		s.logger.Info("健康检查服务已启动", "addr", s.httpServer.Addr, "path", "/healthz")
		if err := s.httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logger.Error("健康检查服务异常退出", "err", err)
		}
	}()
}

// Shutdown 优雅关闭健康检查服务。
func (s *Server) Shutdown(ctx context.Context) error {
	return s.httpServer.Shutdown(ctx)
}
