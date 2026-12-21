package web

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed static/*
var staticFiles embed.FS

// Handler 返回内嵌监控页的静态文件服务（不含任何密钥或业务数据）
func Handler() http.Handler {
	sub, err := fs.Sub(staticFiles, "static")
	if err != nil {
		panic("failed to load embedded web static assets: " + err.Error())
	}
	return http.FileServer(http.FS(sub))
}
